"""HTCondor's Pelican plugin with the cache in front. Run: python3 -m unittest discover tests"""
import json
import os
import socket
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

from loading import load

plugin = load("pelican_plugin")

# Fails for the URLs in FAIL_WITH_CACHE if it was told of the cache, and for those in FAIL always.
FAKE = f"""#!{sys.executable}
import json, os, re, sys
cached = os.environ.get("PELICAN_CLIENT_PREFERREDCACHES")
with open(os.environ["CALLS"], "a") as f:
    f.write(json.dumps([sys.argv[1:], cached]) + "\\n")
if "-infile" not in sys.argv:
    sys.exit(0)
fail = os.environ.get("FAIL", "").split() + (os.environ.get("FAIL_WITH_CACHE", "").split() if cached else [])
out, code = "", 0
for url in re.findall(r'Url = "([^"]*)"', open(sys.argv[2]).read()):
    bad = url in fail
    code |= bad
    out += f'[ TransferUrl = "{{url}}"; TransferSuccess = {{str(not bad).lower()}}; Cached = {{str(bool(cached)).lower()}} ]\\n'
open(sys.argv[4], "w").write(out)
sys.exit(code)
"""


class Plugin(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory(dir="/tmp")
        self.addCleanup(tmp.cleanup)
        self.tmp = tmp.name
        with open(self.tmp + "/plugin", "w", encoding="utf-8") as f:
            f.write(FAKE)
        os.chmod(self.tmp + "/plugin", 0o755)
        self.listener = socket.socket(socket.AF_UNIX)
        self.addCleanup(self.listener.close)
        self.listener.bind(self.tmp + "/door")
        self.listener.listen()

    def run_plugin(self, urls, *more, **environ):
        """Run the wrapper in a process of its own: its exit code, the results, and each call of the plugin."""
        with open(self.tmp + "/in", "w", encoding="utf-8") as f:
            f.write("".join(f'[ LocalFileName = "/x/[{n}"; Url = "{url}" ]' for n, url in enumerate(urls)))
        for name in ("out", "calls"):
            if os.path.exists(f"{self.tmp}/{name}"):
                os.unlink(f"{self.tmp}/{name}")
        args = ["-infile", self.tmp + "/in", "-outfile", self.tmp + "/out", *more] if urls else list(more)
        script = ("import sys; sys.path.insert(0, sys.argv[1]); from loading import load; p = load('pelican_plugin')\n"
                  "p.PLUGIN, p.cs.CACHE_SOCKET = sys.argv[2:4]; p.ctypes = __import__('unittest.mock').mock.Mock(); p.main(sys.argv[4:])")
        done = subprocess.run([sys.executable, "-c", script, os.path.dirname(os.path.abspath(__file__)), self.tmp + "/plugin", self.tmp + "/door", *args],
                              env=dict(os.environ, CALLS=self.tmp + "/calls", **environ), check=False)
        with open(self.tmp + "/calls", encoding="utf-8") as f:
            calls = [json.loads(line) for line in f]
        self.assertLessEqual(set(os.listdir(self.tmp)), {"plugin", "door", "in", "out", "calls"})
        return done.returncode, plugin.cs.read(self.tmp + "/out"), calls

    def test_the_cache_comes_before_the_federations(self):
        for url in ("osdf:///a/b", "OSDF://a/b", "stash:///a", "pelican://osg-htc.org/a/b", "osdf:///a/model?recursive"):
            code, _, calls = self.run_plugin([url])
            self.assertEqual((code, [cached for _, cached in calls]), (0, [f"unix://{self.tmp}/door,+"]), url)

    def test_when_the_plugin_runs_as_it_would(self):
        for urls, more, environ in (
                (["pelican://itb.osg-htc.org/a"], (), {}), (["osdf:///a", "pelican://x.org/a"], (), {}),
                (["pelican://osg-htc.org.x.org/a"], (), {}), (["pelican://osg-htc.org@x.org/a"], (), {}),
                (["osdf:///a"], ("-upload",), {}), ([], ("-classad",), {}),
                (["osdf:///a"], (), {"PELICAN_NEAREST_CACHE": "https://x"}), (["osdf:///a"], (), {"PELICAN_FEDERATION_DISCOVERYURL": "x"})):
            code, _, calls = self.run_plugin(urls, *more, **environ)
            self.assertEqual((code, len(calls), calls[0][1]), (0, 1, None), (urls, more, environ))
        _, _, calls = self.run_plugin(["osdf:///a"], PELICAN_CLIENT_PREFERREDCACHES="https://mine")
        self.assertEqual(calls[0][1], "https://mine")
        self.listener.close()
        _, _, calls = self.run_plugin(["osdf:///a"])
        self.assertEqual((len(calls), calls[0][1]), (1, None))

    def test_what_fails_is_downloaded_again_without_the_cache(self):
        code, out, calls = self.run_plugin(["osdf:///a", "osdf:///b"], FAIL_WITH_CACHE="osdf:///b")
        self.assertEqual((code, len(calls), calls[1][1]), (0, 2, None))
        self.assertEqual([line.split("; ", 1)[0] + " " + line.rsplit("; ", 1)[1] for line in out.splitlines()],
                         ['[ TransferUrl = "osdf:///a" Cached = true ]', '[ TransferUrl = "osdf:///b" Cached = false ]'])

    def test_what_fails_in_any_case_is_reported(self):
        code, out, calls = self.run_plugin(["osdf:///a", "osdf:///b"], FAIL="osdf:///b")
        self.assertEqual((code, len(calls)), (1, 2))
        self.assertIn('[ TransferUrl = "osdf:///a"; TransferSuccess = true', out)
        self.assertIn('[ TransferUrl = "osdf:///b"; TransferSuccess = false; Cached = false ]', out)

    def test_the_same_url_twice(self):
        code, out, calls = self.run_plugin(["osdf:///a", "osdf:///a"], FAIL_WITH_CACHE="osdf:///a")
        self.assertEqual((code, len(calls), out.count("Cached = false")), (0, 2, 2))

    def test_the_ads_in_a_text(self):
        self.assertEqual(plugin.ads('[a = "]["; b = [c = 1]][d = "\\"]"]\n [ ]'), ['[a = "]["; b = [c = 1]]', '[d = "\\"]"]', "[ ]"])
        self.assertEqual(plugin.ads("] [a = 1]"), [])
        self.assertEqual(plugin.ads(""), [])

    def test_a_url_that_is_not_the_files(self):
        for ad in ('[ Url = "osdf:///a"; PluginData = [ Url = "x" ] ]', "[ LocalFileName = \"x\" ]", '[ Url = "osdf:///a\\"b" ]'):
            with open(self.tmp + "/in", "w", encoding="utf-8") as f:
                f.write(ad)
            with mock.patch.object(plugin, "answers", return_value=True):
                self.assertFalse(plugin.wanted(["-infile", self.tmp + "/in", "-outfile", "x"], {}), ad)


if __name__ == "__main__":
    unittest.main()
