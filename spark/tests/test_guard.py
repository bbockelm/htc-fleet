"""How the guard follows nftables' notifications, and when it reports. Run: python3 -m unittest discover tests

tests/firewall.sh runs it on a real kernel."""
import os
import struct
import tempfile
import threading
import unittest
from unittest import mock

from loading import load
from test_firewall import attribute, message

guard = load("guard")


def nft(kind, table, family=guard.NFPROTO_INET, comment=None):
    attrs = attribute(1, table.encode() + b"\0")
    if comment:
        attrs += attribute(guard.NFTA_TABLE_USERDATA, b"\0" + bytes([len(comment) + 1]) + comment.encode() + b"\0")
    return message(guard.NFNL_SUBSYS_NFTABLES << 8 | kind, struct.pack("=BBH", family, 0, 0) + attrs)


NEWGEN = message(guard.NFNL_SUBSYS_NFTABLES << 8 | guard.NFT_MSG_NEWGEN, struct.pack("=BBH", 0, 0, 0) + attribute(1, b"\0\0\0\1"))
DELTABLE, NEWCHAIN, DELRULE, NEWSETELEM = 2, 3, 8, 12


class Notifications(unittest.TestCase):
    def setUp(self):
        self.t = guard.Transactions()
        self.t.ours.append("htc-ep guard 0011")

    def test_our_own_load_is_ours(self):
        data = nft(DELTABLE, "htc_ep", comment="htc-ep guard ffee") + nft(0, "htc_ep", comment="htc-ep guard 0011")
        self.assertFalse(self.t.read(data + nft(NEWCHAIN, "htc_ep") + NEWGEN))

    def test_a_flush_is_not(self):
        self.assertTrue(self.t.read(nft(DELTABLE, "other") + nft(DELTABLE, "htc_ep", comment="htc-ep guard 0011") + NEWGEN))

    def test_nor_a_change_to_a_rule_or_a_set(self):
        for kind in (DELRULE, NEWSETELEM):
            self.assertTrue(self.t.read(nft(kind, "htc_ep") + NEWGEN))

    def test_nor_a_table_loaded_by_another(self):
        self.assertTrue(self.t.read(nft(DELTABLE, "htc_ep") + nft(0, "htc_ep", comment="htc-ep guard 2222") + NEWGEN))

    def test_other_tables_and_families_do_not_count(self):
        self.assertFalse(self.t.read(nft(DELTABLE, "docker") + nft(DELTABLE, "htc_ep", family=2) + NEWGEN))

    def test_a_transaction_may_come_in_several_reads(self):
        self.assertFalse(self.t.read(nft(DELRULE, "htc_ep")))
        self.assertTrue(self.t.read(NEWGEN))
        self.assertFalse(self.t.read(NEWGEN))



class FakeState:
    def __init__(self, name):
        self.name, self.gateways, self.tunnels, self.bare_default = name, [], [], False

    def __eq__(self, other):
        return isinstance(other, FakeState) and other.name == self.name

    def blocked(self):
        return "10.0.0.0/8"


class Passes(unittest.TestCase):
    """Guard.apply, with the kernel left out."""

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.report = os.path.join(tmp.name, "guard")
        patch = mock.patch.object(guard, "REPORT", self.report)
        patch.start()
        self.addCleanup(patch.stop)
        g = guard.Guard.__new__(guard.Guard)
        g.lock, g.pool, g.broker, g.transactions, g.said = threading.Lock(), [], (0, [], ""), guard.Transactions(), {}
        g.state, g.listing, g.news, g.bare_default = FakeState("a"), "as loaded", "old news", False
        self.guard = g
        self.fw = mock.patch.multiple(guard.firewall, routes=mock.DEFAULT, links=mock.DEFAULT, peers=mock.DEFAULT, State=mock.DEFAULT, listed=mock.DEFAULT,
                                      load=mock.DEFAULT)
        self.mocks = self.fw.start()
        self.addCleanup(self.fw.stop)
        self.mocks["State"].return_value = FakeState("a")
        self.mocks["load"].return_value = "loaded again"
        with open(self.report, "w", encoding="utf-8") as f:
            f.write("Time = 1\n")

    def reported(self):
        return os.path.exists(self.report) and "BlockedNets" in open(self.report, encoding="utf-8").read()

    def test_the_report_is_refreshed_when_the_kernel_lists_what_was_loaded(self):
        self.mocks["listed"].return_value = "as loaded"
        self.assertTrue(self.guard.apply())
        self.mocks["load"].assert_not_called()
        self.assertTrue(self.reported())
        copy = os.path.join(os.path.dirname(self.report), "firewall", "guard")
        with open(self.report, encoding="utf-8") as one, open(copy, encoding="utf-8") as other:
            self.assertEqual(one.read(), other.read(), "the cache's copy")

    def test_rules_that_changed_are_loaded_again_before_the_report(self):
        self.mocks["listed"].return_value = "changed by something else"
        self.assertTrue(self.guard.apply())
        self.mocks["load"].assert_called_once()
        self.assertEqual(self.guard.listing, "loaded again")
        self.assertTrue(self.reported())

    def test_rules_that_cannot_be_loaded_again_withdraw_the_report(self):
        self.mocks["listed"].return_value = None
        self.mocks["load"].side_effect = OSError("the rules were loaded but are not listed")
        self.assertFalse(self.guard.apply())
        self.assertFalse(os.path.exists(self.report))

    def test_an_unexpected_error_withdraws_the_report_and_is_survived(self):
        copy = os.path.join(os.path.dirname(self.report), "firewall", "guard")
        os.makedirs(os.path.dirname(copy))
        with open(copy, "w", encoding="utf-8") as f:
            f.write("Time = 1\n")
        self.mocks["routes"].side_effect = TypeError("unexpected")
        self.assertFalse(self.guard.apply())
        self.assertFalse(os.path.exists(self.report))
        self.assertFalse(os.path.exists(copy), "the cache's copy")
        self.assertIsNone(self.guard.state)


class Stop(BaseException):
    """Ends a loop that would go on for ever."""


class Failures(unittest.TestCase):
    """What a guard that fails leaves behind."""

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.report = os.path.join(tmp.name, "guard")
        for name, value in (("REPORT", self.report), ("take_over", lambda: open(os.devnull, encoding="utf-8"))):
            patch = mock.patch.object(guard, name, value)
            patch.start()
            self.addCleanup(patch.stop)
        with open(self.report, "w", encoding="utf-8") as f:
            f.write("Time = 1\n")

    def main(self, failure):
        with mock.patch.object(guard, "Guard") as g, mock.patch("signal.signal"):
            g.return_value.run.side_effect = failure
            with self.assertRaises(type(failure)):
                guard.main()

    def test_a_guard_that_fails_withdraws_the_report(self):
        self.main(TypeError("unexpected"))
        self.assertFalse(os.path.exists(self.report))

    def test_a_guard_that_is_stopped_leaves_it_to_go_stale(self):
        self.main(SystemExit(0))
        self.assertTrue(os.path.exists(self.report))

    def test_a_guard_that_waits_for_the_lock_leaves_the_report_alone(self):
        def waiting():
            raise SystemExit(0)
        with mock.patch.object(guard, "take_over", waiting), self.assertRaises(SystemExit):
            guard.main()
        self.assertTrue(os.path.exists(self.report))

    def test_a_lookup_that_fails_is_survived(self):
        g = guard.Guard.__new__(guard.Guard)
        g.lock, g.pool, g.broker, g.said, g.look = threading.Lock(), [], (0, [], ""), {}, mock.Mock()
        g.poke = mock.Mock()
        with mock.patch.object(guard.firewall, "pool_name", return_value="cm.example.org"), \
                mock.patch.object(guard.firewall, "lookup", side_effect=[TypeError("unexpected"), ["192.0.2.80"], Stop()]), \
                mock.patch.object(guard.firewall, "broker_state", return_value=(9618, ["192.0.2.81"], "")), \
                mock.patch.object(guard, "say") as say, self.assertRaises(Stop):
            g.lookups()
        self.assertEqual((g.pool, g.broker), (["192.0.2.80"], (9618, ["192.0.2.81"], "")))
        g.poke.assert_called_once_with(b"p")
        say.assert_called_once_with("the pool and the broker could not be looked up: TypeError: unexpected")


if __name__ == "__main__":
    unittest.main()
