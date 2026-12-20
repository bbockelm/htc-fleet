"""How the firewall reads the routes, and the rules it loads. Run: python3 -m unittest discover tests

tests/firewall.sh runs both on a real kernel."""
import ipaddress
import os
import socket
import struct
import tempfile
import unittest
from unittest import mock

from loading import load

firewall = load("firewall")


def message(kind, payload, flags=0):
    return struct.pack("=IHHII", 16 + len(payload), kind, flags, 0, 0) + payload + b"\0" * (-len(payload) % 4)


def attribute(kind, value):
    return struct.pack("=HH", 4 + len(value), kind) + value + b"\0" * (-len(value) % 4)


# The interfaces of the tests, by index: a LAN, a VPN's tunnel and loopback
LAN, VPN, LO = 2, 5, 1
INTERFACES = {LO: ("lo", 0x8 | 0x1), LAN: ("lan0", 0x2 | 0x1 | 0x1000), VPN: ("tun0", 0x10 | 0x80 | 0x1 | 0x1000),
              7: ("htc-ep0", 0x2 | 0x1), 8: ('wg"0', 0x10 | 0x1)}


def route(dst=None, dst_len=0, gateway=None, scope=0, kind=firewall.RTN_UNICAST, multipath=(), oif=LAN):
    attrs = b""
    if dst:
        attrs += attribute(firewall.RTA_DST, ipaddress.ip_address(dst).packed)
    if oif:
        attrs += attribute(firewall.RTA_OIF, struct.pack("=i", oif))
    if gateway:
        attrs += attribute(firewall.RTA_GATEWAY, ipaddress.ip_address(gateway).packed)
    if multipath:
        # Each hop is a gateway through the LAN, or (gateway or None, interface index).
        hops = b""
        for hop in multipath:
            g, index = hop if isinstance(hop, tuple) else (hop, LAN)
            inner = attribute(firewall.RTA_GATEWAY, ipaddress.ip_address(g).packed) if g else b""
            hops += struct.pack("=HBBi", 8 + len(inner), 0, 0, index) + inner
        attrs += attribute(firewall.RTA_MULTIPATH, hops)
    return struct.pack("=BBBBBBBBI", socket.AF_INET, dst_len, 0, 0, 254, 3, scope, kind, 0) + attrs


class Routes(unittest.TestCase):
    def parse(self, payload):
        return firewall.route(payload)

    def test_a_default_route_through_a_gateway(self):
        dst, kind, scope, hops = self.parse(route(gateway="203.0.113.254"))
        self.assertEqual((str(dst), kind, scope, hops), ("0.0.0.0/0", 1, 0, ((LAN, ipaddress.ip_address("203.0.113.254")),)))

    def test_a_network_the_machine_is_on(self):
        r = self.parse(route("203.0.113.0", 24, scope=firewall.RT_SCOPE_LINK))
        self.assertEqual((str(r.destination), r.scope, r.hops, r.gateways), ("203.0.113.0/24", firewall.RT_SCOPE_LINK, ((LAN, None),), []))

    def test_every_gateway_of_a_route_with_several(self):
        r = self.parse(route("128.104.0.0", 15, multipath=["203.0.113.252", ("10.8.0.1", VPN), (None, LAN)], oif=0))
        self.assertEqual([str(v) for v in r.gateways], ["203.0.113.252", "10.8.0.1"])
        self.assertEqual([i for i, _ in r.hops], [LAN, VPN, LAN], "each hop keeps its interface")

    def test_the_state_of_the_network(self):
        found = [self.parse(r) for r in (
            route(gateway="203.0.113.254"), route("203.0.113.0", 24, scope=firewall.RT_SCOPE_LINK),
            route("198.51.100.7", 32, scope=firewall.RT_SCOPE_LINK), route("128.104.0.0", 15, gateway="203.0.113.253"),
            route("203.0.113.1", 32, scope=254, kind=2))]   # the machine's own address, in table local
        n = firewall.network_state(found, INTERFACES)
        self.assertEqual([str(g) for g in n.gateways], ["203.0.113.253", "203.0.113.254"])
        self.assertEqual(n.refused_gateways, n.gateways)
        self.assertEqual([str(n) for n in n.local], ["198.51.100.7/32", "203.0.113.0/24"])
        self.assertFalse(n.bare_default)
        self.assertEqual((n.tunnels, n.tunnelled), ([], []), "tun0 has no route")
        self.assertTrue(firewall.network_state([self.parse(route(scope=firewall.RT_SCOPE_LINK))], INTERFACES).bare_default)

    def test_a_vpns_routes(self):
        # As a split-tunnel VPN sets them up: public networks and hosts through its tunnel,
        # with no gateway, the private ones it reaches, and one through a gateway in it.
        link = firewall.RT_SCOPE_LINK
        found = [self.parse(r) for r in (
            route(gateway="192.168.86.1"), route("192.168.86.0", 24, scope=link),
            route("128.105.82.0", 23, scope=link, oif=VPN), route("3.22.113.166", 32, scope=link, oif=VPN),
            route("10.0.0.0", 8, scope=link, oif=VPN), route("128.104.0.0", 16, gateway="10.8.0.1", oif=VPN),
            route("128.105.82.1", 32, scope=link, oif=VPN))]
        n = firewall.network_state(found, INTERFACES, [ipaddress.ip_address("128.105.82.1")])
        self.assertEqual([str(g) for g in n.gateways], ["192.168.86.1"], "a gateway through the tunnel does not count")
        self.assertEqual([str(g) for g in n.refused_gateways], ["10.8.0.1", "128.105.82.1", "192.168.86.1"])
        self.assertEqual([str(x) for x in n.local], ["192.168.86.0/24"])
        self.assertFalse(n.bare_default)
        self.assertEqual(n.tunnels, ["tun0"])
        self.assertEqual([str(x) for x in n.tunnelled], ["3.22.113.166/32", "10.0.0.0/8", "128.104.0.0/16", "128.105.82.0/23"])

    def test_a_default_route_through_a_tunnel_is_not_used(self):
        for r in (route(scope=firewall.RT_SCOPE_LINK, oif=VPN), route(gateway="10.8.0.1", oif=VPN)):
            n = firewall.network_state([self.parse(r)], INTERFACES)
            self.assertTrue(n.bare_default)
            self.assertEqual(n.gateways, [])

    def test_a_gateway_also_reached_through_a_tunnel_does_not_count(self):
        found = [self.parse(r) for r in (route(gateway="10.8.0.1"), route("128.104.0.0", 16, gateway="10.8.0.1", oif=VPN))]
        self.assertEqual(firewall.network_state(found, INTERFACES).gateways, [])

    def test_a_route_through_a_known_interface_that_is_not_point_to_point_is_local(self):
        for oif in (LAN, 7, LO):
            r = self.parse(route("198.51.100.0", 24, scope=firewall.RT_SCOPE_LINK, oif=oif))
            self.assertEqual([str(n) for n in firewall.network_state([r], INTERFACES).local], ["198.51.100.0/24"], oif)

    def test_an_interface_that_is_unknown_or_unnamed_is_a_tunnel(self):
        # 0: a route over a nexthop object, which names no interface; 9: one not listed
        for oif in (0, 9):
            found = [self.parse(r) for r in (route(gateway="203.0.113.254"), route("198.51.100.0", 24, scope=firewall.RT_SCOPE_LINK, oif=oif),
                                             route("128.104.0.0", 16, gateway="203.0.113.253", oif=oif), route(gateway="203.0.113.252", oif=oif))]
            n = firewall.network_state(found, INTERFACES)
            self.assertEqual([str(g) for g in n.gateways], ["203.0.113.254"], oif)
            self.assertEqual([str(x) for x in n.tunnelled], ["0.0.0.0/0", "128.104.0.0/16", "198.51.100.0/24"], oif)
            self.assertEqual((n.local, n.tunnels, n.bare_default), ([], [], True), oif)
        # A route over a nexthop object, as the kernel gives it without nexthop_compat_mode
        nh = struct.pack("=BBBBBBBBI", socket.AF_INET, 16, 0, 0, 254, 3, 0, 1, 0) + \
            attribute(firewall.RTA_DST, ipaddress.ip_address("128.104.0.0").packed) + attribute(30, struct.pack("=I", 7))
        self.assertEqual(self.parse(nh).hops, ((0, None),))

    def test_a_multipath_route_with_a_hop_through_a_tunnel(self):
        found = [self.parse(r) for r in (
            route(gateway="192.168.86.1"),
            route("128.104.0.0", 16, multipath=["192.168.86.1", ("10.8.0.1", VPN)], oif=0))]
        n = firewall.network_state(found, INTERFACES)
        self.assertEqual([str(g) for g in n.gateways], ["192.168.86.1"])
        self.assertEqual([str(g) for g in n.refused_gateways], ["10.8.0.1", "192.168.86.1"])
        self.assertEqual([str(x) for x in n.tunnelled], ["128.104.0.0/16"])
        self.assertEqual([str(x) for x in n.multipath], ["128.104.0.0/16"])
        self.assertEqual(n.tunnels, ["tun0"])
        self.assertFalse(n.bare_default)
        # Through the LAN alone, it is an ordinary route.
        n = firewall.network_state([self.parse(route("128.104.0.0", 16, multipath=["192.168.86.1", "192.168.86.2"], oif=0))], INTERFACES)
        self.assertEqual(([str(g) for g in n.gateways], n.tunnelled, n.multipath), (["192.168.86.1", "192.168.86.2"], [], []))

    def test_a_multipath_default_with_a_hop_through_a_tunnel(self):
        r = self.parse(route(multipath=["192.168.86.1", ("10.8.0.1", VPN)], oif=0))
        n = firewall.network_state([r], INTERFACES)
        self.assertTrue(n.bare_default)
        self.assertEqual([str(x) for x in n.multipath], ["0.0.0.0/0"])
        self.assertEqual([str(g) for g in n.gateways], ["192.168.86.1"])

    def test_a_far_end_is_never_a_gateway(self):
        # The window before a route through the far end is added, and a tunnel used only
        # by a multipath route
        n = firewall.network_state([self.parse(route(gateway="192.168.86.1"))], INTERFACES, [ipaddress.ip_address("128.105.82.1")])
        self.assertEqual([str(g) for g in n.gateways], ["192.168.86.1"])
        self.assertIn(ipaddress.ip_address("128.105.82.1"), n.refused_gateways)
        n = firewall.network_state([self.parse(route(gateway="128.105.82.1"))], INTERFACES, [ipaddress.ip_address("128.105.82.1")])
        self.assertEqual(n.gateways, [], "not even through the LAN")

    def test_the_point_to_point_interfaces(self):
        found = firewall.point_to_point({**INTERFACES, 10: ("wg0", 0x10 | 0x8), 11: ("ppp0", 0x10)})
        self.assertEqual(found, {VPN: "tun0", 8: 'wg"0', 11: "ppp0"}, "not loopback")

    def test_the_far_end_of_a_point_to_point_address(self):
        def address(local, remote):
            attrs = attribute(firewall.IFA_ADDRESS, ipaddress.ip_address(remote).packed)
            attrs += attribute(firewall.IFA_LOCAL, ipaddress.ip_address(local).packed)
            return struct.pack("=BBBBI", socket.AF_INET, 32, 0, 0, VPN) + attrs
        self.assertEqual(str(firewall.peer(address("10.99.0.1", "128.105.82.1"))), "128.105.82.1")
        self.assertIsNone(firewall.peer(address("203.0.113.1", "203.0.113.1")))
        answer = message(firewall.RTM_NEWADDR, address("10.99.0.1", "128.105.82.1")) + \
            message(firewall.RTM_NEWADDR, address("203.0.113.1", "203.0.113.1")) + message(firewall.NLMSG_DONE, struct.pack("=i", 0))
        fake = mock.MagicMock()
        fake.__enter__.return_value.recv.return_value = answer
        with mock.patch.object(firewall.socket, "socket", return_value=fake):
            self.assertEqual([str(p) for p in firewall.peers()], ["128.105.82.1"])

    def test_an_interface(self):
        payload = struct.pack("=BxHiII", 0, 65534, VPN, 0x10 | 0x1, 0) + attribute(firewall.IFLA_IFNAME, b"tun0\0")
        self.assertEqual(firewall.link(payload), (VPN, "tun0", 0x11))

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
            self.assertEqual([str(g) for r in firewall.routes(socket.AF_INET6) for g in r.gateways], ["2001:db8::1"])
            self.assertEqual([str(g) for r in firewall.routes(socket.AF_INET) for g in r.gateways], ["203.0.113.254"])

    def test_a_dump_of_the_interfaces(self):
        answer = message(firewall.RTM_NEWLINK, struct.pack("=BxHiII", 0, 1, LAN, 0x1003, 0) +
                         attribute(firewall.IFLA_IFNAME, b"lan0\0")) + message(firewall.NLMSG_DONE, struct.pack("=i", 0))
        fake = mock.MagicMock()
        fake.__enter__.return_value.recv.return_value = answer
        with mock.patch.object(firewall.socket, "socket", return_value=fake):
            self.assertEqual(firewall.links(), {LAN: ("lan0", 0x1003)})

    def test_messages_that_are_cut_short_are_not_read_past(self):
        whole = message(firewall.RTM_NEWROUTE, route(gateway="203.0.113.254"))
        self.assertEqual(len(list(firewall.messages(whole))), 1)
        self.assertEqual(list(firewall.messages(whole[:-3])), [])


class Rules(unittest.TestCase):
    def rules(self, pool=("203.0.113.50",), broker=(0, ()), found=(), far_ends=(), **settings):
        conf = {"ALLOW_NETS": "", "BLOCK_NETS": "", **settings}
        found = [route(gateway="203.0.113.254"), route("203.0.113.0", 24, scope=253), *found]
        with mock.patch.object(firewall, "setting", side_effect=lambda n: conf.get(n, "").replace(",", " ").split()), \
                mock.patch.object(firewall, "resolvers", return_value=[ipaddress.ip_address("203.0.113.53")]):
            state = firewall.State(list(pool), [firewall.route(r) for r in found], INTERFACES, (*broker, ""),
                                   [ipaddress.ip_address(a) for a in far_ends])
        return state, [line.strip() for line in firewall.rules(state).splitlines()]

    def test_the_exceptions_come_before_what_is_refused(self):
        _, lines = self.rules(ALLOW_NETS="10.1.2.0/24")
        chain = lines[lines.index("chain from_container {"):]
        order = [next(i for i, line in enumerate(chain) if line.startswith(text)) for text in (
            "ct state established", "fib daddr type", "ip daddr { 203.0.113.53 } meta l4proto { tcp, udp } th dport 53",
            'iifname { "htc-ep0", "chtc-ep0" } ip daddr { 203.0.113.50 } tcp dport 9618 accept',
            "ip daddr { 10.1.2.0/24 } accept", "ip daddr @blocked reject", "oifname . ip daddr @gateways reject",
            "tcp dport 25 reject", "oifname . rt ip nexthop @gateways accept", "reject with icmpx admin-prohibited")]
        self.assertEqual(order, sorted(order))
        self.assertEqual(chain[order[-1] + 1], "}", "nothing gets past the last reject")

    def test_the_gateways_are_the_only_list_of_this_machines_networks(self):
        state, lines = self.rules()
        self.assertIn('elements = { "lan0" . 203.0.113.254 }', lines)
        self.assertNotIn("203.0.113.0/24", "\n".join(lines))
        self.assertIn("203.0.113.0/24", state.blocked().split(","))
        self.assertIn("203.0.113.254/32", state.blocked().split(","))

    def test_nothing_leaves_through_a_vpn_but_the_exceptions(self):
        link = firewall.RT_SCOPE_LINK
        state, lines = self.rules(found=[route("128.105.82.0", 23, scope=link, oif=VPN),
                                         route("10.0.0.0", 8, scope=link, oif=VPN),
                                         route("172.20.0.0", 16, gateway="10.8.0.1", oif=VPN)], far_ends=["128.105.82.1"],
                                  broker=(443, ["128.105.82.217"]), ALLOW_NETS="128.105.83.0/24")
        self.assertIn('elements = { "lan0" . 203.0.113.254 }', lines, "gateways through the tunnel do not lead out")
        self.assertFalse([line for line in lines if line.startswith("oifname") and "accept" in line and "@gateways" not in line])
        blocked = state.blocked().split(",")
        for net in ("128.105.82.0/23", "128.105.82.1/32", "10.8.0.1/32", "172.20.0.0/16", "203.0.113.0/24", "10.0.0.0/8"):
            self.assertIn(net, blocked)
        chain = lines[lines.index("chain from_container {"):]
        refused = chain.index("ip daddr @blocked reject with icmp admin-prohibited")
        for exception in ('iifname { "htc-ep0", "chtc-ep0" } ip daddr { 128.105.82.217 } tcp dport 443 accept',
                          'iifname { "htc-ep0", "chtc-ep0" } ip daddr { 203.0.113.50 } tcp dport 9618 accept',
                          "ip daddr { 128.105.83.0/24 } accept"):
            self.assertLess(chain.index(exception), refused, exception)
        self.assertEqual(chain[chain.index("oifname . rt ip nexthop @gateways accept") + 1], "reject with icmpx admin-prohibited")

    def test_a_point_to_point_interface_without_routes_changes_nothing(self):
        before = self.rules()
        with mock.patch.dict(INTERFACES, {12: ("ccb0", 0x10 | 0x1)}):
            after = self.rules()
        self.assertEqual(before[0], after[0])
        self.assertEqual(after[0].tunnels, [])
        # Nor does one whose only route is to its far end
        with mock.patch.dict(INTERFACES, {12: ("ccb0", 0x10 | 0x1)}):
            state, lines = self.rules(found=[route("10.77.0.2", 32, scope=firewall.RT_SCOPE_LINK, oif=12)], far_ends=["10.77.0.2"])
        self.assertEqual(state.tunnels, [])
        self.assertIn('elements = { "lan0" . 203.0.113.254 }', lines, "its far end is no gateway")

    def test_a_gateway_is_matched_with_its_interface(self):
        with mock.patch.dict(INTERFACES, {13: ("eth1", 0x2 | 0x1)}):
            _, lines = self.rules(found=[route("10.9.0.0", 16, gateway="203.0.113.253", oif=13),
                                         route("10.10.0.0", 16, gateway="203.0.113.254", oif=13)])
        self.assertIn('elements = { "eth1" . 203.0.113.253, "eth1" . 203.0.113.254, "lan0" . 203.0.113.254 }', lines)
        self.assertIn("oifname . rt ip nexthop @gateways accept", lines)
        self.assertIn("oifname . ip daddr @gateways reject with icmp admin-prohibited", lines)
        # A name the rules may not hold is left out, so its gateway is no way out.
        with mock.patch.dict(INTERFACES, {12: ('e "x', 0x2 | 0x1)}):
            state, lines = self.rules(found=[route("10.9.0.0", 16, gateway="203.0.113.253", oif=12)])
        self.assertEqual(state.nexthops, [("lan0", ipaddress.ip_address("203.0.113.254"))])

    def test_a_network_spread_over_a_tunnel_and_the_lan_is_refused_outright(self):
        state, lines = self.rules(found=[route("128.104.0.0", 16, multipath=["203.0.113.254", ("10.8.0.1", VPN)], oif=0)],
                                  pool=["128.104.5.5"], broker=(443, ["128.104.6.6"]))
        self.assertIn('elements = { "lan0" . 203.0.113.254 }', lines)
        blocked = next(line for line in lines if line.startswith("elements = { 0.0.0.0/8"))
        self.assertIn("128.104.0.0/16", blocked)
        self.assertIn("128.104.0.0/16", state.blocked().split(","))
        chain = lines[lines.index("chain from_container {"):]
        refused = chain.index("ip daddr @blocked reject with icmp admin-prohibited")
        for exception in ('iifname { "htc-ep0", "chtc-ep0" } ip daddr { 128.104.5.5 } tcp dport 9618 accept',
                          'iifname { "htc-ep0", "chtc-ep0" } ip daddr { 128.104.6.6 } tcp dport 443 accept'):
            self.assertLess(chain.index(exception), refused, exception)

    def test_the_pool_is_reached_in_a_blocked_range(self):
        _, lines = self.rules(pool=["10.0.0.5"])
        chain = lines[lines.index("chain from_container {"):]
        pool = 'iifname { "htc-ep0", "chtc-ep0" } ip daddr { 10.0.0.5 } tcp dport 9618 accept'
        self.assertLess(chain.index(pool), chain.index("ip daddr @blocked reject with icmp admin-prohibited"))

    def test_the_pool_is_no_exception_when_htcondor_goes_through_the_broker(self):
        for outbound, want in (("", "cm.example.org"), ("false", "cm.example.org"), ("true", "")):
            conf = {"POOL": ["cm.example.org"], "OUTBOUND_CCB": outbound.split()}
            with mock.patch.object(firewall, "setting", side_effect=lambda n, c=conf: c.get(n, [])):
                self.assertEqual(firewall.pool_name(), want, outbound)
        self.assertEqual(firewall.lookup(""), [])
        _, lines = self.rules(pool=[])
        self.assertFalse([line for line in lines if "9618" in line])

    def test_the_broker_is_reached_at_its_public_addresses_only(self):
        broker = 'iifname { "htc-ep0", "chtc-ep0" } ip daddr { %s } tcp dport %d accept'
        link = firewall.RT_SCOPE_LINK
        refused = ["10.0.0.7", "192.168.86.9", "100.64.1.1", "198.18.0.5", "192.0.0.9", "240.0.0.1", "0.1.2.3",
                   "203.0.113.9", "203.0.113.254", "10.8.0.1", "128.105.82.1", "26.7.8.9"]
        state, lines = self.rules(broker=(443, ["128.105.82.217", *refused]), far_ends=["128.105.82.1"], BLOCK_NETS="26.0.0.0/8",
                                  found=[route("128.105.82.0", 23, scope=link, oif=VPN),
                                         route("172.20.0.0", 16, gateway="10.8.0.1", oif=VPN)])
        self.assertIn(broker % ("128.105.82.217", 443), lines, "a public address, through a tunnel")
        self.assertEqual([str(a) for a in state.broker], ["128.105.82.217"])
        chain = lines[lines.index("chain from_container {"):]
        self.assertLess(chain.index(broker % ("128.105.82.217", 443)), chain.index("ip daddr @blocked reject with icmp admin-prohibited"))
        # The owner's allowed networks are the exception.
        _, lines = self.rules(broker=(8443, ["10.0.0.7", "203.0.113.9"]), ALLOW_NETS="10.0.0.0/24")
        self.assertIn(broker % ("10.0.0.7", 8443), lines)
        _, lines = self.rules(broker=(443, ["203.0.113.9", "10.0.0.7"]))
        self.assertFalse([line for line in lines if "tcp dport 443" in line], "on the LAN or in a private range")
        _, lines = self.rules(broker=(0, ["128.105.82.217"]))
        self.assertNotIn("128.105.82.217", "\n".join(lines), "no broker is set")

    def test_the_reserved_ranges_are_refused(self):
        _, lines = self.rules()
        blocked = next(line for line in lines if line.startswith("elements = { 0.0.0.0/8"))
        for net in ("0.0.0.0/8", "192.0.0.0/24", "198.18.0.0/15", "240.0.0.0/4", "10.0.0.0/8", "100.64.0.0/10"):
            self.assertIn(net, blocked)

    def test_the_brokers_name_and_port(self):
        for url, want in (("wss://ccb.example.org/ccb/tunnel", ("ccb.example.org", 443)),
                          ("wss://ccb.example.org:8443/x", ("ccb.example.org", 8443)), ("", ("", 0))):
            with mock.patch.object(firewall, "setting", return_value=[url] if url else []):
                self.assertEqual(firewall.broker(), want, url)
        for url in ("wss://ccb.example.org:99999/x", "wss:///x", "gopher://ccb.example.org/x"):
            with mock.patch.object(firewall, "setting", return_value=[url]):
                with self.assertRaises(ValueError, msg=url):
                    firewall.broker()
                self.assertEqual(firewall.broker_state()[:2], (0, []), url)
                self.assertTrue(firewall.broker_state()[2], url)
        with mock.patch.object(firewall, "setting", return_value=["wss://ccb.example.org:8443/x"]), \
                mock.patch.object(firewall, "lookup", return_value=["128.105.82.217"]) as lookup:
            self.assertEqual(firewall.broker_state(), (8443, ["128.105.82.217"], ""))
            lookup.assert_called_once_with("ccb.example.org")
        with self.assertRaises(ValueError):
            with mock.patch.object(firewall, "resolvers", return_value=[]):
                firewall.State([], [], {}, (0, [], "the broker wss://x:99999 has no host or port"))

    def test_a_bad_setting_stops_the_rules(self):
        with self.assertRaises(ValueError):
            self.rules(BLOCK_NETS="26.0.0.0/8,nonsense")

    def test_equal_states_make_equal_rules(self):
        self.assertEqual(self.rules()[0], self.rules()[0])
        self.assertNotEqual(self.rules()[0], self.rules(BLOCK_NETS="26.0.0.0/8")[0])


class Windows(unittest.TestCase):
    """In WSL, Windows' report adds its networks to those refused, and decides whether its
    default route may be used."""

    def host(self, text, now=100.0, wsl=True):
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "htc-wsl")
            if wsl:
                os.mkdir(path)
                if text is not None:
                    with open(os.path.join(path, "host"), "w", encoding="utf-8") as f:
                        f.write(text)
            with mock.patch.object(firewall, "WINDOWS", path):
                return firewall.windows_host(now)

    REPORT = ("HostAddresses = 128.104.10.5, 172.28.0.1\nHostNets = 10.1.0.0/16, 128.104.10.0/24, 172.28.0.0/20\n"
              "DefaultRouteOK = True\nNetworkingMode = nat\nTime = 95\n")

    def test_not_wsl(self):
        self.assertIsNone(self.host(None, wsl=False))

    def test_a_fresh_report(self):
        nets, usable = self.host(self.REPORT)
        self.assertTrue(usable)
        self.assertEqual([str(n) for n in nets], ["10.1.0.0/16", "128.104.10.0/24", "172.28.0.0/20",
                                                  "128.104.10.5/32", "172.28.0.1/32"])

    def test_what_leaves_no_way_out(self):
        for text in (None, self.REPORT.replace("Time = 95", "Time = 80"), self.REPORT.replace("Time = 95", "Time = 101"),
                     self.REPORT.replace("DefaultRouteOK = True", "DefaultRouteOK = False"),
                     self.REPORT.replace("NetworkingMode = nat", "NetworkingMode = mirrored"),
                     self.REPORT.replace("Time = 95\n", "")):
            self.assertFalse(self.host(text)[1], text)

    def test_a_bad_network_stops_the_rules(self):
        with self.assertRaises(ValueError):
            self.host(self.REPORT.replace("10.1.0.0/16", "ten"))

    def rules(self, windows, **settings):
        conf = {"ALLOW_NETS": "", "BLOCK_NETS": "", **settings}
        found = [route(gateway="172.28.0.1"), route("172.28.0.0", 20, scope=253)]
        with mock.patch.object(firewall, "setting", side_effect=lambda n: conf.get(n, "").replace(",", " ").split()), \
                mock.patch.object(firewall, "resolvers", return_value=[]):
            state = firewall.State(["203.0.113.50"], [firewall.route(r) for r in found], INTERFACES,
                                   (443, ["198.51.100.9", "128.104.10.7"], ""), (), windows)
        return state, firewall.rules(state)

    def test_windows_networks_are_refused(self):
        state, text = self.rules(self.host(self.REPORT))
        self.assertIn('elements = { "lan0" . 172.28.0.1 }', text)
        self.assertIn("128.104.10.0/24", state.blocked().split(","))
        self.assertIn("128.104.10.0/24", text)
        # The broker is not reached on Windows' networks.
        self.assertIn("ip daddr { 198.51.100.9 } tcp dport 443 accept", text)

    def test_without_a_usable_default_route_there_is_no_gateway(self):
        state, text = self.rules(self.host(None))
        self.assertEqual(state.nexthops, [])
        self.assertNotIn('"lan0" . 172.28.0.1', text)
        self.assertIn("tcp dport 9618 accept", text)

    def test_a_report_of_no_networks_changes_nothing(self):
        self.assertEqual(self.rules(None)[0], self.rules(([], True))[0])

if __name__ == "__main__":
    unittest.main()
