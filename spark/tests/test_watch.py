"""What the watcher makes of the machine. Run: python3 -m unittest discover tests"""
import os
import tempfile
import unittest
from unittest import mock

from loading import load

watch = load("watch")


class GpuProcs(unittest.TestCase):
    ours = {10, 11}

    def count(self, output, ours=None, alive=lambda p: True):
        with mock.patch.object(watch, "run", return_value=output), \
                mock.patch.object(watch.shutil, "which", return_value="/usr/bin/nvidia-smi"), \
                mock.patch.object(watch, "our_pids", return_value=self.ours if ours is None else ours[0]), \
                mock.patch.object(watch.os.path, "exists", side_effect=alive):
            return watch.owner_gpu_procs()

    def test_our_jobs_do_not_count_as_the_owner(self):
        self.assertEqual(self.count("10\n"), 0)

    def test_the_owners_containers_and_shells_count(self):
        self.assertEqual(self.count("10\n20\n30\n"), 2)

    def test_a_process_that_has_exited_does_not_count(self):
        self.assertEqual(self.count("99\n", alive=lambda p: False), 0)

    def test_an_idle_gpu(self):
        self.assertEqual(self.count(""), 0)

    def test_a_failed_query_is_unknown_not_zero(self):
        self.assertIsNone(self.count(None))

    def test_nobody_uses_a_gpu_that_is_not_there(self):
        with mock.patch.object(watch.shutil, "which", return_value=None), \
                mock.patch.object(watch, "gpu_on_host", return_value=False), \
                mock.patch.object(watch, "run", return_value=None) as ran:
            self.assertEqual(watch.owner_gpu_procs(), 0)
        ran.assert_not_called()

    def test_a_gpu_that_cannot_be_asked_is_unknown(self):
        with mock.patch.object(watch.shutil, "which", return_value=None), \
                mock.patch.object(watch, "gpu_on_host", return_value=True):
            self.assertIsNone(watch.owner_gpu_procs())

    def test_the_hosts_gpu_is_seen_from_its_driver_or_device(self):
        for gpus, device, here in (([], False, False), (["/proc/driver/nvidia/gpus/0000:01:00.0"], False, True),
                                   ([], True, True)):
            with mock.patch.object(watch.glob, "glob", return_value=gpus), \
                    mock.patch.object(watch.os.path, "exists", side_effect=lambda p, d=device: d and p == "/host/dev/nvidiactl"):
                self.assertEqual(watch.gpu_on_host(), here, (gpus, device))

    def test_an_unreadable_slice_is_unknown(self):
        self.assertIsNone(self.count("10\n", ours=(None,)))

    def test_our_processes_are_all_those_under_the_slice(self):
        with tempfile.TemporaryDirectory() as d, mock.patch.object(watch, "OURS", d):
            self.assertIsNone(watch.our_pids())
            os.makedirs(d + "/htc-jobs.slice/docker-abc.scope")
            for where, pids in (("", ""), ("/htc-jobs.slice", ""), ("/htc-jobs.slice/docker-abc.scope", "7\n8\n")):
                with open(d + where + "/cgroup.procs", "w", encoding="ascii") as f:
                    f.write(pids)
            self.assertEqual(watch.our_pids(), {7, 8})


class Idle(unittest.TestCase):
    def idle(self, desktops, terminal=90000, uptime="90000.0 1.0"):
        with mock.patch.object(watch, "graphical_sessions",
                               return_value=None if desktops is None else set(desktops)), \
                mock.patch.object(watch, "desktop_idle", side_effect=(desktops or {}).get), \
                mock.patch.object(watch, "terminal_idle", return_value=terminal), \
                mock.patch.object(watch, "read", return_value=uptime):
            return watch.owner_idle()

    def test_nobody_logged_in(self):
        self.assertEqual(self.idle({}), 90000)

    def test_the_most_recent_activity_wins(self):
        self.assertEqual(self.idle({1000: 4000, 1001: 70}, terminal=500), 70)
        self.assertEqual(self.idle({1000: 4000}, terminal=3), 3)

    def test_an_unreadable_desktop_is_in_use(self):
        self.assertEqual(self.idle({1000: None}), 0)

    def test_unreadable_sessions_or_terminals_are_unknown(self):
        self.assertIsNone(self.idle(None))
        self.assertIsNone(self.idle({}, terminal=None))

    def test_gnome_reports_milliseconds(self):
        with mock.patch.object(watch, "run", return_value="(uint64 125499,)\n"), \
                mock.patch.object(watch, "processes_of", return_value=[(42, 1000)]):
            self.assertEqual(watch.desktop_idle(1000), 125)

    def test_the_bus_is_asked_as_its_user_until_a_process_leads_to_it(self):
        asked = []

        def run(_, **kwargs):
            asked.append((kwargs["user"], kwargs["group"], kwargs["env"]["DBUS_SESSION_BUS_ADDRESS"]))
            return "(uint64 9000,)" if len(asked) == 2 else None
        with mock.patch.object(watch, "run", side_effect=run), \
                mock.patch.object(watch, "processes_of", return_value=[(42, 1000), (43, 1000), (44, 1000)]):
            self.assertEqual(watch.desktop_idle(1000), 9)
        self.assertEqual(asked, [(1000, 1000, f"unix:path=/proc/{p}/root/run/user/1000/bus") for p in (42, 43)])

    def test_a_user_without_processes_is_unknown(self):
        with mock.patch.object(watch, "processes_of", return_value=[]):
            self.assertIsNone(watch.desktop_idle(1000))

    def test_terminals(self):
        with tempfile.NamedTemporaryFile() as a, tempfile.NamedTemporaryFile() as b:
            os.utime(a.name, (1000, 1000))
            os.utime(b.name, (1900, 1900))
            self.assertEqual(watch.terminal_idle(2000, [a.name, b.name, "/nonexistent"]), 100)
        self.assertIsNone(watch.terminal_idle(2000, []))

    def test_only_open_desktops_of_people_count(self):
        sessions = {
            "1": "UID=1000\nTYPE=wayland\nCLASS=user\nSTATE=active\n",
            "2": "UID=1001\nTYPE=tty\nCLASS=user\nSTATE=active\n",
            "c1": "UID=120\nTYPE=wayland\nCLASS=greeter\nSTATE=active\n",
            "4": "UID=1002\nTYPE=x11\nCLASS=user\nSTATE=closing\n",
            "5": "UID=1003\nTYPE=x11\nCLASS=user-early\nSTATE=online\n",
            "1.ref": "UID=9\nTYPE=wayland\nCLASS=user\n",
        }
        with tempfile.TemporaryDirectory() as d, mock.patch.object(watch, "SESSIONS", d):
            for name, text in sessions.items():
                with open(os.path.join(d, name), "w", encoding="ascii") as f:
                    f.write(text)
            self.assertEqual(watch.graphical_sessions(), {1000, 1003})
        with mock.patch.object(watch, "SESSIONS", "/nonexistent"):
            self.assertIsNone(watch.graphical_sessions())


class Pause(unittest.TestCase):
    def test_only_a_clear_no_counts(self):
        for text, want in ((None, True), ("", True), ("OwnerPaused = True\n", True), ("OwnerPaused = Fals", True),
                           ("X = 1\nOwnerPaused = False\n", False)):
            with mock.patch.object(watch, "read", return_value=text):
                self.assertIs(watch.paused(), want, text)


class Metered(unittest.TestCase):
    def test_only_a_clear_yes_counts(self):
        for text, want in ((None, False), ("", False), ("OwnerPaused = True\n", False), ("NetworkMetered = Tru\n", False),
                           ("OwnerPaused = False\nNetworkMetered = False\n", False),
                           ("OwnerPaused = False\nNetworkMetered = True\n", True)):
            with mock.patch.object(watch, "read", return_value=text):
                self.assertIs(watch.metered(), want, text)


class LoadAverage(unittest.TestCase):
    def test_our_jobs_do_not_count(self):
        load_ = watch.Load()
        with mock.patch.object(load_, "sample", side_effect=[(0, 100, 50), (5, 150, 100), (20, 320, 250), None]):
            # 220 busy seconds in 20, 200 of them ours
            self.assertEqual([load_.measure() for _ in range(4)], [None, None, 1.0, None])


class Report(unittest.TestCase):
    def test_classad_spelling(self):
        with tempfile.TemporaryDirectory() as d, mock.patch.object(watch, "REPORT", d + "/owner"):
            watch.report({"OwnerPaused": False, "OwnerGpuProcs": None, "Time": 5})
            with open(d + "/owner", encoding="ascii") as f:
                self.assertEqual(f.read(), "OwnerPaused = False\nOwnerGpuProcs = undefined\nTime = 5\n")

    def test_free_memory(self):
        self.assertEqual(watch.mem_available_mb("MemTotal: 9 kB\nMemAvailable:   20480 kB\n"), 20)



class WindowsOwner(unittest.TestCase):
    """In WSL, the owner is the one Windows reports."""

    def owner(self, text, now=100.0, wsl=True):
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "htc-wsl", "owner")
            if wsl:
                os.mkdir(os.path.dirname(path))
                if text is not None:
                    with open(path, "w", encoding="utf-8") as f:
                        f.write(text)
            with mock.patch.object(watch, "WINDOWS", path):
                return watch.windows_owner(now)

    def test_not_wsl(self):
        self.assertIsNone(self.owner(None, wsl=False))

    def test_a_fresh_report(self):
        text = ("OwnerIdleSeconds = 600\nOwnerLoad = 0.25\nOwnerOnBattery = False\nNetworkMetered = True\n"
                "Sessions = 1\nTime = 95.5\n")
        self.assertEqual(self.owner(text), {"OwnerIdleSeconds": 600, "OwnerLoad": 0.25, "OwnerOnBattery": False,
                                            "NetworkMetered": True})

    def test_undefined_values(self):
        text = "OwnerIdleSeconds = 0\nOwnerLoad = undefined\nOwnerOnBattery = True\nTime = 99\n"
        self.assertEqual(self.owner(text), {"OwnerIdleSeconds": 0, "OwnerLoad": None, "OwnerOnBattery": True,
                                            "NetworkMetered": None})

    def test_missing_old_or_from_the_future_is_unknown(self):
        unknown = {"OwnerIdleSeconds": None, "OwnerLoad": None, "OwnerOnBattery": None, "NetworkMetered": None}
        for text in (None, "OwnerIdleSeconds = 600\nTime = 80\n", "OwnerIdleSeconds = 600\nTime = 101\n",
                     "OwnerIdleSeconds = 600\n", "OwnerIdleSeconds = 600\nTime = soon\n"):
            self.assertEqual(self.owner(text), unknown, text)


if __name__ == "__main__":
    unittest.main()
