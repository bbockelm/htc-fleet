"""The door in front of the Pelican cache, and its share of the disk. Run: python3 -m unittest discover tests"""
import contextlib
import http.server
import io
import json
import os
import re
import socket
import socketserver
import subprocess
import sys
import tempfile
import threading
import unittest
from unittest import mock

from loading import load

import htc_ep as cs

cache = load("cache")
MB = 2**20


class Pelican(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
    """Pelican's side of the socket: it has some objects and can download others."""
    daemon_threads = True

    def __init__(self, path):
        self.have, self.offered, self.seen = {"/public/here": 5}, {"/public/small": 5, "/public/large": 300 * MB}, []
        super().__init__(path, Answer)


class Answer(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *_):  # pylint: disable=arguments-differ
        pass

    def answer(self):
        pelican, path = self.server, self.path
        pelican.seen.append((self.command, path, {k: v for k, v in self.headers.items() if k not in ("Host", "Connection")}))
        size = pelican.have.get(path)
        if size is None and self.headers.get("Cache-Control") == "only-if-cached":
            return self.empty(504)
        if size is None:
            size = pelican.offered.get(path)
        if size is None:
            return self.empty(404)
        if self.command != "GET":
            return self.empty(200, size)
        self.send_response(200)
        self.send_header("Trailer", "X-Transfer-Status")
        self.send_header("Transfer-Encoding", "chunked")
        self.end_headers()
        self.wfile.write(b"5\r\nhello\r\n0\r\nX-Transfer-Status: 200: OK\r\n\r\n")
        return None

    def empty(self, status, size=0):
        self.send_response(status)
        self.send_header("Content-Length", str(size))
        self.end_headers()

    do_GET = do_HEAD = do_PROPFIND = answer


class Door(unittest.TestCase):
    def setUp(self):
        # Short, because a socket's path is at most some 100 characters long.
        tmp = tempfile.TemporaryDirectory(dir="/tmp")
        self.addCleanup(tmp.cleanup)
        self.path = tmp.name + "/door"
        patch = mock.patch.object(cache, "SOCKET", tmp.name + "/pelican")
        patch.start()
        self.addCleanup(patch.stop)
        self.pelican, self.door = Pelican(tmp.name + "/pelican"), cache.Doorway(self.path)
        self.door.room.size = 1000 * MB
        for server in (self.pelican, self.door):
            threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True).start()
            self.addCleanup(server.server_close)
            self.addCleanup(server.shutdown)

    def ask(self, method, target, *headers):
        """The whole answer to a request."""
        with socket.socket(socket.AF_UNIX) as s:
            s.settimeout(20)
            s.connect(self.path)
            s.sendall("\r\n".join([f"{method} {target} HTTP/1.1", "Host: x", *headers, "", ""]).encode("latin-1"))
            return b"".join(iter(lambda: s.recv(65536), b""))

    def status(self, *request):
        return int(self.ask(*request).split()[1])

    def test_the_answer_is_handed_on_with_its_trailer(self):
        for target in ("/public/here", "/public/small"):
            self.assertTrue(self.ask("GET", target).endswith(b"\r\n\r\n5\r\nhello\r\n0\r\nX-Transfer-Status: 200: OK\r\n\r\n"))

    def test_what_is_cached_is_not_looked_for_elsewhere(self):
        self.ask("GET", "/public/here", "Range: bytes=1-")
        self.assertEqual(self.pelican.seen, [("HEAD", "/public/here", {"Cache-Control": "only-if-cached"}),
                                             ("GET", "/public/here", {"Range": "bytes=1-"})])

    def test_pelican_gets_only_the_headers_that_are_known(self):
        self.ask("HEAD", "/public/here?x=y", "Cookie: a", "X-Forwarded-For: 1.2.3.4", "X-Pelican-JobId: x", "X-Pelican-Timeout: 9.5s",
                 "TE: trailers", "X-Transfer-Status: true", "Cache-Control: no-store", "Range: bytes=0-1,5-6")
        self.assertEqual(self.pelican.seen, [("HEAD", "/public/here", {"X-Pelican-Timeout": "9.5s", "TE": "trailers", "X-Transfer-Status": "true"})])

    def test_what_is_refused(self):
        for status, *request in (
                (403, "GET", "/public/here", "Authorization: Bearer x"), (403, "HEAD", "/public/here", "authorization: x"),
                (403, "GET", "/public/here?authz=x"), (403, "GET", "/public/here?a=b&authz="),
                (403, "GET", "/pelican/api/v1.0/evict?path=/public/here"), (403, "GET", "//pelican/./api/v1.0/prestage"),
                (403, "GET", "/a/..%2fpelican/%61pi/v1.0/prestage"), (403, "GET", "/api/v1.0/health"),
                (403, "PROPFIND", "/public", "Depth: 1"), (403, "PROPFIND", "/public"),
                (400, "GET", "/public/here", "Content-Length: 3"), (400, "GET", "/public/a%0d%0ab"), (400, "GET", "/public/%ff"), (400, "GET", "public"),
                (501, "PUT", "/public/here"), (501, "DELETE", "/public/here")):
            self.assertEqual(self.status(*request), status, request)
        self.assertEqual(self.pelican.seen, [])

    def test_what_is_not_worth_a_place_is_not_downloaded(self):
        self.assertEqual(self.status("GET", "/public/large"), 507)
        self.assertEqual(self.status("GET", "/public/small", "Range: bytes=1-"), 503)
        self.assertEqual(self.status("GET", "/public/none"), 404)
        self.assertNotIn("GET", [method for method, _, _ in self.pelican.seen])

    def test_room_for_what_is_on_its_way(self):
        room = cache.Room()
        room.size = 1000
        room.take(250)
        room.take(250)
        with self.assertRaises(cache.Refused) as why:
            room.take(1)
        self.assertEqual(why.exception.status, 503)
        room.give_back(250)
        room.take(1)
        self.assertEqual(self.status("GET", "/public/small"), 200)
        with self.door.room.lock:
            self.assertEqual(self.door.room.taken, 0)

    def test_a_download_whose_client_went_away_counts_until_it_is_cached(self):
        room = cache.Room()
        room.size, room.taken = 1000, 200
        answers = iter([(504, 0), (504, 0), (200, 5)])
        waited = []
        with mock.patch.object(cache, "ask", side_effect=lambda *_: next(answers)):
            room.give_back_once_cached("/public/x", 200, wait=waited.append)
        self.assertEqual((room.taken, len(waited)), (0, 3))
        room.taken = 200
        with mock.patch.object(cache, "ask", side_effect=OSError("gone")):
            room.give_back_once_cached("/public/x", 200, wait=waited.append)
        self.assertEqual(room.taken, 0)
        room.taken = 200
        with mock.patch.object(cache, "ask", return_value=(504, 0)), mock.patch.object(cache, "LINGER", 20):
            room.give_back_once_cached("/public/x", 200, wait=lambda _: None)
        self.assertEqual(room.taken, 0, "after LINGER")

    def test_without_pelican(self):
        self.pelican.shutdown()
        self.pelican.server_close()
        self.assertEqual(self.status("GET", "/public/here"), 503)


class Disk(unittest.TestCase):
    def test_the_room(self):
        for size, reserved, free, used, want in (
                (100, 1000, 5000, 0, 100),      # its size
                (100, 1000, 1100, 0, 50),       # half of what is free above what is reserved
                (100, 1000, 1010, 90, 90),      # what it has, it may keep
                (100, 1000, 500, 0, 0),
                (0, 1000, 5000, 0, 0)):
            self.assertEqual(cs.cache_room(size, reserved, free, used), want)

    def test_what_is_not_offered_to_jobs(self):
        with tempfile.TemporaryDirectory() as d, mock.patch.object(cs, "CACHE_SOCKET", d + "/pelican.sock"), \
                mock.patch.object(cs, "EXECUTE", d), mock.patch.object(cs, "uptime", return_value=100.0):
            here = os.stat(d).st_dev

            def unfilled(status):
                if status is not None:
                    with open(d + "/status", "w", encoding="utf-8") as f:
                        f.write(status)
                return cs.cache_unfilled()
            self.assertEqual(unfilled(None), 0, "no cache")
            self.assertEqual(unfilled(f"Time = 99\nSizeMb = 500\nUsedMb = 120\nReady = True\nDevice = {here}\n"), 380)
            self.assertEqual(unfilled(f"Time = 99\nSizeMb = 0\nUsedMb = 120\nReady = False\nDevice = {here}\n"), 0, "Pelican does not run")
            self.assertEqual(unfilled(f"Time = 20\nSizeMb = 500\nUsedMb = 120\nReady = True\nDevice = {here}\n"), 0, "the cache does not run")
            self.assertEqual(unfilled(f"Time = 99\nSizeMb = 500\nUsedMb = 120\nReady = True\nDevice = {here + 1}\n"), 0, "another disk")
            self.assertEqual(unfilled(f"Time = 99\nSizeMb = 500\nUsedMb = 120\nReady = True\n"), 0)

            # The startd offers what is free when it starts, less RESERVED_DISK and this:
            # the same whether the cache is empty, half full or full.
            free_empty, reserved = 300 * 1024, 100 * 1024
            for used in (0, 50 * 1024, 100 * 1024):
                status = f"Time = 99\nSizeMb = {100 * 1024}\nUsedMb = {used}\nReady = True\nDevice = {here}\n"
                self.assertEqual(free_empty - used - reserved - unfilled(status), 100 * 1024, used)

    def test_the_reservation_as_configuration(self):
        with mock.patch.object(cs, "CACHE_SOCKET", "/nonexistent/pelican.sock"):
            done = subprocess.run([sys.executable, "-I", os.path.join(os.path.dirname(cs.__file__), "cache-reserve")],
                                  capture_output=True, text=True, check=False)
        self.assertEqual((done.returncode, done.stdout), (0, "PelicanCacheUnfilled = 0\n"))

    def test_the_settings(self):
        self.assertEqual(cache.settings("SIZE=5\nRESERVED_DISK=7\n"), (5, 7))
        for text in (None, "", "SIZE=5\n", "SIZE=\nRESERVED_DISK=7\n"):
            self.assertIsNone(cache.settings(text))


# Writes what it was started with, and the size in its configuration, then does as it is told.
FAKE = """#!/bin/sh
echo started >> "$FAKE_STARTS"
echo 'a token: eyJabcdefghijklmnopqrstuvwxyz0123 for https://x.test/y?authz=z'
exec $FAKE_DOES
"""


class Supervisor(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory(dir="/tmp")
        self.addCleanup(tmp.cleanup)
        self.tmp = tmp.name
        self.data = self.tmp + "/data"
        os.mkdir(self.data)
        with open(self.tmp + "/pelican-server", "w", encoding="utf-8") as f:
            f.write(FAKE)
        os.chmod(self.tmp + "/pelican-server", 0o755)
        self.out = io.StringIO()
        for patch in (mock.patch.object(cache, "DATA", self.data), mock.patch.object(cache, "SOCKET", self.data + "/run/pelican.sock"),
                      mock.patch.object(cache, "STATUS", self.tmp + "/status"), mock.patch.object(cs, "CACHE_SOCKET", self.tmp + "/door"),
                      mock.patch.object(cache, "CHECK", 0.01), mock.patch.object(cache, "MEASURE", 0),
                      mock.patch.object(cs, "blocked_networks", return_value=[]),
                      mock.patch.object(cs, "uptime", return_value=1.0),
                      mock.patch.dict(os.environ, PATH=self.tmp + ":" + os.environ["PATH"], FAKE_STARTS=self.tmp + "/starts", FAKE_DOES="sleep 60"),
                      contextlib.redirect_stdout(self.out)):
            patch.__enter__()
            self.addCleanup(patch.__exit__, None, None, None)

    class Enough(Exception):
        """Ends a supervisor, which does not end itself."""

    def run_until(self, pauses, size=2048, free=50000):
        """Run the supervisor until it has paused so many times; how long each pause was to be."""
        seen = []

        def pause(seconds):
            seen.append(seconds)
            if len(seen) == pauses:
                raise self.Enough
        supervisor = cache.Cache(size, 1000)
        self.addCleanup(supervisor.stop)
        with mock.patch.object(cache.Cache, "sleep", staticmethod(pause)), mock.patch.object(cache, "free_mb", side_effect=lambda _: free), \
                self.assertRaises(self.Enough):
            supervisor.run()
        supervisor.door.shutdown()
        supervisor.door.server_close()
        return seen

    def starts(self):
        return len((cs.read(self.tmp + "/starts") or "").split())

    def test_pelican_is_started_again_each_time_it_ends(self):
        os.environ["FAKE_DOES"] = "false"
        self.assertEqual(self.run_until(7), [10, 20, 40, 80, 160, 300, 300])
        self.assertEqual(self.starts(), 7)
        self.assertIn("Pelican ended with code 1; starting again in 10 s", self.out.getvalue())

    def test_the_configuration(self):
        os.environ["FAKE_DOES"] = "false"
        self.run_until(1)
        with open(self.data + "/etc/pelican.yaml", encoding="utf-8") as f:
            found = json.load(f)
        self.assertEqual((found["LocalCache"]["Size"], found["Federation"]["DiscoveryUrl"], found["Server"]["WebHost"]),
                         ("2048MB", "https://osg-htc.org", "127.0.0.1"))

    def test_more_than_its_size_is_deleted(self):
        with mock.patch.object(cache, "used_mb", side_effect=[0, 0, 3000, 0, 0]):
            self.run_until(1)
        self.assertEqual(os.listdir(self.data), [])
        self.assertIn("more than its 2048 MB; deleting", self.out.getvalue())

    def test_it_gives_way_when_the_disk_fills_up(self):
        os.makedirs(self.data + "/objects")
        with open(self.data + "/objects/x", "w", encoding="utf-8") as f:
            f.write("x" * 2 * MB)
        self.run_until(3, free=2000)
        self.assertEqual(os.listdir(self.data), [])
        self.assertEqual(self.starts(), 0)
        self.assertEqual(len(re.findall("not started: there is room for", self.out.getvalue())), 1)

    def test_not_before_the_firewall(self):
        with mock.patch.object(cs, "blocked_networks", return_value=None):
            self.run_until(3)
        self.assertEqual(self.starts(), 0)

    def test_without_the_program(self):
        os.unlink(self.tmp + "/pelican-server")
        with mock.patch.dict(os.environ, PATH=self.tmp), self.assertRaises(OSError):   # main() goes on after this
            cache.Cache(2048, 1000).run()

    def test_pelicans_messages_are_cut(self):
        cache.forward(io.BytesIO(b"see https://x.test/y?authz=z and eyJabcdefghijklmnopqrstuvwxyz0123\n" + b"x\n" * 200))
        self.assertIn("pelican: see https://x.test/y?... and (token)\n", self.out.getvalue())
        self.assertLessEqual(self.out.getvalue().count("\n"), 2 * cache.PER_MINUTE)


if __name__ == "__main__":
    unittest.main()
