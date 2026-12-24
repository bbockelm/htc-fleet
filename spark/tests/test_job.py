"""What the hook and the docker wrapper make of a job. Run: python3 -m unittest discover tests"""
import contextlib
import io
import os
import re
import tempfile
import unittest
from unittest import mock

from loading import load

import htc_ep as cs

hook = load("prepare-job")
docker = load("docker")

OWN = "ghcr.io/x/htc-ep@sha256:" + "a" * 64
SETTINGS = {"JOB_NETWORK": "nat", "IMAGE": OWN, "DEFAULT_IMAGE": "", "ALLOW_NETS": ""}


def run_hook(lines, address="93.184.216.34", settings=None, blocked="26.7.8.0/24"):
    """The hook's output for an ad, as a dictionary."""
    out = io.StringIO()
    with mock.patch.object(cs, "settings", return_value=settings or SETTINGS), \
            mock.patch.object(cs, "blocked_networks", return_value=None if blocked is None else cs.nets(blocked)), \
            mock.patch.object(hook.socket, "getaddrinfo", return_value=[(0, 0, 0, "", (address, 443))]), \
            mock.patch.object(hook.sys, "stdin", io.StringIO("\n".join(lines) + "\n")), \
            contextlib.redirect_stdout(out):
        hook.main()
    text = out.getvalue()
    for line in text.splitlines():
        assert re.fullmatch(r'\w+ = ("[^"\\]*"|\w+)', line), line
    return dict(line.split(" = ", 1) for line in text.splitlines())


DOCKER_JOB = ["JobUniverse = 5", "WantDocker = true", 'DockerImage = "alpine:3.22"']


class Hook(unittest.TestCase):
    def test_every_job_gets_the_network_of_the_setting(self):
        for setting, name in (("nat", "chtc-jobs"), ("none", "none"), ("vpn", "chtc-vpn")):
            settings = dict(SETTINGS, JOB_NETWORK=setting)
            for job in (["JobUniverse = 5"], DOCKER_JOB, ["JobUniverse = 5", "WantSIF = true"]):
                out = run_hook(job + ['DockerNetworkType = "host"'], settings=settings)
                self.assertEqual(out["DockerNetworkType"], f'"{name}"')
                self.assertEqual(out["WantDocker"], "True")

    def test_what_a_job_could_use_to_reach_out_is_cleared(self):
        out = run_hook(DOCKER_JOB + ['MountUnderScratch = "/../../etc"', 'ContainerServiceNames = "web"',
                                     'ToolDaemonCmd = "/bin/sh"', 'PreCmd = "/bin/sh"', "DockerSendCredentials = true",
                                     'DockerPullPolicy = "always"'])
        self.assertEqual([out[k] for k in ("MountUnderScratch", "ContainerServiceNames", "ToolDaemonCmd", "PreCmd",
                                           "PostCmd", "DockerSendCredentials", "DockerPullPolicy")],
                         ['""', '""', "undefined", "undefined", "undefined", "False", '""'])

    def test_the_image(self):
        self.assertEqual(run_hook(["JobUniverse = 5"])["DockerImage"], f'"{OWN}"')
        self.assertEqual(run_hook(DOCKER_JOB)["DockerImage"], '"alpine:3.22"')
        self.assertEqual(run_hook(["JobUniverse = 5", "WantContainer = true", "WantDockerImage = true",
                                   'ContainerImage = "docker://quay.io/a/b:1"'])["DockerImage"], '"quay.io/a/b:1"')
        sif = run_hook(["JobUniverse = 5", "WantContainer = true", "WantSIF = true", 'ContainerImage = "x.sif"'])
        self.assertEqual((sif["DockerImage"], sif["WantSIF"], sif["TransferExecutable"]), (f'"{OWN}"', "False", "False"))

    def test_what_is_not_the_name_of_an_image_is_refused(self):
        for value in ('"--privileged"', '"-v/:/x"', '"a b"', '"a\\"\\nWantDocker = False"', '"a\\nb"', '"a/B"', '""',
                      'strcat("al","pine")', "undefined", '"alpine" + "x"', '"alpine:3.22" ', '"../x"', '"a@sha256:12"'):
            out = run_hook(["JobUniverse = 5", "WantDocker = true", f"DockerImage = {value}"])
            self.assertEqual(out["HookStatusCode"], "1", value)
            self.assertNotIn("DockerImage", out)

    def test_flags_that_are_expressions_are_refused(self):
        for flag in ("WantDocker", "WantSIF", "WantContainer"):
            out = run_hook(["JobUniverse = 5", f"{flag} = (1 == 1)"])
            self.assertEqual(out["HookStatusCode"], "1", flag)

    def test_only_vanilla_jobs(self):
        for universe in ("JobUniverse = 10", "JobUniverse = 13", "JobUniverse = 4 + 1", "X = 1"):
            self.assertEqual(run_hook([universe])["HookStatusCode"], "1")

    def test_registries_near_the_owner_are_refused(self):
        for address in ("192.168.1.5", "127.0.0.1", "10.0.0.1", "169.254.169.254", "100.64.0.1", "26.7.8.9", "::1",
                        "fd00::1", "::ffff:10.0.0.1"):
            self.assertIn("private or local", run_hook(DOCKER_JOB, address=address)["HookStatusMessage"], address)
        allowed = dict(SETTINGS, ALLOW_NETS="10.0.0.0/24")
        self.assertNotIn("HookStatusCode", run_hook(DOCKER_JOB, address="10.0.0.1", settings=allowed))

    def test_a_machine_that_is_not_ready_sends_the_job_back(self):
        self.assertEqual(run_hook(DOCKER_JOB, blocked=None)["HookStatusCode"], "300")
        self.assertEqual(run_hook(DOCKER_JOB, settings={"ALLOW_NETS": ""})["HookStatusCode"], "300")


SANDBOX = cs.EXECUTE + "/dir_12"
STARTER = ["--cpu-shares=100", "--memory=200m", "--cap-drop=all", "--cap-add=SYS_PTRACE", "--security-opt",
           "no-new-privileges", "--init", "--name", "HTCJob4_0_slot1_1_PID12", "--label=org.htcondorproject=True",
           "--log-driver", "none", "-e", "A=--privileged", "-e", "NVIDIA_VISIBLE_DEVICES=all", "--volume",
           f"{SANDBOX}:{SANDBOX}", "--volume", f"{SANDBOX}/scratch:{SANDBOX}/scratch", "--device", "/dev/nvidiactl",
           "--workdir", f"{SANDBOX}/scratch", "--user", "1900000001:1900000001", "--group-add", "1900000001",
           "--network=chtc-jobs", "--hostname", "u-4.0-spark"]


class Registry(unittest.TestCase):
    def test_where_an_image_comes_from(self):
        hub = ("registry-1.docker.io", 443)
        for image, want in (("alpine", hub), ("a/b", hub), ("nas/b", hub), ("NAS/b", ("NAS", 443)),
                            ("localhost/b", ("localhost", 443)), ("nas:80/b", ("nas", 80)), ("ghcr.io/b", ("ghcr.io", 443))):
            self.assertEqual(cs.registry(image), want)


class Wrapper(unittest.TestCase):
    def create(self, args, files=None):
        with mock.patch.object(cs, "read", side_effect=(files or {cs.LOCAL + "/cgroup-parent": "htc-jobs.slice\n"}).get):
            return docker.create_command(args, SETTINGS)

    def refused(self, args):
        with self.assertRaises(SystemExit) as raised:
            self.create(args)
        return str(raised.exception)

    def test_a_job(self):
        out = self.create(STARTER + ["alpine:3.22", "./run", "--network=host"])
        image = out.index("chtc-job/alpine:3.22")
        self.assertEqual(out[image + 1:], ["./run", "--network=host"])
        options = out[:image]
        self.assertEqual([o for o in options if "network" in o or "volume" in o or "cap" in o or "device" in o],
                         ["--cap-drop=ALL", "--network=chtc-jobs", f"--volume={SANDBOX}:{SANDBOX}"])
        self.assertIn("--cgroup-parent=htc-jobs.slice", options)
        self.assertIn("--env=A=--privileged", options)
        self.assertFalse([o for o in options if "NVIDIA" in o or "seccomp" in o])
        self.assertTrue(all(o.startswith("-") for o in options[2:] if o != "no-new-privileges"))

    def test_the_cache_if_there_is_one(self):
        self.assertFalse([o for o in self.create(STARTER + ["alpine"]) if "cache" in o.lower()])
        alone = [o.replace("--network=chtc-jobs", "--network=none") for o in STARTER] + ["alpine"]
        with tempfile.TemporaryDirectory() as d, mock.patch.object(cs, "CACHE_SOCKET", d + "/pelican.sock"):
            with open(d + "/pelican.sock", "w", encoding="utf-8"):
                pass
            options = self.create(STARTER + ["-e", "HTC_EP_PELICAN_CACHE=x", "alpine"])
            with mock.patch.object(cs, "read", return_value="htc-jobs.slice\n"):
                without = docker.create_command(alone, dict(SETTINGS, JOB_NETWORK="none"))
        self.assertIn(f"--mount=type=bind,source={d},target={d},readonly", options)
        self.assertEqual([o for o in options if "PELICAN" in o][-1], f"--env=HTC_EP_PELICAN_CACHE=unix://{d}/pelican.sock,+")
        self.assertIn("--network=none", without)
        self.assertFalse([o for o in without if "cache" in o.lower() or "PELICAN" in o], "a job with no network")

    def test_a_sif_job_gets_the_cache_only_where_the_wrapper_gave_it(self):
        run_sif = load("run-sif")
        with tempfile.TemporaryDirectory() as d, mock.patch.object(run_sif, "CACHE", d):
            for value, want in (("", False), ("unix://x,+", True)):
                with mock.patch.dict(os.environ, HTC_EP_PELICAN_CACHE=value):
                    command = run_sif.apptainer("/s")
                pairs = list(zip(command, command[1:]))
                self.assertEqual(("-B", d) in pairs, want, value)

    def test_only_apptainer_gets_the_looser_profiles(self):
        files = {cs.LOCAL + "/cgroup-parent": "x", "/proc/self/attr/apparmor/current": "htc-ep (enforce)\n"}
        out = self.create(STARTER + [OWN, "run-sif"], files)
        self.assertIn(f"seccomp={cs.LIB}/seccomp.json", out)
        self.assertIn("apparmor=htc-ep", out)
        self.assertNotIn("apparmor=htc-ep", self.create(STARTER + ["alpine"], files))

    def test_apparmor_only_from_an_apparmor_label(self):
        for files, want in (
            ({"/proc/self/attr/current": "htc-ep (enforce)\n"}, ["apparmor=htc-ep"]),
            ({"/proc/self/attr/current": "system_u:system_r:spc_t:s0\0"}, []),
            ({"/proc/self/attr/current": "unconfined\n"}, []),
            ({}, []),
        ):
            files = {cs.LOCAL + "/cgroup-parent": "x", **files}
            out = self.create(STARTER + [OWN, "run-sif"], files)
            self.assertEqual([o for o in out if "apparmor" in o], want, files)

    def test_the_vpn_is_the_only_network_and_resolver(self):
        args = ["--network=chtc-vpn" if a.startswith("--network") else a for a in STARTER]
        for image in ("alpine", OWN):
            with mock.patch.dict(SETTINGS, JOB_NETWORK="vpn"):
                out = self.create(args + [image])
            self.assertEqual([o for o in out if o.startswith(("--network", "--dns"))], ["--network=chtc-vpn", "--dns=10.77.0.1"])

    def test_options_the_starter_does_not_use_are_refused(self):
        for extra in (["--privileged"], ["-p", "80"], ["--mount", "type=bind,source=/,target=/x"], ["--pid=host"],
                      ["--volumes-from=x"], ["--init=false"], ["-v", "/:/x"]):
            self.assertIn("not allowed", self.refused(STARTER + extra + ["alpine"]))

    def test_mounts_outside_the_sandbox_are_refused(self):
        for volume in ("/:/host", f"{SANDBOX}/../../../../etc:/etc", f"{SANDBOX}/tmp:/tmp", f"{SANDBOX}:{SANDBOX}:z",
                       f"{cs.EXECUTE}/dir_13:{cs.EXECUTE}/dir_13", f"{cs.EXECUTE}:{cs.EXECUTE}"):
            self.refused(STARTER + ["--volume", volume, "alpine"])

    def test_other_values_are_refused(self):
        def swap(old, new):
            return [new if a == old else a for a in STARTER] + ["alpine"]
        for old, new in (("--network=chtc-jobs", "--network=host"), ("--network=chtc-jobs", "--init"),
                         ("1900000001:1900000001", "0:0"), ("1900000001:1900000001", "1000:1000"),
                         ("HTCJob4_0_slot1_1_PID12", "spark-ep"), (f"{SANDBOX}/scratch", "/etc"),
                         ("--memory=200m", "--memory=0"), ("--memory=200m", "--init")):
            self.refused(swap(old, new))

    def test_an_image_cannot_be_an_option(self):
        for image in ("--privileged", "--volume=/:/x:rw", "a b", "ALPINE"):
            with self.assertRaises((SystemExit, ValueError)):
                self.create(STARTER + [image, "x"])

    def test_names_of_images_on_this_machine(self):
        digest = "b" * 64
        for image, want in (("ubuntu", "chtc-job/ubuntu:latest"), ("Example.org:5000/a/b:1", "chtc-job/example.org_5000/a/b:1"),
                            (f"a/b:1@sha256:{digest}", f"chtc-job/a/b:sha256-{digest}"), (OWN, OWN),
                            (f"htcondor.org/u_at_x/a/b@sha256:{digest}", f"htcondor.org/u_at_x/a/b:sha256-{digest}")):
            self.assertEqual(docker.local(image, SETTINGS), want)


class Gpu(unittest.TestCase):
    def args(self, device):
        with mock.patch.object(cs.os.path, "exists", side_effect=lambda p: device and p == "/dev/nvidiactl"), \
                mock.patch.object(cs, "read", return_value="--gpus all\n--env NVIDIA_DRIVER_CAPABILITIES=compute,utility\n"):
            return docker.confinement(False)

    def test_a_job_gets_the_gpu_of_its_execution_point(self):
        self.assertIn("--gpus", self.args(True))

    def test_without_a_gpu_a_job_asks_for_none(self):
        self.assertNotIn("--gpus", self.args(False))


if __name__ == "__main__":
    unittest.main()
