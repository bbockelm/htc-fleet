"""The release that tools/release writes, and tools/release-diff. Run: python3 -m unittest discover tests"""
import base64
import json
import os
import re
import subprocess
import sys
import tempfile
import unittest

TOP = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..")
IMAGES = ["ghcr.io/x/htc-ep@sha256:" + c * 64 for c in "ab"]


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
        done = tool("release", "--image", image, "--version", "1.2", "--epoch", "3", *args, out)
        self.assertEqual(done.returncode, 0, done.stderr)
        with open(out + "/release.json", encoding="utf-8") as f:
            return out, json.load(f)

    def test_nothing_is_left_to_fill_in(self):
        for flags in ([], ["--vpn"]):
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
            self.assertEqual([n for n, c in parts.items() if c.get("docker_socket")], ["ep"])
            self.assertEqual([n for n, c in parts.items() if c.get("token_file")], ["ep"])
            self.assertEqual([n for n, c in parts.items() if c.get("host_pid")], ["watch"])
            self.assertEqual([n for n, c in parts.items() if "NET_ADMIN" in c.get("cap_add", [])],
                             ["guard", "vpn"] if flags else ["guard"])
            self.assertIn("guard", parts["ep"]["after"])

    def test_the_vpn_release_has_no_other_network_for_jobs(self):
        _, release = self.write("v", "--vpn")
        self.assertEqual(release["variables"]["job_network"]["enum"], ["vpn", "none"])
        self.assertEqual([n["name"] for n in release["networks"]], ["htc-ep", "chtc-vpn"])

    def test_a_drain_ends_before_the_ep_is_stopped(self):
        _, release = self.write("r")
        limit = next(c["drain_limit_seconds"] for c in release["components"] if c["name"] == "ep")
        with open(os.path.join(TOP, "release", "ep.policy.conf"), encoding="utf-8") as f:
            retirement = int(re.search(r"^DrainRetirement = (\d+)$", f.read(), re.M).group(1))
        self.assertEqual(retirement, limit - 120)

    def test_bad_arguments(self):
        out = os.path.join(self.tmp, "x")
        for image, version in (("ghcr.io/x/y:1", "1"), (IMAGES[0] + " ", "1"), (IMAGES[0], 'a"b')):
            self.assertNotEqual(tool("release", "--image", image, "--version", version, "--epoch", "1", out).returncode, 0)
            self.assertFalse(os.path.exists(out))

    def test_the_difference(self):
        old, release = self.write("old")
        new, _ = self.write("new", image=IMAGES[1])
        with open(new + "/ep.policy.conf", "a", encoding="utf-8") as f:
            f.write("EXTRA = 1\n")
        for component in release["components"]:
            for holder, key in [(component, "apparmor")] + [(f, "template") for f in component.get("files", [])]:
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
