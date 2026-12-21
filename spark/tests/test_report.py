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
    {"State": "Unclaimed", "Activity": "Idle", "Cpus": 12, "GPUs": 0, "JobsBlockedBy": "", "JobsBlockedReason": ""},
    {"State": "Claimed", "Activity": "Busy", "Cpus": 4, "GPUs": 1, "JobsBlockedBy": "", "JobsBlockedReason": ""},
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
        answer = daemon if "-startd" in command else slots
        return subprocess.CompletedProcess(command, 0, stdout=answer if isinstance(answer, str) else json.dumps(answer))
    return run


def files(detected):
    return lambda path: {f"{cs.LOCAL}/detected.conf": detected, "/run/address": "<10.0.0.1:9618?addrs=x>\nCONDOR\n"}.get(path)


class Report(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        moved = mock.patch.object(report, "MOVED", os.path.join(self.dir.name, "bytes-moved.json"))
        moved.start()
        self.addCleanup(moved.stop)

    def report(self, slots=None, daemon=(), detected=READY, waiting=""):
        with mock.patch.object(cs, "read", side_effect=files(detected)), mock.patch.object(cs, "vpn_waiting", return_value=waiting), \
                mock.patch.object(subprocess, "run", side_effect=run_with(slots, daemon if isinstance(daemon, str) else list(daemon))), \
                mock.patch.object(report, "history", return_value=(3, 1, [])):
            return report.report()

    def test_what_jobs_have(self):
        got = self.report(SLOTS, [{"TotalTransferInputMB": 1.5, "TotalTransferOutputMB": 0.25}])
        self.assertEqual(got, {"JobsDone": 3, "JobsCut": 1, "Jobs": [], "CpusBusy": 6, "GpusBusy": 1, "BytesIn": 1572864, "BytesOut": 262144,
                               "JobsBlockedBy": "", "JobsReason": ""})

    def test_why_no_job_starts(self):
        why = "the owner was active 3 min ago; only 250 MB of memory are free"
        slots = [{"State": "Unclaimed", "Activity": "Idle", "Cpus": 20, "JobsBlockedBy": "owner, memory", "JobsBlockedReason": why}]
        got = self.report(slots)
        self.assertEqual((got["JobsBlockedBy"], got["JobsReason"], got["CpusBusy"], got["BytesIn"]), ("owner, memory", why, 0, 0))
        self.assertEqual(self.report(None)["JobsBlockedBy"], "fault")
        self.assertEqual(self.report([])["JobsBlockedBy"], "fault")

    def test_the_reason_goes_with_the_state(self):
        # Only the categories that decide the machine's state, so that the reason is theirs
        slots = [{"State": "Unclaimed", "Activity": "Idle", "Cpus": 20, "JobsBlockedBy": "owner, unseen, draining",
                  "JobsBlockedReason": "the owner's load is unknown"}]
        got = self.report(slots)
        self.assertEqual((got["JobsBlockedBy"], got["JobsReason"]), ("unseen", "the owner's load is unknown"))

    def test_before_owner_probe(self):
        got = self.report([{"State": "Unclaimed", "Activity": "Idle", "Cpus": 20}])
        self.assertEqual(got["JobsBlockedBy"], "starting")

    def test_values_that_cannot_be(self):
        slots = '[{"State": "Claimed", "Activity": "Busy", "Cpus": Infinity, "GPUs": NaN, "JobsBlockedBy": ""}]'
        got = self.report(slots, '[{"TotalTransferInputMB": Infinity, "TotalTransferOutputMB": 1e300}]')
        self.assertEqual((got["CpusBusy"], got["GpusBusy"], got["BytesIn"], got["BytesOut"]), (0, 0, 0, 0))
        got = self.report([{"State": "Claimed", "Activity": "Busy", "Cpus": 2**62, "GPUs": True, "JobsBlockedBy": ""}] * 4)
        self.assertEqual((got["CpusBusy"], got["GpusBusy"]), (0, 4))

    def test_bytes_when_the_startd_starts_again(self):
        def moved(daemon, slots=SLOTS):
            got = self.report(slots, daemon)
            return got["BytesIn"], got["BytesOut"]
        mb = 2**20
        self.assertEqual(moved([{"DaemonStartTime": 100, "TotalTransferInputMB": 2.0, "TotalTransferOutputMB": 1.0}]), (2 * mb, mb))
        self.assertEqual(moved([{"DaemonStartTime": 100, "TotalTransferInputMB": 3.0, "TotalTransferOutputMB": 1.0}]), (3 * mb, mb))
        self.assertEqual(moved([{"DaemonStartTime": 100}]), (3 * mb, mb))  # unknown, not zero
        self.assertEqual(moved([]), (3 * mb, mb))
        self.assertEqual(moved([], slots=None), (3 * mb, mb))
        self.assertEqual(moved([{"DaemonStartTime": 200, "TotalTransferInputMB": 0.0, "TotalTransferOutputMB": 0.0}]), (3 * mb, mb))
        self.assertEqual(moved([{"DaemonStartTime": 200, "TotalTransferInputMB": 5.0, "TotalTransferOutputMB": 0.5}]), (8 * mb, 1.5 * mb))
        self.assertEqual(moved([{"TotalTransferInputMB": 1.0, "TotalTransferOutputMB": 0.5}]), (9 * mb, 2 * mb))  # less: it started again
        self.assertEqual(self.report(detected="")["BytesIn"], 9 * mb)

    def test_before_the_startd(self):
        self.assertEqual(self.report(detected="")["JobsBlockedBy"], "selftest")
        got = self.report(detected=None, waiting="the VPN's broker or its Docker driver is not running")
        self.assertEqual(got, {"JobsDone": 3, "JobsCut": 1, "Jobs": [], "BytesIn": 0, "BytesOut": 0, "JobsBlockedBy": "vpn",
                               "JobsReason": "waiting for the VPN: the VPN's broker or its Docker driver is not running"})

    def test_in_time(self):
        given = []

        def run(command, timeout, **_):
            given.append(timeout)
            report._DEADLINE[0] -= 5  # pylint: disable=protected-access
            raise subprocess.TimeoutExpired(command, timeout)
        with mock.patch.object(subprocess, "run", side_effect=run):
            report._DEADLINE[0] = report.time.monotonic() + report.LIMIT  # pylint: disable=protected-access
            report.startd()
            report.query("<a>", ("State",))
            report.query("<a>", ("State",))
        self.assertTrue(given[0] <= report.LIMIT and given[1] <= report.LIMIT - 5 and given[2] <= report.LIMIT - 10, given)

    def test_printed(self):
        with mock.patch.object(report, "report", return_value={"CpusBusy": 2, "JobsBlockedBy": "owner", "JobsReason": 'a "b"\nc'}), \
                mock.patch("builtins.print") as said:
            report.main()
        self.assertEqual([c.args[0] for c in said.call_args_list], ["CpusBusy = 2", 'JobsBlockedBy = "owner"', "JobsReason = \"a 'b' c\""])

    def test_jobs_printed(self):
        job = {"ap": "ap1.example.org", "id": "12.0", "project": "Bio \"Lab\"", "start": 1766156400, "end": 1766160000, "ended": "done"}
        got = report.lines({"JobsDone": 1, "Jobs": [job], "JobsReason": "x"})
        self.assertEqual(got, ["JobsDone = 1", 'JobsReason = "x"',
                               'Jobs = [{"ap":"ap1.example.org","id":"12.0","project":"Bio \\"Lab\\"","start":1766156400,"end":1766160000,"ended":"done"}]'])
        self.assertEqual(report.lines({"JobsDone": 0, "Jobs": []}), ["JobsDone = 0"])
        # The report stays short enough for htc-zygote: the oldest jobs are left out.
        many = [dict(job, id=f"{i}.0", ap="a" * 128, project="p" * 128) for i in range(report.LIST)]
        got = report.lines({"JobsReason": "r" * 1000, "Jobs": many})
        listed = json.loads(got[-1].removeprefix("Jobs = "))
        self.assertLessEqual(len("".join(line + "\n" for line in got)), report.ROOM)
        self.assertTrue(0 < len(listed) < report.LIST)
        self.assertEqual(listed, many[:len(listed)])



def ad(cluster, **attrs):
    """A job's ad as the startd writes it to its history, here one that ran and ended on its own."""
    attrs = {"BadputCausedByDraining": "false", "BadputCausedByPreemption": "false", "ClusterId": cluster,
             "CompletionDate": 1766160000 + cluster, "Cmd": '"/home/alice/run.sh"', "Arguments": '"--secret x"',
             "ExitBySignal": "false", "ExitCode": 0, "GlobalJobId": f'"ap1.example.org#{cluster}.0#1766150000"',
             "Iwd": '"/home/alice/work"', "JobDuration": 61.5, "JobPid": 4242, "JobStatus": 4, "Owner": '"alice"', "ProcId": 0,
             "ProjectName": '"BioLab"', "RemoteWallClockTime": 3600, "StarterExitStatus": 0, "User": '"alice@example.org"', **attrs}
    lines = "".join(f"{name} = {value}\n" for name, value in sorted(attrs.items(), key=lambda a: len(a[0])) if value is not None)
    return f'{lines}*** Offset = 0 ClusterId = {cluster} ProcId = 0 Owner = "alice" CompletionDate = 1766160000 CurrentTime = 1766160000\n'


DONE = ad(1)
FAILED = ad(2, ExitCode=1)  # the job's own exit status says nothing of whether it was cut short
SEGFAULT = ad(3, ExitBySignal="true", ExitSignal=11, ExitCode=None)
PREEMPTED = ad(4, ExitBySignal="true", ExitSignal=15, ExitCode=None, BadputCausedByPreemption="true")
DRAINED = ad(5, BadputCausedByDraining="true")
STARTER_KILLED = ad(6, StarterExitStatus=9, JobDuration=None)
UNFINISHED = ad(7, JobDuration=None)  # an ExitCode from an earlier run, but this one did not end
NEVER_RAN = ad(8, JobPid=None, JobDuration=None, ExitCode=None, JobStatus=3)


class History(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)
        self.path = os.path.join(self.dir.name, "startd_history")
        self.counted = os.path.join(self.dir.name, "counted.json")
        self.ended = os.path.join(self.dir.name, "ended.json")

    def write(self, text, name="startd_history", mode="a"):
        with open(os.path.join(self.dir.name, name), mode) as f:
            f.write(text)

    def counts(self):
        return report.history(self.path, self.counted, self.ended)[:2]

    def jobs(self):
        return report.history(self.path, self.counted, self.ended)[2]

    def test_done_or_cut(self):
        self.assertEqual(self.counts(), (0, 0))
        self.write(DONE + FAILED + SEGFAULT + PREEMPTED + DRAINED + STARTER_KILLED + UNFINISHED + NEVER_RAN)
        self.assertEqual(self.counts(), (3, 4))
        self.assertEqual(self.counts(), (3, 4))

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
        self.write(DONE + STARTER_KILLED)
        self.assertEqual(self.counts(), (1, 1))
        os.rename(self.path, self.path + ".20261219T100000")
        self.write(DONE + DONE)
        self.write(PREEMPTED, name="startd_history.20261219T100000")
        self.assertEqual(self.counts(), (3, 2))
        os.unlink(self.path + ".20261219T100000")
        self.assertEqual(self.counts(), (3, 2))

    def test_inode_used_again(self):
        # Writing a file anew keeps its inode, as a new file may get a deleted one's.
        self.write(DONE + STARTER_KILLED)
        self.assertEqual(self.counts(), (1, 1))
        self.write(DONE, mode="w")  # shorter than what was read
        self.assertEqual(self.counts(), (2, 1))
        other = ad(9)  # the same at the start but for the job's ID in the banner
        self.write(other + PREEMPTED + DONE, mode="w")
        self.assertEqual(self.counts(), (4, 2))

    def test_counts_kept_elsewhere_are_bad(self):
        self.write(DONE)
        for bad in ("", "[]", '{"files": {"1": {"read": "x"}}, "gone": [0, 0]}', '{"files": {}, "gone": [1]}',
                    '{"files": {"%d": {"read": -5, "done": 0, "cut": 0, "banner": ""}}, "gone": [0, 0]}' % os.stat(self.path).st_ino):
            with open(self.counted, "w") as f:
                f.write(bad)
            self.assertEqual(self.counts(), (1, 0), bad)
        self.assertEqual(report.history(self.path, os.path.join(self.dir.name, "missing", "counted.json"), self.ended)[:2], (1, 0))

    def test_jobs_listed(self):
        self.write(DONE + PREEMPTED + NEVER_RAN + ad(9, ProjectName=None, GlobalJobId=None, RemoteWallClockTime=None))
        jobs = self.jobs()
        self.assertEqual(jobs, [
            {"id": "9.0", "end": 1766160009, "ended": "done"},  # what is missing is left out
            {"ap": "ap1.example.org", "id": "4.0", "project": "BioLab", "start": 1766156404, "end": 1766160004, "ended": "cut"},
            {"ap": "ap1.example.org", "id": "1.0", "project": "BioLab", "start": 1766156401, "end": 1766160001, "ended": "done"},
        ])
        # Nothing of who ran the job, or what
        said = json.dumps(jobs)
        for what in ("alice", "run.sh", "secret", "work", "Owner"):
            self.assertNotIn(what, said)
        # A job is listed once, and only the last ones are
        self.assertEqual(self.jobs(), jobs)
        os.unlink(self.counted)  # read again from the start
        self.assertEqual(self.jobs(), jobs)
        self.write("".join(ad(100 + i) for i in range(report.LIST)))
        self.assertEqual([j["id"] for j in self.jobs()], [f"{100 + i}.0" for i in reversed(range(report.LIST))])

    def test_job_values_that_cannot_be(self):
        self.write(ad(1, ProjectName='"tab\there"', GlobalJobId='"no-hashes"', RemoteWallClockTime=9e99)
                   + ad(2, ProjectName='"' + "p" * 129 + '"', GlobalJobId='"' + "a" * 129 + '#2.0#1"', RemoteWallClockTime=-5)
                   + ad(3, ProjectName='"say \\"hi\\""', CompletionDate=None) + ad(4, ProjectName="42", ClusterId='"x"'))
        self.assertEqual(self.jobs(), [{"id": "2.0", "end": 1766160002, "ended": "done"}, {"id": "1.0", "end": 1766160001, "ended": "done"}])
        with open(self.ended, "w") as f:
            f.write('[{"id": 5}]')
        self.write(ad(5, ProjectName='"say \\"hi\\""'))
        self.assertEqual(self.jobs()[0]["project"], 'say "hi"')


if __name__ == "__main__":
    unittest.main()
