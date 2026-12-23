"""What is forwarded of HTCondor's logs, and the decisions that are logged.
Run: python3 -m unittest discover tests"""
import io
import os
import subprocess
import tempfile
import unittest
from unittest import mock

from loading import load

import htc_ep as cs

logs = load("logs")
probe = load("owner-probe")
watch = load("watch")
docker = load("docker")
vpn_check = load("vpn-check")
T = "12/16/26 17:53:31 "


class Clean(unittest.TestCase):
    def test_nothing_of_a_job(self):
        for line in (
                f"Attempting to run: {cs.LIB}/docker create --name X -e A=SECRET alpine ./run SECRET",
                f"'{cs.LIB}/docker start -a X' did not exit successfully (code 1); the first line of output was 'SECRET'.",
                "Failed to read job arguments from job ad: 'SECRET'.",
                "Aborting DockerProc::StartJob: bad environment SECRET",
                "JavaProc: Args=SECRET",
                "failed to transfer https://user:SECRET@example.org/x",
                "failed to transfer https://example.org/x?signature=SECRET",
                "Authorization: Bearer eyJhbGciSECRETabcdefghijklmnop.abc-def_1"):
            shown = logs.clean("starter", T + line)
            self.assertTrue(shown.startswith(T))
            self.assertNotIn("SECRET", shown)
        self.assertIsNone(logs.clean("starter", "SECRET after a line break in a variable"))

    def test_the_rest_is_shown(self):
        for name, line in (("starter", T + "Job 27.0 set to execute immediately"), ("startd", T + "slot1: State change"),
                           ("ccb", 'time=2026-12-16T17:42:32Z level=INFO msg="carrier ready"')):
            self.assertEqual(logs.clean(name, line), line)
        self.assertIsNone(logs.clean("startd", T + "STARTD_CRON job OWNER started. pid=742"))

    def test_lines_stay_lines(self):
        self.assertEqual(logs.clean("startd", T + "a\x1b[31mb\rc"), T + "a?[31mb?c")
        self.assertEqual(len(logs.clean("startd", T + "x" * 5000)), logs.LONGEST)


class Follow(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.path = tmp.name + "/StarterLog.slot1_1"

    def write(self, text, mode="a"):
        with open(self.path, mode, encoding="utf-8") as f:
            f.write(text)

    def shown(self, follower, now=0):
        out = io.StringIO()
        follower.show(out, lambda: now)
        self.addCleanup(lambda: follower.file.close())
        return out.getvalue().splitlines()

    def test_through_rotation(self):
        self.write(T + "one\n" + T + "tw")
        follower = logs.Follower(self.path)
        self.assertEqual(self.shown(follower), [f"starter slot1_1: {T}one"])
        self.write("o\n" + T + "three\n")
        os.rename(self.path, self.path + ".old")
        self.write(T + "four\n")
        self.assertEqual(self.shown(follower), [f"starter slot1_1: {T}{n}" for n in ("two", "three", "four")])
        os.rename(self.path, self.path + ".old")
        self.assertEqual(self.shown(follower), [])
        self.write(T + "five\n")
        self.assertEqual(self.shown(follower), [f"starter slot1_1: {T}five"])

    def test_a_flood_is_cut(self):
        self.write((T + "x\n") * 1000)
        follower = logs.Follower(self.path)
        self.assertEqual(len(self.shown(follower, now=600)), logs.PER_MINUTE)
        self.write(T + "y\n")
        self.assertEqual(self.shown(follower, now=660),
                         ["starter slot1_1: (700 lines left out)", f"starter slot1_1: {T}y"])


LIMITS = {"IDLE_SECONDS": "900", "OWNER_DISK_MB": "1000", "START_FREE_MB": "300", "EVICT_FREE_MB": "200", "HURRY_FREE_MB": "100"}
AWAY = {"OwnerPaused": False, "OwnerIdleSeconds": 1000, "OwnerGpuProcs": 0, "OwnerLoad": 0.5, "HostMemAvailableMb": 5000}


class Decide(unittest.TestCase):
    def decide(self, disk=5000, fault=None, draining=False, limits=None, connected=True, **seen):
        return probe.decide({**AWAY, **seen}, disk, fault, draining, LIMITS if limits is None else limits, connected)

    def test_away(self):
        self.assertEqual(self.decide(), (True, False, False, "idle for 16 min, load 0.5, 5000 MB of memory and 5000 MB of disk free"))

    def test_what_keeps_jobs_waiting(self):
        for change, why in (({"OwnerIdleSeconds": 900}, "active 15 min ago"), ({"OwnerIdleSeconds": 60}, "active 1 min ago"),
                            ({"OwnerLoad": 2.1}, "load is 2.1"), ({"OwnerLoad": None}, "load is unknown"),
                            ({"HostMemAvailableMb": 300}, "300 MB of memory"), ({"HostMemAvailableMb": 200}, "200 MB of memory"),
                            ({"HostMemAvailableMb": None}, "memory is unknown"), ({"draining": True}, "no more jobs"), ({"connected": False}, "no connection"),
                            ({"NetworkMetered": True}, "the network is metered")):
            *what, text = self.decide(**change)
            self.assertEqual(what, [False, False, False], change)
            self.assertIn(why, text)

    def test_what_makes_jobs_leave(self):
        for change, why in (({"OwnerIdleSeconds": 59}, "active 59 s ago"), ({"OwnerIdleSeconds": None}, "cannot be seen"),
                            ({"OwnerGpuProcs": 2}, "2 processes"), ({"OwnerGpuProcs": None}, "cannot be seen"),
                            ({"OwnerPaused": True}, "paused"), ({"OwnerPaused": None}, "cannot be seen"),
                            ({"OwnerOnBattery": True}, "battery"),
                            ({"HostMemAvailableMb": 199}, "199 MB of memory"), ({"disk": 1000}, "1000 MB of disk"),
                            ({"fault": "there is no network x"}, "no network x"), ({"limits": {}}, "not configured")):
            *what, text = self.decide(**change)
            self.assertEqual(what, [False, True, False], change)
            self.assertIn(why, text)

    def test_a_network_not_known_to_be_metered_is_not(self):
        for metered in (False, None):
            self.assertTrue(self.decide(NetworkMetered=metered)[0], metered)

    def test_what_the_cache_may_still_take_is_not_the_owners(self):
        limits = dict(LIMITS, OWNER_DISK_MB="3000", CACHE_DISK_MB="2000")
        self.assertTrue(self.decide(disk=1001, limits=limits)[0])
        self.assertTrue(self.decide(disk=1000, limits=limits)[1])

    def test_categories(self):
        def blocked(disk=5000, fault=None, draining=False, limits=None, connected=True, **seen):
            return probe.blocked_by(*probe.reasons({**AWAY, **seen}, disk, fault, draining, LIMITS if limits is None else limits, connected))
        self.assertEqual(blocked(), [])
        for change, want in (({"OwnerIdleSeconds": 30, "OwnerGpuProcs": 1}, ["owner"]), ({"OwnerPaused": True}, ["owner"]),
                             ({"OwnerIdleSeconds": None, "OwnerLoad": None}, ["unseen"]), ({"HostMemAvailableMb": 250}, ["memory"]),
                             ({"disk": 10}, ["disk"]), ({"OwnerLoad": 3.0}, ["load"]), ({"fault": "no network x"}, ["fault"]),
                             ({"connected": False}, ["vpn"]), ({"draining": True}, ["draining"]), ({"limits": {}}, ["fault"]),
                             ({"NetworkMetered": True}, ["metered"]), ({"NetworkMetered": True, "OwnerOnBattery": True}, ["owner", "metered"]),
                             ({"OwnerIdleSeconds": 120, "HostMemAvailableMb": 150, "draining": True}, ["memory", "owner", "draining"])):
            self.assertEqual(blocked(**change), want, change)

    def test_what_decides_the_state(self):
        def first(disk=5000, fault=None, draining=False, **seen):
            leave, wait = probe.reasons({**AWAY, **seen}, disk, fault, draining, LIMITS)
            return cs.first_blocked(leave + wait)
        self.assertEqual(first(), [])
        self.assertEqual(first(OwnerIdleSeconds=120, HostMemAvailableMb=250), [("owner", "the owner was active 2 min ago"),
                                                                             ("memory", "only 250 MB of memory are free")])
        self.assertEqual(first(OwnerIdleSeconds=120, draining=True), [("draining", "no more jobs are wanted")])
        self.assertEqual(first(OwnerLoad=None, draining=True, fault="no network x"), [("fault", "no network x"), ("unseen", "the owner's load is unknown")])

    def test_owner_back(self):
        def back(disk=5000, fault=None, **seen):
            return probe.owner_back(probe.reasons({**AWAY, **seen}, disk, fault, False, LIMITS)[0])
        self.assertFalse(back())
        for change in ({"OwnerIdleSeconds": 59}, {"OwnerIdleSeconds": None}, {"OwnerGpuProcs": 1}, {"OwnerPaused": True},
                       {"OwnerOnBattery": True}):
            self.assertTrue(back(**change), change)
        # Not the owner's: waiting for the owner to stay away, or what jobs must leave for otherwise.
        for change in ({"OwnerIdleSeconds": 120}, {"OwnerLoad": 3.0}, {"HostMemAvailableMb": 150}, {"disk": 10},
                       {"fault": "no network x"}):
            self.assertFalse(back(**change), change)

    def test_what_kills_jobs(self):
        self.assertEqual(self.decide(HostMemAvailableMb=99)[:3], (False, True, True))

    def test_an_old_report_says_nothing(self):
        text = "OwnerPaused = False\nOwnerIdleSeconds = 70\nOwnerGpuProcs = undefined\nOwnerLoad = 0.1\nTime = 100\n"
        for uptime, want in ((110, [False, 70, None, 0.1, None, None, None, None]), (200, [None] * 8)):
            with mock.patch.object(cs, "read", return_value=text), mock.patch.object(cs, "uptime", return_value=uptime):
                self.assertEqual(list(probe.seen_by_watch().values()), want)


class FarEnd(unittest.TestCase):
    def test_follows_the_brokers_log(self):
        with tempfile.TemporaryDirectory() as tmp:
            far_end = vpn_check.FarEnd(tmp + "/CcbLog")
            self.assertFalse(far_end.update())
            for text, want in (("** CCB starting", False), ("inside CCB registered upstream", True), ("rate limits", True),
                               ("upstream registration dropped; reconnecting", False), ("carrier session established", False),
                               ("upstream registration resumed", True),
                               ("upstream registration dropped; reconnecting", False),
                               ("upstream assigned this CCB a new tunnel contact; registrants", True), ("** CCB starting", False)):
                with open(tmp + "/CcbLog", "a", encoding="utf-8") as f:
                    f.write(f'time=2026-12-16T19:05:02.484Z level=INFO msg="{text}" pid=110\n')
                self.assertEqual(far_end.update(), want, text)
            far_end.log.file.close()


class PoolCCB(unittest.TestCase):
    AD = ('RequestsFailed = 1\nMyAddress = "<10.92.0.4:9618?%saddrs=10.92.0.4-9618&alias=spark&noUDP>"\n'
          'SharedPortCommandSinfuls = "<10.92.0.4:9618?alias=spark>"\n')

    def test_the_daemons_get_the_address_that_the_ccb_gave(self):
        def given(number):
            return self.AD % (f"CCBID=192.0.2.1:9618%3faddrs%3d192.0.2.1-9618%26alias%3dcm%26noUDP%26sock%3dcollector#{number}"
                              "&PrivNet=spark-1&")
        with tempfile.TemporaryDirectory() as tmp, mock.patch.object(vpn_check, "SHARED_PORT_AD", tmp + "/ad"), \
                mock.patch.object(vpn_check.subprocess, "run") as run:
            pool = vpn_check.PoolCCB(tmp + "/SharedPortLog")
            registered = ("CCBListener: registered with CCB server cm.example.org as ccbid "
                          "192.0.2.1:9618?addrs=192.0.2.1-9618&alias=cm&noUDP&sock=collector#")
            # What the log says, the address that the daemons see, whether they can be reached, whether the shared port is told
            for text, ad, want, told in (
                    ("** condor_shared_port (CONDOR_SHARED_PORT) STARTING UP", None, False, False),
                    ("CCBListener: connection to CCB server cm.example.org failed", self.AD % "", False, False),
                    (registered + "1", self.AD % "", False, True),
                    ("", given(1), True, False),
                    (registered + "1", given(1), True, False),
                    (registered + "12", given(1), False, True),
                    (registered + "1", given(12), False, True),
                    ("** condor_shared_port (CONDOR_SHARED_PORT) STARTING UP", given(1), False, False)):
                with open(tmp + "/SharedPortLog", "a", encoding="utf-8") as f:
                    f.write(f"12/19/26 19:45:15 {text}\n")
                if ad:
                    with open(tmp + "/ad", "w", encoding="utf-8") as f:
                        f.write(ad)
                run.reset_mock()
                self.assertEqual(pool.update(), want, text)
                self.assertEqual(run.called, told, text)
            pool.log.file.close()

    def test_the_shared_port_is_told_less_often(self):
        now = [0.0]
        with tempfile.TemporaryDirectory() as tmp, mock.patch.object(vpn_check, "SHARED_PORT_AD", tmp + "/ad"), \
                mock.patch.object(vpn_check.subprocess, "run") as run:
            with open(tmp + "/ad", "w", encoding="utf-8") as f:
                f.write(self.AD % "")
            with open(tmp + "/SharedPortLog", "w", encoding="utf-8") as f:
                f.write("12/19/26 19:45:15 CCBListener: registered with CCB server cm as ccbid 192.0.2.1:9618#1\n")
            pool = vpn_check.PoolCCB(tmp + "/SharedPortLog", clock=lambda: now[0])
            told = []
            for now[0] in range(0, 400, 5):
                run.reset_mock()
                self.assertFalse(pool.update())
                if run.called:
                    told.append(now[0])
            self.assertEqual(told, [0, 30, 90, 210])
            pool.log.file.close()

    def test_nothing_without_outbound_ccb(self):
        far_end, pool = mock.Mock(), mock.Mock()
        far_end.update.return_value, pool.update.return_value = True, True
        self.assertEqual(vpn_check.check(far_end, pool, False), (True, False))
        pool.update.assert_not_called()
        self.assertEqual(vpn_check.check(far_end, pool, True), (True, True))


class Settings(unittest.TestCase):
    DUMP = ("# Configuration from machine: spark\n\n# Parameters with names that match:\n"
            "HTC_EP_JOB_NETWORK = nat\nHTC_EP_IMAGE = ghcr.io/x/htc-ep@sha256:1\n"
            'DEFAULT_CONTAINER_IMAGE = "docker://ghcr.io/x/htc-ep@sha256:2"\n'
            "HTC_EP_ALLOWED_NETWORKS = \nHTC_EP_KILL_FREE_MEMORY = 6144\nKillFreeMemory = 6144\nSTART = True && Foo\n")

    def test_read_from_htcondor(self):
        done = subprocess.CompletedProcess([], 0, stdout=self.DUMP)
        with mock.patch.object(cs.subprocess, "run", return_value=done) as run:
            self.assertEqual(cs.settings(), {"JOB_NETWORK": "nat", "IMAGE": "ghcr.io/x/htc-ep@sha256:1",
                                             "DEFAULT_IMAGE": "ghcr.io/x/htc-ep@sha256:2", "ALLOW_NETS": "", "KILL_FREE_MB": "6144"})
        self.assertEqual(run.call_args.args[0], ["condor_config_val", "-dump", "-expanded"])

    def test_unreadable(self):
        for error in (OSError("no such file"), subprocess.CalledProcessError(1, "condor_config_val")):
            with mock.patch.object(cs.subprocess, "run", side_effect=error):
                self.assertEqual(cs.settings(), {})


class VpnWaiting(unittest.TestCase):
    def waiting(self, network, report, uptime=110, **more):
        with mock.patch.object(cs, "settings", return_value={"JOB_NETWORK": network, **more}), mock.patch.object(cs, "read", return_value=report), \
                mock.patch.object(cs, "uptime", return_value=uptime):
            return cs.vpn_waiting()

    def test_what_the_self_test_waits_for(self):
        self.assertEqual(self.waiting("nat", None), "")
        self.assertIn("not running", self.waiting("vpn", None))
        self.assertIn("not running", self.waiting("vpn", "Time = 100\nConnected = True\n", uptime=200))
        self.assertIn("not registered", self.waiting("vpn", "Time = 100\nConnected = False\n"))
        self.assertEqual(self.waiting("vpn", "Time = 100\nConnected = True\n"), "")
        self.assertEqual(self.waiting("vpn", "Time = 100\nConnected = True\nReachable = False\n", OUTBOUND_CCB="false"), "")

    def test_what_the_startd_waits_for(self):
        for network in ("vpn", "none"):
            self.assertIn("not running", self.waiting(network, None, OUTBOUND_CCB="true"))
            self.assertIn("at the other end", self.waiting(network, "Time = 100\nConnected = False\nReachable = True\n", OUTBOUND_CCB="true"))
            self.assertIn("the pool's CCB", self.waiting(network, "Time = 100\nConnected = True\nReachable = False\n", OUTBOUND_CCB="true"))
            self.assertEqual(self.waiting(network, "Time = 100\nConnected = True\nReachable = True\n", OUTBOUND_CCB="true"), "")


class Presence(unittest.TestCase):
    def test_one_line_when_the_owner_comes_and_goes(self):
        presence = watch.Presence()
        here = {**AWAY, "OwnerIdleSeconds": 3}
        self.assertIn("away", presence.update(AWAY, 0))
        self.assertIn("active 3 s ago", presence.update(here, 5))
        self.assertIsNone(presence.update(here, 10))
        self.assertIsNone(presence.update(AWAY, 100))
        self.assertIsNone(presence.update({**AWAY, "OwnerGpuProcs": 1}, 200))
        self.assertIsNone(presence.update(AWAY, 499))
        self.assertIn("away", presence.update(AWAY, 500))
        self.assertIsNone(presence.update(AWAY, 505))


class Result(unittest.TestCase):
    def test_how_a_container_ended(self):
        state = {"Running": False, "StartedAt": "2026-12-16T17:53:31.5Z", "FinishedAt": "2026-12-16T17:54:33.1Z",
                 "ExitCode": 3, "OOMKilled": False, "Error": ""}
        self.assertEqual(docker.result(state), "exit code 3 after 62 s")
        self.assertEqual(docker.result({**state, "OOMKilled": True}), "exit code 3 after 62 s, out of memory")
        self.assertEqual(docker.result({**state, "Running": True}), "killed")
        self.assertEqual(docker.result({**state, "StartedAt": "0001-01-01T00:00:00Z", "Error": "no such file"}),
                         "did not start: no such file")
        self.assertEqual(docker.job_of("HTCJob27_0_slot1_1_PID244"), "job 27.0 slot1_1")


if __name__ == "__main__":
    unittest.main()
