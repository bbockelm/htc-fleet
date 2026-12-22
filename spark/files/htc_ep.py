"""What the programs in the execution point's container share."""

import importlib.machinery
import importlib.util
import ipaddress
import os
import re
import subprocess
import time

LIB = os.path.dirname(os.path.abspath(__file__))
SHARED = "/run/htc-ep"        # written by guard and watch, read-only here
LOCAL = "/run/htc-ep-local"   # written when this container starts
EXECUTE = "/var/lib/htc-ep/execute"
LOGS = "/var/log/condor"
GUARD_REPORT = SHARED + "/guard"
# Where clients reach the Pelican cache, if there is one. No other component may change what
# is above it, as Docker mounts it in jobs' containers.
CACHE_SOCKET = "/run/htc-ep-cache/pelican.sock"
FEDERATION = os.environ.get("HTC_EP_FEDERATION", "osg-htc.org")   # whose objects it keeps

# The Docker network for each setting of HTC_EP_JOB_NETWORK: its name, its driver and its bridge
NETWORKS = {
    "none": ("none", "null", ""),
    "nat": ("chtc-jobs", "bridge", "chtc-jobs0"),
    "vpn": ("chtc-vpn", "htc-ccb-vpn", ""),
}

# How the categories of JobsBlockedBy rank when htc-zygote decides the
# machine's state: a problem first, then draining, then the lending hours, then
# the owner (owner, memory, disk and load).
BLOCKED_RANK = {"fault": 0, "unseen": 0, "vpn": 0, "selftest": 0, "starting": 1, "draining": 1, "schedule": 2}


def first_blocked(reasons):
    """Of (category, text) pairs, those of the rank that decides the machine's state."""
    top = min((BLOCKED_RANK.get(c, 3) for c, _ in reasons), default=None)
    return [(c, t) for c, t in reasons if BLOCKED_RANK.get(c, 3) == top]


# The hours of the week when the machine is lent, HTC_EP_LENDING_HOURS, as htc-fleetd's
# internal/lending and its web interface read them.
DAY = 24 * 60
WEEK = 7 * DAY
DAYS = ("Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun")
_ENTRY = re.compile(r"([A-Za-z]+)(?: *- *([A-Za-z]+))?(?: +([0-9]{1,2}:[0-9]{2}) *- *([0-9]{1,2}:[0-9]{2}))?")


def lending_hours(text):
    """The minutes of the week, from Monday 00:00, when the machine is lent: a bytearray
    with 1 for each. Days and maybe a time range, separated by commas, as
    Mon-Fri 18:00-08:00, Sat-Sun; a range that ends at or before it starts runs into
    the next day. Empty is every minute, never none. ValueError says what is wrong."""

    def day(word):
        for i, name in enumerate(DAYS):
            if word.lower() == name.lower():
                return i
        raise ValueError(f'"{word}" is not a day; write Mon, Tue, Wed, Thu, Fri, Sat or Sun')

    def minute(t):
        hours, minutes = (int(n) for n in t.split(":"))
        if hours > 23 or minutes > 59:
            raise ValueError(f'"{t}" is not a time of day; write 00:00 to 23:59')
        return hours * 60 + minutes

    text = text.strip(" ")
    if text == "":
        return bytearray(b"\x01" * WEEK)
    week = bytearray(WEEK)
    if text.lower() == "never":
        return week
    for raw in text.split(","):
        entry = raw.strip(" ")
        if entry == "":
            raise ValueError("an entry is empty; remove the extra comma")
        if entry.lower() == "never":
            raise ValueError("never stands alone")
        found = _ENTRY.fullmatch(entry)
        if not found:
            raise ValueError(f'cannot read "{entry}"; write days, as Mon-Fri, and hours unless all day, as Mon-Fri 18:00-08:00')
        first = day(found.group(1))
        last = day(found.group(2)) if found.group(2) else first
        start, end = 0, DAY
        if found.group(3):
            start, end = minute(found.group(3)), minute(found.group(4))
            if end <= start:
                end += DAY
        d = first
        while True:
            for i in range(d * DAY + start, d * DAY + end):
                week[i % WEEK] = 1
            if d == last:
                break
            d = (d + 1) % 7
    return week


def minute_of_week(local):
    """The minute of the week, from Monday 00:00, of a local time in seconds since 1970."""
    local = int(local // 60)
    return ((local // DAY + 3) % 7) * DAY + local % DAY   # 1 January 1970 was a Thursday


# An image reference as Docker defines it, with no room for options or quoting
_PART = r"[a-z0-9]+(?:(?:\.|__?|-+)[a-z0-9]+)*"
_HOST = r"[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?)*"
IMAGE = re.compile(
    rf"(?:(?P<host>{_HOST}(?::[0-9]{{1,5}})?)/)?(?P<path>{_PART}(?:/{_PART})*)"
    r"(?::(?P<tag>[A-Za-z0-9_][A-Za-z0-9._-]{0,127}))?(?:@sha256:(?P<digest>[0-9a-f]{64}))?")


def read(path):
    try:
        with open(path) as f:
            return f.read()
    except (OSError, UnicodeDecodeError):
        return None


def gpu_args():
    """The options that give a job's container the GPU, if this container has one."""
    if not os.path.exists("/dev/nvidiactl"):
        return []
    return (read(LIB + "/gpu-args") or "").split()


def log(name, text):
    """Add a line to one of the logs that "logs" forwards. What cannot be written is dropped."""
    try:
        with open(os.path.join(LOGS, name), "a") as f:
            f.write(time.strftime("%m/%d/%y %H:%M:%S ") + " ".join(text.split()) + "\n")
    except OSError:
        pass


def program(name):
    """Another of the programs here, as a module."""
    loader = importlib.machinery.SourceFileLoader(name, os.path.join(LIB, name))
    module = importlib.util.module_from_spec(importlib.util.spec_from_loader(name, loader))
    loader.exec_module(module)
    return module


def config():
    """HTCondor's configuration here, with names in upper case, or {} if it cannot be read."""
    try:
        done = subprocess.run(["condor_config_val", "-dump", "-expanded"], capture_output=True, text=True,
                              timeout=60, check=True)
    except (OSError, subprocess.SubprocessError):
        return {}
    return {name.upper(): value.strip() for name, value in re.findall(r"^([A-Za-z_][A-Za-z0-9_.]*) = (.*)$", done.stdout, re.M)}


def settings():
    """What the programs here take from the release's settings, by the names they use. What is
    not set is missing."""
    found = config()
    out = {}
    for name, knob in (("JOB_NETWORK", "HTC_EP_JOB_NETWORK"), ("IMAGE", "HTC_EP_IMAGE"),
                       ("DEFAULT_IMAGE", "DEFAULT_CONTAINER_IMAGE"), ("ALLOW_NETS", "HTC_EP_ALLOWED_NETWORKS"),
                       ("OUTBOUND_CCB", "USE_OUTBOUND_CCB"), ("KILL_FREE_MB", "HTC_EP_KILL_FREE_MEMORY")):
        if knob in found:
            out[name] = found[knob]
    if "DEFAULT_IMAGE" in out:
        out["DEFAULT_IMAGE"] = out["DEFAULT_IMAGE"].strip('"').removeprefix("docker://")
    return out


LIMITS = os.path.join(LOCAL, "limits")


def save_limits():
    """Keep in LIMITS what evict, which looks every second, takes from the settings."""
    found = settings()
    try:
        with open(LIMITS + ".new", "w") as f:
            f.writelines(f"{name} = {found[name]}\n" for name in ("KILL_FREE_MB",) if name in found)
        os.replace(LIMITS + ".new", LIMITS)
    except OSError:
        pass


def limits():
    """What save_limits kept, by name; {} if nothing was kept."""
    return dict(re.findall(r"^([A-Z_]+) = (.*)$", read(LIMITS) or "", re.M))


def uptime():
    return float((read("/proc/uptime") or "0").split()[0])


def fresh(text, limit=30):
    """Whether a report with a Time line is recent. The clock is the uptime, the same in every container."""
    found = re.search(r"^Time = ([0-9.]+)$", text or "", re.M)
    return bool(found) and 0 <= uptime() - float(found.group(1)) < limit


def blocked_networks():
    """The networks the guard keeps jobs out of, or None if the guard is not at work.

    The guard checks its rules every 5 seconds, and at once when they or the routes change.
    """
    report = read(GUARD_REPORT)
    if not fresh(report, 15):
        return None
    found = re.search(r'^BlockedNets = "([0-9./,]+)"$', report, re.M)
    return nets(found.group(1)) if found else None


def cache_room(size, reserved, free, used):
    """The MB that the Pelican cache may use: its size, or half of what is free above what
    is reserved if that is less. What it has already counts as free, and it may keep it."""
    return max(0, min(size, max(used, (free + used - reserved) // 2)))


def cache_unfilled():
    """The MB that the Pelican cache may still take from the disk where jobs' sandboxes are:
    what the startd keeps for it, as well as RESERVED_DISK. As the cache fills, free space
    falls by as much as this does, so what the startd offers stays the same. Nothing while
    the cache is not running, and nothing if it keeps its objects on another file system."""
    status = read(os.path.dirname(CACHE_SOCKET) + "/status")
    if not fresh(status):
        return 0
    found = dict(re.findall(r"^(SizeMb|UsedMb|Device) = (\d+)$", status, re.M))
    try:
        if int(found["Device"]) != os.stat(EXECUTE).st_dev:
            return 0
        return max(0, int(found["SizeMb"]) - int(found["UsedMb"]))
    except (KeyError, ValueError, OSError):
        return 0


def vpn_waiting():
    """What the VPN still waits for, or "" if it is ready or nothing here uses it."""
    setting = settings()
    outbound = setting.get("OUTBOUND_CCB", "").lower() == "true"
    if setting.get("JOB_NETWORK") != "vpn" and not outbound:
        return ""
    report = read(os.path.join(LOCAL, "vpn"))
    if not fresh(report, 15):
        return "the VPN's broker or its Docker driver is not running"
    if not re.search(r"^Connected = True$", report, re.M):
        return "the VPN's broker is not registered with the one at the other end"
    # A daemon that started sooner would give an address at which nobody reaches it.
    if outbound and not re.search(r"^Reachable = True$", report, re.M):
        return "this machine is not registered with the pool's CCB"
    return ""


def nets(text):
    return [ipaddress.ip_network(n, strict=False) for n in text.split(",") if n]


def registry(image):
    """The host and port that an image comes from."""
    found = IMAGE.fullmatch(image)
    host = found.group("host") or ""
    if "." in host or ":" in host or host == "localhost" or host != host.lower():
        name, _, port = host.partition(":")
        return name, int(port or 443)
    return "registry-1.docker.io", 443


def local_name(image):
    """The tag that a job's image has on this machine.

    Jobs' images are kept apart from the owner's, so that a job's "ubuntu:24.04"
    neither replaces nor removes the one the owner has.
    """
    found = IMAGE.fullmatch(image)
    if not found:
        raise ValueError(f"{image[:200]!r} is not the name of an image")
    path = "/".join(p for p in (found.group("host"), found.group("path")) if p)
    tag = "sha256-" + found.group("digest") if found.group("digest") else found.group("tag") or "latest"
    return f"{path.replace(':', '_').lower()}:{tag}"
