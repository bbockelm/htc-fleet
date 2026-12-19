"""What ep report tells htc-zygote.
Run: python3 -m unittest discover tests"""
import json
import os
import subprocess
import tempfile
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
                mock.patch.object(subprocess, "run", side_effect=run_with(slots, list(daemon))), \
                mock.patch.object(report, "history", return_value=(3, 1)):
            return report.report()

    def test_what_jobs_have(self):
        got = self.report(SLOTS, [{"TotalTransferInputMB": 1.5, "TotalTransferOutputMB": 0.25}])
        self.assertEqual(got, {"JobsDone": 3, "JobsCut": 1, "CpusBusy": 6, "GpusBusy": 1, "BytesIn": 1572864, "BytesOut": 262144,
                               "JobsBlockedBy": "", "JobsReason": "idle for 20 min"})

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
        self.assertEqual(got, {"JobsDone": 3, "JobsCut": 1, "JobsBlockedBy": "vpn",
                               "JobsReason": "waiting for the VPN: the VPN's broker or its Docker driver is not running"})

    def test_printed(self):
        with mock.patch.object(report, "report", return_value={"CpusBusy": 2, "JobsBlockedBy": "owner", "JobsReason": 'a "b"\nc'}), \
                mock.patch("builtins.print") as said:
            report.main()
        self.assertEqual([c.args[0] for c in said.call_args_list], ["CpusBusy = 2", 'JobsBlockedBy = "owner"', "JobsReason = \"a 'b' c\""])



def ad(cluster, **attrs):
    """A job's ad as the startd writes it to its history."""
    attrs = {"BadputCausedByDraining": "false", "BadputCausedByPreemption": "false", "ClusterId": cluster,
             "ExitBySignal": "false", "JobStatus": 4, "Owner": '"alice"', "ProcId": 0, **attrs}
    lines = "".join(f"{name} = {value}\n" for name, value in attrs.items() if value is not None)
    return f'{lines}*** Offset = 0 ClusterId = {cluster} ProcId = 0 Owner = "alice" CompletionDate = 1766160000 CurrentTime = 1766160000\n'


DONE = ad(1, ExitCode=0)
FAILED = ad(2, ExitCode=1)  # the job's own exit status says nothing of whether it was cut short
PREEMPTED = ad(3, ExitBySignal="true", ExitSignal=15, BadputCausedByPreemption="true")
DRAINED = ad(4, ExitCode=0, BadputCausedByDraining="true")
KILLED = ad(5, ExitBySignal="true", ExitSignal=9)
NO_EXIT = ad(6, JobStatus=3)  # the starter went away first


class History(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.path = os.path.join(self.dir.name, "startd_history")
        self.counted = os.path.join(self.dir.name, "counted.json")

    def write(self, text, name="startd_history", mode="a"):
        with open(os.path.join(self.dir.name, name), mode) as f:
            f.write(text)

    def counts(self):
        return report.history(self.path, self.counted)

    def test_done_or_cut(self):
        self.assertEqual(self.counts(), (0, 0))
        self.write(DONE + FAILED + PREEMPTED + DRAINED + KILLED + NO_EXIT)
        self.assertEqual(self.counts(), (2, 4))
        self.assertEqual(self.counts(), (2, 4))

    def test_read_once(self):
        self.write(DONE + PREEMPTED[:40])
        self.assertEqual(self.counts(), (1, 0))
        self.write(PREEMPTED[40:-1])  # an ad without the end of its last line is not whole
        self.assertEqual(self.counts(), (1, 0))
        self.write("\n" + DONE)
        self.assertEqual(self.counts(), (2, 1))
        with open(self.counted) as f:
            self.assertEqual(json.load(f)["files"].popitem()[1]["read"], len(DONE + PREEMPTED + DONE))

    def test_rotated(self):
        self.write(DONE + KILLED)
        self.assertEqual(self.counts(), (1, 1))
        os.rename(self.path, self.path + ".20261219T100000")
        self.write(DONE + DONE)
        self.write(PREEMPTED, name="startd_history.20261219T100000")
        self.assertEqual(self.counts(), (3, 2))
        os.unlink(self.path + ".20261219T100000")
        self.assertEqual(self.counts(), (3, 2))

    def test_inode_used_again(self):
        self.write(DONE + KILLED)
        self.assertEqual(self.counts(), (1, 1))
        with open(self.counted) as f:
            state = json.load(f)
        inode = str(os.stat(self.path).st_ino)
        state["files"][inode]["head"] = "MyType = " + state["files"][inode]["head"][9:]
        with open(self.counted, "w") as f:
            json.dump(state, f)
        self.assertEqual(self.counts(), (2, 2))  # the old file's counts stay, and the new one counts from its start

    def test_counts_kept_elsewhere_are_bad(self):
        self.write(DONE)
        for bad in ("", "[]", '{"files": {"1": {"read": "x"}}, "gone": [0, 0]}', '{"files": {}, "gone": [1]}'):
            with open(self.counted, "w") as f:
                f.write(bad)
            self.assertEqual(self.counts(), (1, 0), bad)
        self.assertEqual(report.history(self.path, os.path.join(self.dir.name, "missing", "counted.json")), (1, 0))


if __name__ == "__main__":
    unittest.main()
