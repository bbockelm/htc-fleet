"""The release that tools/release writes, and tools/release-diff. Run: python3 -m unittest discover tests"""
import base64
import importlib.machinery
import importlib.util
import json
import os
import re
import subprocess
import sys
import tempfile
import unittest

TOP = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..")
IMAGES = ["ghcr.io/x/htc-ep@sha256:" + c * 64 for c in "ab"]


def load_tool():
    """tools/release, as a module."""
    loader = importlib.machinery.SourceFileLoader("release_tool", os.path.join(TOP, "tools", "release"))
    module = importlib.util.module_from_spec(importlib.util.spec_from_loader("release_tool", loader))
    loader.exec_module(module)
    return module


def tool(name, *args):
    return subprocess.run([sys.executable, os.path.join(TOP, "tools", name), *args],
                          capture_output=True, text=True, check=False)


class Release(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.tmp = tmp.name

    def write(self, name, *args, image=IMAGES[0]):
        out = os.path.join(self.tmp, name)
        done = tool("release", *(["--image", image] if image else []), "--version", "1.2", "--epoch", "3", *args, out)
        self.assertEqual(done.returncode, 0, done.stderr)
        with open(out + "/release.json", encoding="utf-8") as f:
            return out, json.load(f)

    def test_nothing_is_left_to_fill_in(self):
        for flags in ([], ["--vpn"], ["--wsl"], ["--wsl", "--vpn"]):
            out, release = self.write("r" + "".join(flags), *flags)
            self.assertEqual((release["version"], release["epoch"]), ("1.2", 3))
            self.assertEqual({c["image"] for c in release["components"]}, {IMAGES[0]})
            for name in os.listdir(out):
                with open(os.path.join(out, name), encoding="utf-8") as f:
                    text = f.read()
                self.assertNotRegex(text, r"@[A-Z]+@")
                self.assertLessEqual(set(re.findall(r"\{\{(\w+)\}\}", text)), set(release["variables"]), name)

    def test_what_each_component_may_do(self):
        for flags in ([], ["--vpn"]):
            parts = {c["name"]: c for c in self.write("p" + "".join(flags), *flags)[1]["components"]}
            self.assertEqual([n for n, c in parts.items() if c.get("docker_socket")], [])
            self.assertEqual([n for n, c in parts.items() if c.get("docker_jobs")], ["ep"])
            self.assertEqual([n for n, c in parts.items() if c.get("token_file")], ["ep"])
            self.assertEqual([n for n, c in parts.items() if c.get("host_pid")], ["watch"])
            self.assertEqual([n for n, c in parts.items() if "NET_ADMIN" in c.get("cap_add", [])],
                             ["guard", "vpn"] if flags else ["guard"])
            self.assertIn("guard", parts["ep"]["after"])
            self.assertEqual([n for n, c in parts.items() if c.get("report")], ["ep"])
            self.assertEqual(parts["ep"]["report"], ["/usr/local/lib/htc-ep/ep", "report"])

    def test_the_vpn_release_has_no_other_network_for_jobs(self):
        _, release = self.write("v", "--vpn")
        self.assertEqual(release["variables"]["HTC_EP_JOB_NETWORK"]["enum"], ["vpn", "none"])
        self.assertNotIn("default", release["variables"]["CCB_OUTBOUND_NEXT_HOP"])
        self.assertEqual([n["name"] for n in release["networks"]], ["htc-ep", "chtc-vpn"])
        jobs = next(c for c in release["components"] if c["name"] == "ep")["docker_jobs"]
        self.assertEqual((jobs["networks"], jobs["dns"]), (["none", "chtc-vpn"], ["10.77.0.1"]))

    def test_what_jobs_containers_may_have(self):
        """What the docker wrapper asks for, and no more."""
        with open(os.path.join(TOP, "files", "docker"), encoding="utf-8") as f:
            wrapper = f.read()
        with open(os.path.join(TOP, "files", "gpu-args"), encoding="utf-8") as f:
            gpu_args = f.read().split()
        for flags in ([], ["--vpn"], ["--wsl"], ["--wsl", "--vpn"]):
            out, release = self.write("j" + "".join(flags), *flags)
            ep = next(c for c in release["components"] if c["name"] == "ep")
            jobs = ep["docker_jobs"]
            self.assertIn(f'LABEL = "{ep["job_label"]}"', wrapper)
            self.assertIn(f"FIRST_UID = {jobs['min_uid']}", wrapper)
            self.assertEqual(jobs["images"], ["chtc-job/", "htcondor.org/"])
            self.assertIn(f'OURS = "{jobs["images"][0]}"', wrapper)
            self.assertIn(f'ANNOTATED = "{jobs["images"][1]}"', wrapper)
            sources = {m["source"]: m.get("read_only", False) for m in ep["mounts"] if m["type"] == "bind"}
            self.assertEqual({b["path"]: b.get("writable", False) for b in jobs["binds"]},
                             {"/var/lib/htc-ep/execute": True, "/run/htc-ep-cache": False})
            self.assertFalse(sources["/var/lib/htc-ep/execute"])
            self.assertIn("/run/htc-ep", sources)
            self.assertTrue(sources["/run/htc-ep-cache"])
            self.assertEqual(jobs["devices"], ["/dev/fuse"])
            self.assertTrue(jobs["apparmor"])
            self.assertEqual(jobs["seccomp"], "@seccomp.json")
            with open(os.path.join(out, "seccomp.json"), encoding="utf-8") as f, \
                    open(os.path.join(TOP, "files", "seccomp.json"), encoding="utf-8") as g:
                self.assertEqual(f.read(), g.read(), "the profile that the wrapper names")
            if "--wsl" in flags:
                self.assertNotIn("gpus", jobs)
                self.assertNotIn("env", jobs)
            else:
                self.assertTrue(jobs["gpus"] and ep["gpus"])
                self.assertEqual(jobs["env"], [gpu_args[gpu_args.index("--env") + 1]])

    def test_only_the_vpn_releases_guard_reaches_a_broker(self):
        for flags, template in (([], "@guard.network"), (["--vpn"], "@guard.vpn.network")):
            out, release = self.write("g" + "".join(flags), *flags)
            guard = next(c for c in release["components"] if c["name"] == "guard")
            self.assertEqual([f["template"] for f in guard["files"]], [template])
            with open(os.path.join(out, template[1:]), encoding="utf-8") as f:
                lines = f.read().splitlines()
            with open(os.path.join(TOP, "release", "guard.network"), encoding="utf-8") as f:
                self.assertLessEqual(set(f.read().splitlines()), set(lines), "the VPN's has what the other has")
            self.assertEqual("BROKER={{CCB_OUTBOUND_NEXT_HOP}}" in lines, bool(flags))

    def test_the_wsl_releases(self):
        for flags, name in ((["--wsl"], "chtc-wsl"), (["--wsl", "--vpn"], "chtc-wsl-vpn")):
            _, release = self.write("w" + "".join(flags), *flags)
            self.assertEqual(release["name"], name)
            parts = {c["name"]: c for c in release["components"]}
            self.assertEqual([n for n, c in parts.items() if c.get("gpus")], [])
            for part in ("guard", "watch"):
                windows = [m for m in parts[part]["mounts"] if m["source"] == "/run/htc-wsl"]
                self.assertEqual(windows, [{"type": "bind", "source": "/run/htc-wsl", "target": "/run/htc-wsl",
                                            "read_only": True}], part)
            network = next(f for f in parts["guard"]["files"] if f["path"] == "network")["template"]
            self.assertEqual(network, "@guard.vpn.network" if "--vpn" in flags else "@guard.network")
            self.assertEqual(release["host"], "wsl")
            paths = [f["path"] for f in parts["ep"]["files"]]
            last = ["condor.d/80-wsl.conf"] + (["condor.d/85-outbound.conf"] if "--vpn" in flags else []) + ["condor.d/90-release.conf"]
            self.assertEqual(paths[-len(last) - 1:], ["condor.d/51-machine.conf"] + last)
        self.assertNotIn("host", self.write("s")[1])

    def test_the_wsl_releases_memory(self):
        """The settings as HTCondor works them out, in machines of several sizes."""
        out, release = self.write("m", "--wsl")
        _, spark = self.write("n")
        names = ["RESERVED_MEMORY", "StartFreeMemory", "EvictFreeMemory", "HurryFreeMemory", "KillFreeMemory"]
        for name in names + ["RESERVED_DISK"]:
            ours, theirs = release["variables"][name], spark["variables"][name]
            self.assertLess(int(ours["default"]), int(theirs["default"]), name)
            self.assertGreaterEqual(int(ours["default"]), ours["min"], name)
        with open(os.path.join(out, "ep.wsl.conf"), encoding="utf-8") as f:
            lines = dict(line.rstrip("\n").split(" = ", 1) for line in f if line[0] != "#")
        self.assertEqual(sorted(lines), sorted(names))
        for memory, values, want in ((4096, {}, [1536, 1024, 256, 170, 128]), (8192, {}, [1536, 2048, 512, 341, 256]),
                                     (16384, {}, [2048, 4096, 1024, 682, 512]), (65536, {}, [4096, 8192, 1024, 768, 512]),
                                     (65536, {n: 10**6 for n in names}, [8192, 16384, 4096, 2730, 2048]),
                                     (8192, {"RESERVED_MEMORY": 1024, "EvictFreeMemory": 512}, [1024, 2048, 512, 341, 256])):
            got = []
            for name in names:
                value = values.get(name, release["variables"][name]["default"])
                text = lines[name].replace(f"$({name})", str(value)).replace("$(DETECTED_MEMORY)", str(memory))
                self.assertRegex(text, r"^[0-9a-z(){}, /]+$")
                text = text.replace("{", "[").replace("}", "]").replace("/", "//")
                got.append(eval(text, {"__builtins__": {}}, {"min": min, "max": max}))  # pylint: disable=eval-used
            self.assertEqual(got, want, memory)
            self.assertEqual(got[2:], sorted(got[2:], reverse=True))
            self.assertLess(got[2], got[0])

    def test_the_cache(self):
        for flags in ([], ["--vpn"], ["--wsl"], ["--wsl", "--vpn"]):
            out, release = self.write("k" + "".join(flags), *flags)
            parts = {c["name"]: c for c in release["components"]}
            cache = parts["cache"]
            if "--vpn" in flags:
                # Through the exit, as the jobs: the network that the vpn component drives,
                # whose gateway answers its names.
                vpn = next(n for n in release["networks"] if n["name"] == cache["network"])
                self.assertEqual((vpn["driver"], vpn["after"]), ("htc-ccb-vpn", "vpn"))
                self.assertEqual((cache["dns"], cache["after"]), ([vpn["gateway"]], ["guard", "vpn"]))
                self.assertEqual([c["name"] for c in release["components"]][-2:], ["ep", "cache"],
                                 "listed after ep, whose broker its network needs")
            else:
                self.assertEqual((cache["network"], cache["after"]), ("htc-ep", ["guard"]))
                self.assertNotIn("dns", cache)
            self.assertEqual([n for n, c in parts.items() if "dns" in c], ["cache"] if "--vpn" in flags else [])
            self.assertEqual(set(cache) & {"cap_add", "devices", "host_pid", "gpus", "docker_socket", "docker_jobs", "token_file"}, set())
            self.assertEqual([m["source"] for m in cache["mounts"] if m["type"] == "bind" and not m.get("read_only")], ["/run/htc-ep-cache"])
            self.assertEqual([m["source"] for m in cache["mounts"] if m.get("read_only")], ["/run/htc-ep/firewall"], "only the guard's report")
            for part in parts.values():
                targets = [m["target"] for m in part.get("mounts", [])]
                for m in part.get("mounts", []):
                    inside = [t for t in targets if m.get("read_only") and t.startswith(m["target"] + "/")]
                    self.assertEqual(inside, [], f"{part['name']}: Docker cannot make these in {m['target']}, which is read-only")
            self.assertFalse([n for n, c in parts.items() if "cache" in c.get("after", [])], "nothing waits for it")
            self.assertEqual([n for n, c in parts.items() if any(m["type"] == "volume" for m in c.get("mounts", []))], ["cache"])
            size = release["variables"]["HTC_EP_PELICAN_CACHE_SIZE"]
            self.assertEqual((size["type"], size["default"], size["min"]), ("int", "0", 0))
            with open(out + "/cache.conf", encoding="utf-8") as f:
                self.assertEqual(f.read(), "SIZE={{HTC_EP_PELICAN_CACHE_SIZE}}\nRESERVED_DISK={{RESERVED_DISK}}\n")

    def test_htcondors_connections_use_the_tunnel_only_when_told(self):
        self.assertNotIn("USE_OUTBOUND_CCB", self.write("o")[1]["variables"])
        out, release = self.write("ov", "--vpn")
        variable = release["variables"]["USE_OUTBOUND_CCB"]
        self.assertEqual((variable["type"], variable["default"], "reload" in variable), ("bool", "false", False))
        with open(os.path.join(out, "guard.vpn.network"), encoding="utf-8") as f:
            self.assertIn("OUTBOUND_CCB={{USE_OUTBOUND_CCB}}", f.read().splitlines())

    def test_a_drain_ends_before_the_ep_is_stopped(self):
        _, release = self.write("r")
        limit = next(c["drain_limit_seconds"] for c in release["components"] if c["name"] == "ep")
        retirement = release["variables"]["DrainRetirement"]
        self.assertEqual((retirement["default"], retirement["max"], retirement.get("reload")), (str(limit - 120), limit - 120, True))
        with open(os.path.join(TOP, "release", "ep.policy.conf"), encoding="utf-8") as f:
            policy = f.read()
        self.assertNotRegex(policy, r"(?m)^DrainRetirement\s*=")
        self.assertIn("$(DrainRetirement)", policy)

    def test_the_settings_are_htcondor_configuration(self):
        for flags in ([], ["--vpn"]):
            out, release = self.write("c" + "".join(flags), *flags)
            self.assertEqual(release["format"], 2)
            variables = release["variables"]
            self.assertEqual(variables["StartIdleTime"], {
                "type": "int", "description": "Time without the owner before a job may start",
                "min": 60, "max": 86400, "reload": True, "default": "900"})
            self.assertEqual(variables["START"]["type"], "expr")
            self.assertEqual(variables["HTC_EP_DEFAULT_IMAGE"]["default"], f"docker://{IMAGES[0]}")
            self.assertNotIn("DEFAULT_CONTAINER_IMAGE", variables)
            ep = next(c for c in release["components"] if c["name"] == "ep")
            paths = [f["path"] for f in ep["files"]]
            # Only the VPN's release has a file between the last layer and the release's own.
            self.assertEqual([p for p in paths if "outbound" in p], ["condor.d/85-outbound.conf"] if flags else [])
            files = [f for f in ep["files"] if "outbound" not in f["path"]]
            self.assertEqual(paths[-2:], ["condor.d/85-outbound.conf" if flags else "condor.d/51-machine.conf", "condor.d/90-release.conf"])
            paths = [f["path"] for f in files]
            self.assertEqual(paths[-6:], ["condor.d/30-defaults.conf", "condor.d/40-profile.conf", "condor.d/41-profile.conf",
                                          "condor.d/50-machine.conf", "condor.d/51-machine.conf", "condor.d/90-release.conf"])
            self.assertEqual([(f.get("layer"), f.get("reload", False)) for f in files[-6:]],
                             [("defaults", False), ("profile", False), ("profile", True), ("machine", False), ("machine", True),
                              (None, False)])
            # What reloaded in place before reloads still; the rest replaces the container.
            self.assertEqual(sorted(n for n, v in variables.items() if v.get("reload")),
                             ["DrainRetirement", "EvictFreeMemory", "HTC_EP_ALLOWED_NETWORKS", "HTC_EP_BLOCKED_NETWORKS", "HTC_EP_LENDING_HOURS",
                              "HurryFreeMemory", "KillFreeMemory", "START", "StartFreeMemory", "StartIdleTime"])
            # The lending hours reach owner-probe as one value, every hour by default.
            self.assertEqual((variables["HTC_EP_LENDING_HOURS"]["type"], variables["HTC_EP_LENDING_HOURS"]["default"]), ("string", ""))
            with open(os.path.join(out, "ep.machine.conf"), encoding="utf-8") as f:
                self.assertRegex(f.read(), r"(?m)^STARTD_CRON_OWNER_ENV = \".* LENDING_HOURS='\$\(HTC_EP_LENDING_HOURS\)'\"$")
            # Only the guard's and the cache's files, which are not HTCondor's, have values filled in.
            for name in os.listdir(out):
                with open(os.path.join(out, name), encoding="utf-8") as f:
                    if name not in ("guard.network", "guard.vpn.network", "cache.conf"):
                        self.assertNotIn("{{", f.read(), name)

    def test_the_mac_release(self):
        out, release = self.write("mac", "--mac", image=None)
        self.assertEqual((release["name"], release["platform"], release["format"]), ("chtc-mac", "darwin/arm64", 2))
        self.assertEqual((release["version"], release["epoch"]), ("1.2", 3))
        self.assertNotIn("networks", release)
        parts = {c["name"]: c for c in release["components"]}
        self.assertEqual(list(parts), ["guard", "condor"])
        self.assertEqual({c["kind"] for c in parts.values()}, {"process"})
        self.assertFalse([n for n, c in parts.items() if "image" in c])
        self.assertEqual(parts["condor"]["after"], ["guard"])
        self.assertEqual(parts["condor"]["token_file"], "/private/var/htc-mac/tokens.d/pool")
        self.assertEqual(sorted(release["variables"]), ["AllowedJobs", "CCB_OUTBOUND_NEXT_HOP", "CONDOR_HOST", "USE_OUTBOUND_CCB"])
        self.assertEqual(release["variables"]["AllowedJobs"]["type"], "expr")
        self.assertTrue(all(v["reload"] for v in release["variables"].values()))
        self.assertEqual((release["variables"]["USE_OUTBOUND_CCB"]["type"], release["variables"]["USE_OUTBOUND_CCB"]["default"]), ("bool", "false"))
        hop = release["variables"]["CCB_OUTBOUND_NEXT_HOP"]
        self.assertEqual((hop["type"], hop["default"]), ("string", ""))
        for value, ok in (("", True), ("wss://ccb.example.org/ccb/tunnel", True), ("ws://ccb.example.org/ccb/tunnel", False), ("wss://", False)):
            self.assertEqual(bool(re.fullmatch(hop["pattern"], value)), ok, value)
        self.assertEqual(sorted(os.listdir(out)), ["mac.pool.conf", "release.json"])
        with open(os.path.join(out, "mac.pool.conf"), encoding="utf-8") as f:
            self.assertEqual(f.read(), "COLLECTOR_HOST = {{CONDOR_HOST}}\nAllowedJobs = {{AllowedJobs}}\n"
                                       "USE_OUTBOUND_CCB = {{USE_OUTBOUND_CCB}}\nCCB_OUTBOUND_NEXT_HOP = {{CCB_OUTBOUND_NEXT_HOP}}\n")
        diff = tool("release-diff", "none", out)
        self.assertEqual(diff.returncode, 0, diff.stderr)
        self.assertIn("| Image | none | none |", diff.stdout)
        for flags in (["--image", IMAGES[0]], ["--vpn"], ["--wsl"]):
            self.assertNotEqual(tool("release", "--mac", *flags, "--version", "1", "--epoch", "1", out + "x").returncode, 0, flags)
            self.assertFalse(os.path.exists(out + "x"))

    def test_int_settings(self):
        integer = load_tool().integer
        for text, want in (("15", 15), ("15 * $(MINUTE)", 900), ("2 * $(hour) + 1", 7201), ("(1 + 2) * 3", 9), ("-4", -4)):
            self.assertEqual(integer(text), want, text)
        for text in ("1.5", "x", "2 ** 8", "1 / 2", "__import__('os')", ""):
            with self.assertRaises((ValueError, SyntaxError)):
                integer(text)

    def test_bad_arguments(self):
        out = os.path.join(self.tmp, "x")
        for image, version in (("ghcr.io/x/y:1", "1"), (IMAGES[0] + " ", "1"), (IMAGES[0], 'a"b')):
            self.assertNotEqual(tool("release", "--image", image, "--version", version, "--epoch", "1", out).returncode, 0)
            self.assertFalse(os.path.exists(out))
        self.assertNotEqual(tool("release", "--version", "1", "--epoch", "1", out).returncode, 0, "no image")
        self.assertFalse(os.path.exists(out))

    def test_the_difference(self):
        old, release = self.write("old")
        new, _ = self.write("new", image=IMAGES[1])
        with open(new + "/ep.policy.conf", "a", encoding="utf-8") as f:
            f.write("EXTRA = 1\n")
        for component in release["components"]:
            holders = [(component, "apparmor"), (component.get("docker_jobs", {}), "seccomp")]
            for holder, key in holders + [(f, "template") for f in component.get("files", [])]:
                if holder.get(key, "").startswith("@"):
                    with open(os.path.join(old, holder[key][1:]), encoding="utf-8") as f:
                        holder[key] = f.read()
        signed = os.path.join(self.tmp, "signed")
        with open(signed, "w", encoding="ascii") as f:
            json.dump({"key_id": "k", "payload": base64.b64encode(json.dumps(release).encode()).decode()}, f)
        for was in (old, signed):
            text = tool("release-diff", was, new).stdout
            self.assertIn(f"| Image | {IMAGES[0]} | {IMAGES[1]} |", text)
            self.assertIn("\n1 lines differ", text)
            self.assertIn("+components[ep].files[condor.d/20-policy.conf].template: EXTRA = 1\n", text)
        self.assertIn("| Image | none |", tool("release-diff", "none", new).stdout)


if __name__ == "__main__":
    unittest.main()
