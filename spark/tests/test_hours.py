"""The hours when the machine is lent, HTC_EP_LENDING_HOURS. Run: python3 -m unittest discover tests"""
import datetime
import json
import os
import tempfile
import unittest
import zoneinfo
from unittest import mock

from loading import load

import htc_ep as cs

probe = load("owner-probe")
watch = load("watch")

VECTORS = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "internal", "lending", "testdata", "vectors.json")
LIMITS = {"IDLE_SECONDS": "900", "OWNER_DISK_MB": "1000", "START_FREE_MB": "300", "EVICT_FREE_MB": "200", "HURRY_FREE_MB": "100"}
AWAY = {"OwnerPaused": False, "OwnerIdleSeconds": 1000, "OwnerGpuProcs": 0, "OwnerLoad": 0.5, "HostMemAvailableMb": 5000}
CST, CDT = -6 * 3600, -5 * 3600
NIGHTS = "Mon-Fri 18:00-08:00, Sat-Sun"


def spans(week):
    out, i = [], 0
    while i < len(week):
        if week[i]:
            j = i
            while j < len(week) and week[j]:
                j += 1
            out.append([i, j])
            i = j
        i += 1
    return out


def at(day, hour, minute=0, offset=CST):
    """Seconds since 1970 at a local time in the week of Monday 21 December 2026."""
    zone = datetime.timezone(datetime.timedelta(seconds=offset))
    return datetime.datetime(2026, 12, 21 + day, hour, minute, tzinfo=zone).timestamp()


def chicago():
    for root in zoneinfo.TZPATH:
        path = os.path.join(root, "America", "Chicago")
        if os.path.exists(path):
            return path
    raise AssertionError("no America/Chicago in " + ", ".join(zoneinfo.TZPATH))


class Syntax(unittest.TestCase):
    def test_vectors(self):
        with open(VECTORS, encoding="utf-8") as f:
            cases = json.load(f)["cases"]
        self.assertGreater(len(cases), 20)
        for case in cases:
            if "error" in case:
                with self.assertRaises(ValueError, msg=case["text"]) as caught:
                    cs.lending_hours(case["text"])
                self.assertEqual(str(caught.exception), case["error"])
            else:
                self.assertEqual(spans(cs.lending_hours(case["text"])), case["spans"], case["text"])

    def test_minute_of_week(self):
        self.assertEqual(cs.minute_of_week(0), 3 * cs.DAY)   # Thursday 1 January 1970, 00:00
        self.assertEqual(cs.minute_of_week(at(0, 0, offset=0)), 0)
        self.assertEqual(cs.minute_of_week(at(6, 23, 59, offset=0)), cs.WEEK - 1)
        self.assertEqual(cs.minute_of_week(at(0, 18, 30, offset=0) + 59), 18 * 60 + 30)


class Probe(unittest.TestCase):
    def reasons(self, now, hours=NIGHTS, offset=CST, **seen):
        limits = dict(LIMITS, LENDING_HOURS=hours) if hours is not None else LIMITS
        return probe.reasons({**AWAY, "HostUtcOffset": offset, **seen}, 5000, None, False, limits, True, now)

    def test_at_the_edges(self):
        outside = ("schedule", "outside the hours this machine is lent, until Mon 18:00")
        for now, leave in ((at(0, 17, 59), [outside]), (at(0, 18, 0), []), (at(1, 7, 59), []),
                           (at(1, 8, 0), [("schedule", "outside the hours this machine is lent, until Tue 18:00")]),
                           (at(4, 18, 0), []), (at(6, 23, 59), []), (at(7, 0, 0), [outside])):
            self.assertEqual(self.reasons(now), (leave, []), datetime.datetime.fromtimestamp(now, datetime.timezone.utc))

    def test_past_midnight_into_monday(self):
        for now, inside in ((at(6, 21, 59), False), (at(6, 22, 0), True), (at(7, 5, 59), True), (at(7, 6, 0), False)):
            leave, _ = self.reasons(now, "Sun 22:00-06:00")
            self.assertEqual(leave == [], inside, now)
        self.assertEqual(self.reasons(at(7, 6, 0), "Sun 22:00-06:00")[0][0][1], "outside the hours this machine is lent, until Sun 22:00")

    def test_in_the_machines_time_zone(self):
        # 17:30 in Chicago is 23:30 in UTC, which is outside.
        self.assertEqual(self.reasons(at(0, 23, 30, offset=0), offset=CST)[0][0][0], "schedule")
        self.assertEqual(self.reasons(at(0, 23, 30, offset=0), offset=0)[0], [])

    def test_when_the_clocks_change(self):
        zone = chicago()
        # The clocks go forward on Sunday 8 March 2026 at 2:00 and back on Sunday 1 November at 2:00.
        for utc, offset in (("2026-03-08T07:59", CST), ("2026-03-08T08:00", CDT), ("2026-11-01T06:59", CDT),
                            ("2026-11-01T07:00", CST)):
            now = datetime.datetime.fromisoformat(utc + "+00:00").timestamp()
            self.assertEqual(watch.utc_offset(now, zone), offset, utc)
        # 14:30 UTC is 8:30 in winter and 9:30 in summer.
        for utc, inside in (("2026-03-07T14:30", False), ("2026-03-09T14:30", True), ("2026-10-31T14:30", True),
                            ("2026-11-02T14:30", False)):
            now = datetime.datetime.fromisoformat(utc + "+00:00").timestamp()
            leave, _ = self.reasons(now, "Mon-Sun 09:00-17:00", watch.utc_offset(now, zone))
            self.assertEqual(leave == [], inside, utc)

    def test_no_hours_is_every_hour(self):
        for hours in (None, "", "  "):
            self.assertEqual(self.reasons(at(0, 12), hours, offset=None), ([], []), hours)

    def test_never(self):
        self.assertEqual(self.reasons(at(0, 12), "never")[0], [("schedule", "this machine is never lent")])

    def test_fails_safe(self):
        self.assertEqual(self.reasons(at(0, 20), "Mon-Fry")[0],
                         [("fault", 'HTC_EP_LENDING_HOURS cannot be read: "Fry" is not a day; write Mon, Tue, Wed, Thu, Fri, Sat or Sun')])
        self.assertEqual(self.reasons(at(0, 20), offset=None)[0], [("unseen", "the machine's local time cannot be seen")])

    def test_decided(self):
        limits = dict(LIMITS, LENDING_HOURS=NIGHTS)
        self.assertEqual(probe.decide({**AWAY, "HostUtcOffset": CST}, 5000, None, False, limits, True, at(2, 12)),
                         (False, True, False, "outside the hours this machine is lent, until Wed 18:00"))
        self.assertTrue(probe.decide({**AWAY, "HostUtcOffset": CST}, 5000, None, False, limits, True, at(2, 20))[0])

    def test_what_decides_the_state(self):
        leave, wait = self.reasons(at(0, 12), OwnerIdleSeconds=120)
        self.assertEqual(probe.blocked_by(leave, wait), ["schedule", "owner"])
        self.assertEqual(cs.first_blocked(leave + wait), [("schedule", "outside the hours this machine is lent, until Mon 18:00")])
        leave, wait = self.reasons(at(0, 12), OwnerLoad=None)
        self.assertEqual(cs.first_blocked(leave + wait), [("unseen", "the owner's load is unknown")])

    def test_the_offset_from_the_watch(self):
        text = "OwnerPaused = False\nOwnerIdleSeconds = 70\nOwnerGpuProcs = 0\nOwnerLoad = 0.1\nHostUtcOffset = -21600\nTime = 100\n"
        with mock.patch.object(cs, "read", return_value=text), mock.patch.object(cs, "uptime", return_value=110):
            self.assertEqual(probe.seen_by_watch()["HostUtcOffset"], -21600)


class Watch(unittest.TestCase):
    def test_the_offset(self):
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "localtime")
            self.assertIsNone(watch.utc_offset(0, path))   # htc-zygote has not written it
            with open(path, "wb"):
                pass
            self.assertEqual(watch.utc_offset(0, path), 0)   # the machine has no time zone: UTC
            with open(path, "wb") as f:
                f.write(b"not a time zone")
            self.assertIsNone(watch.utc_offset(0, path))
            with open(chicago(), "rb") as src, open(path, "wb") as f:
                f.write(src.read())
            self.assertEqual(watch.utc_offset(at(0, 12), path), CST)


if __name__ == "__main__":
    unittest.main()
