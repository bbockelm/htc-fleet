"""What ep report tells htc-zygote.
Run: python3 -m unittest discover tests"""
import json
import subprocess
import unittest
from unittest import mock

from loading import load

import htc_ep as cs

report = load("report")
READY = "HasSIF = True\nReadyDaemons = , STARTD\n"
SLOTS = [
    {"State": "Unclaimed", "Activity": "Idle", "Cpus": 12, "GPUs": 0, "JobsBlockedBy": "", "JobsReason": "idle for 20 min"},
    {"State": "Claimed", "Activity": "Busy", "Cpus": 4, "GPUs": 1, "JobsBlockedBy": "", "JobsReason": "idle for 20 min"},
    {"State": "Claimed", "Activity": "Retiring", "Cpus": 2, "GPUs": 0},
    {"State": "Claimed", "Activity": "Idle", "Cpus": 8, "GPUs": 0},
]


def run_with(slots, daemon):
    """A stand-in for subprocess.run that answers as condor_config_val and condor_status."""
    def run(command, **_):
        if command[0] == "condor_config_val":
            return subprocess.CompletedProcess(command, 0, stdout="/run/address\n")
        if slots is None:
            raise subprocess.CalledProcessError(1, command)
        return subprocess.CompletedProcess(command, 0, stdout=json.dumps(daemon if "-startd" in command else slots))
    return run


def files(detected):
    return lambda path: {f"{cs.LOCAL}/detected.conf": detected, "/run/address": "<10.0.0.1:9618?addrs=x>\nCONDOR\n"}.get(path)


class Report(unittest.TestCase):
    def report(self, slots=None, daemon=(), detected=READY, waiting=""):
        with mock.patch.object(cs, "read", side_effect=files(detected)), mock.patch.object(cs, "vpn_waiting", return_value=waiting), \
                mock.patch.object(subprocess, "run", side_effect=run_with(slots, list(daemon))):
            return report.report()

    def test_what_jobs_have(self):
        got = self.report(SLOTS, [{"TotalTransferInputMB": 1.5, "TotalTransferOutputMB": 0.25}])
        self.assertEqual(got, {"CpusBusy": 6, "GpusBusy": 1, "BytesIn": 1572864, "BytesOut": 262144, "JobsBlockedBy": "", "JobsReason": "idle for 20 min"})

    def test_why_no_job_starts(self):
        slots = [{"State": "Unclaimed", "Activity": "Idle", "Cpus": 20, "JobsBlockedBy": "owner, memory",
                  "JobsReason": "the owner was active 3 min ago; only 250 MB of memory are free"}]
        got = self.report(slots)
        self.assertEqual((got["JobsBlockedBy"], got["CpusBusy"], got["BytesIn"]), ("owner, memory", 0, 0))
        self.assertEqual(self.report(None)["JobsBlockedBy"], "fault")
        self.assertEqual(self.report([])["JobsBlockedBy"], "fault")

    def test_before_the_startd(self):
        self.assertEqual(self.report(detected="")["JobsBlockedBy"], "selftest")
        got = self.report(detected=None, waiting="the VPN's broker or its Docker driver is not running")
        self.assertEqual(got, {"JobsBlockedBy": "vpn", "JobsReason": "waiting for the VPN: the VPN's broker or its Docker driver is not running"})

    def test_printed(self):
        with mock.patch.object(report, "report", return_value={"CpusBusy": 2, "JobsBlockedBy": "owner", "JobsReason": 'a "b"\nc'}), \
                mock.patch("builtins.print") as said:
            report.main()
        self.assertEqual([c.args[0] for c in said.call_args_list], ["CpusBusy = 2", 'JobsBlockedBy = "owner"', "JobsReason = \"a 'b' c\""])


if __name__ == "__main__":
    unittest.main()
