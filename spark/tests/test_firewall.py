"""How the firewall reads the routes, and the rules it loads. Run: python3 -m unittest discover tests

tests/firewall.sh runs both on a real kernel."""
import ipaddress
import socket
import struct
import unittest
from unittest import mock

from loading import load

firewall = load("firewall")


def message(kind, payload, flags=0):
    return struct.pack("=IHHII", 16 + len(payload), kind, flags, 0, 0) + payload + b"\0" * (-len(payload) % 4)


def attribute(kind, value):
    return struct.pack("=HH", 4 + len(value), kind) + value + b"\0" * (-len(value) % 4)


def route(dst=None, dst_len=0, gateway=None, scope=0, kind=firewall.RTN_UNICAST, multipath=()):
    attrs = b""
    if dst:
        attrs += attribute(firewall.RTA_DST, ipaddress.ip_address(dst).packed)
    if gateway:
        attrs += attribute(firewall.RTA_GATEWAY, ipaddress.ip_address(gateway).packed)
    if multipath:
        hops = b""
        for g in multipath:
            inner = attribute(firewall.RTA_GATEWAY, ipaddress.ip_address(g).packed)
            hops += struct.pack("=HBBi", 8 + len(inner), 0, 0, 2) + inner
        attrs += attribute(firewall.RTA_MULTIPATH, hops)
    return struct.pack("=BBBBBBBBI", socket.AF_INET, dst_len, 0, 0, 254, 3, scope, kind, 0) + attrs


class Routes(unittest.TestCase):
    def parse(self, payload):
        return firewall.route(payload)

    def test_a_default_route_through_a_gateway(self):
        dst, kind, scope, via = self.parse(route(gateway="203.0.113.254"))
        self.assertEqual((str(dst), kind, scope, via), ("0.0.0.0/0", 1, 0, [ipaddress.ip_address("203.0.113.254")]))

    def test_a_network_the_machine_is_on(self):
        dst, _, scope, via = self.parse(route("203.0.113.0", 24, scope=firewall.RT_SCOPE_LINK))
        self.assertEqual((str(dst), scope, via), ("203.0.113.0/24", firewall.RT_SCOPE_LINK, []))

    def test_every_gateway_of_a_route_with_several(self):
        _, _, _, via = self.parse(route("198.18.0.0", 15, multipath=["203.0.113.252", "203.0.113.253"]))
        self.assertEqual([str(v) for v in via], ["203.0.113.252", "203.0.113.253"])

    def test_the_state_of_the_network(self):
        found = [self.parse(r) for r in (
            route(gateway="203.0.113.254"), route("203.0.113.0", 24, scope=firewall.RT_SCOPE_LINK),
            route("198.51.100.7", 32, scope=firewall.RT_SCOPE_LINK), route("198.18.0.0", 15, gateway="203.0.113.253"),
            route("203.0.113.1", 32, scope=254, kind=2))]   # the machine's own address, in table local
        gateways, local, bare = firewall.network_state(found)
        self.assertEqual([str(g) for g in gateways], ["203.0.113.253", "203.0.113.254"])
        self.assertEqual([str(n) for n in local], ["198.51.100.7/32", "203.0.113.0/24"])
        self.assertFalse(bare)
        self.assertTrue(firewall.network_state([self.parse(route(scope=firewall.RT_SCOPE_LINK))])[2])

    def test_a_dump_keeps_only_the_family_asked_for(self):
        # A kernel without IPv6 answers a request for IPv6 routes with every family's.
        v4 = route(gateway="203.0.113.254")
        v6 = struct.pack("=BBBBBBBBI", socket.AF_INET6, 0, 0, 0, 254, 3, 0, 1, 0) + \
            attribute(firewall.RTA_GATEWAY, ipaddress.ip_address("2001:db8::1").packed)
        answer = message(firewall.RTM_NEWROUTE, v4) + message(firewall.RTM_NEWROUTE, v6) + \
            message(firewall.NLMSG_DONE, struct.pack("=i", 0))
        fake = mock.MagicMock()
        fake.__enter__.return_value.recv.return_value = answer
        with mock.patch.object(firewall.socket, "socket", return_value=fake):
            self.assertEqual([str(g) for *_, via in firewall.routes(socket.AF_INET6) for g in via], ["2001:db8::1"])
            self.assertEqual([str(g) for *_, via in firewall.routes(socket.AF_INET) for g in via], ["203.0.113.254"])

    def test_messages_that_are_cut_short_are_not_read_past(self):
        whole = message(firewall.RTM_NEWROUTE, route(gateway="203.0.113.254"))
        self.assertEqual(len(list(firewall.messages(whole))), 1)
        self.assertEqual(list(firewall.messages(whole[:-3])), [])


class Rules(unittest.TestCase):
    def rules(self, **settings):
        conf = {"ALLOW_NETS": "", "BLOCK_NETS": "", **settings}
        with mock.patch.object(firewall, "setting", side_effect=lambda n: conf.get(n, "").replace(",", " ").split()), \
                mock.patch.object(firewall, "resolvers", return_value=[ipaddress.ip_address("203.0.113.53")]):
            state = firewall.State(["203.0.113.50"], [firewall.route(route(gateway="203.0.113.254")),
                                                      firewall.route(route("203.0.113.0", 24, scope=253))])
        return state, [line.strip() for line in firewall.rules(state).splitlines()]

    def test_the_exceptions_come_before_what_is_refused(self):
        _, lines = self.rules(ALLOW_NETS="10.1.2.0/24")
        chain = lines[lines.index("chain from_container {"):]
        order = [next(i for i, line in enumerate(chain) if line.startswith(text)) for text in (
            "ct state established", "fib daddr type", "ip daddr { 203.0.113.53 } meta l4proto { tcp, udp } th dport 53",
            'iifname { "htc-ep0", "chtc-ep0" } ip daddr { 203.0.113.50 } tcp dport 9618 accept',
            "ip daddr { 10.1.2.0/24 } accept", "ip daddr @blocked reject", "ip daddr @gateways reject",
            "tcp dport 25 reject", "rt ip nexthop @gateways accept", "reject with icmpx admin-prohibited")]
        self.assertEqual(order, sorted(order))
        self.assertEqual(chain[order[-1] + 1], "}", "nothing gets past the last reject")

    def test_the_gateways_are_the_only_list_of_this_machines_networks(self):
        state, lines = self.rules()
        self.assertIn("elements = { 203.0.113.254 }", lines)
        self.assertNotIn("203.0.113.0/24", "\n".join(lines))
        self.assertIn("203.0.113.0/24", state.blocked().split(","))
        self.assertIn("203.0.113.254/32", state.blocked().split(","))

    def test_a_bad_setting_stops_the_rules(self):
        with self.assertRaises(ValueError):
            self.rules(BLOCK_NETS="26.0.0.0/8,nonsense")

    def test_equal_states_make_equal_rules(self):
        self.assertEqual(self.rules()[0], self.rules()[0])
        self.assertNotEqual(self.rules()[0], self.rules(BLOCK_NETS="26.0.0.0/8")[0])


if __name__ == "__main__":
    unittest.main()
