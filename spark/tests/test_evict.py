"""What is killed when memory runs out. Run: python3 -m unittest discover tests"""
import os
import tempfile
import unittest
from unittest import mock

from loading import load

evict = load("evict")


class Kill(unittest.TestCase):
    def test_daemons_are_spared_and_the_starter_goes_first(self):
        names = {1: "ep", 11: "condor_startd", 12: "curl_plugin", 13: "condor_starter", 14: "condor_master",
                 15: "evict", 16: "skopeo"}
        killed = []
        with mock.patch.object(evict.glob, "glob", return_value=[f"/proc/{p}/comm" for p in names]), \
                mock.patch.object(evict.cs, "read", side_effect=lambda p: names[int(p.split("/")[2])] + "\n"), \
                mock.patch.object(evict.os, "kill", side_effect=lambda pid, _: killed.append(pid)):
            self.assertEqual(evict.kill_starters(), 3)
        self.assertEqual(killed, [13, 12, 16])

    def test_containers_go_through_their_common_cgroup(self):
        with tempfile.TemporaryDirectory() as d, mock.patch.object(evict, "JOBS", d + "/htc-jobs.slice"):
            self.assertFalse(evict.kill_containers())
            os.mkdir(evict.JOBS)
            self.assertTrue(evict.kill_containers())
            with open(evict.JOBS + "/cgroup.kill", encoding="ascii") as f:
                self.assertEqual(f.read(), "1")

    def test_unreadable_limits_mean_the_default(self):
        for limits, want in (({}, 6144), ({"KILL_FREE_MB": "x"}, 6144), ({"KILL_FREE_MB": "700"}, 700)):
            with mock.patch.object(evict.cs, "settings", return_value=limits):
                self.assertEqual(evict.floor_mb(), want)


if __name__ == "__main__":
    unittest.main()
