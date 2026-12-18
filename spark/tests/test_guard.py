"""How the guard follows nftables' notifications. Run: python3 -m unittest discover tests

tests/firewall.sh runs it on a real kernel."""
import struct
import unittest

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


if __name__ == "__main__":
    unittest.main()
