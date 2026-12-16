#!/usr/bin/env python3
"""Docker's default seccomp profile, plus the calls Apptainer makes to set up a job unprivileged."""
import json
import sys

profile = json.load(open(sys.argv[1]))
extra = ["clone", "clone3", "mount", "pivot_root", "setns", "umount2", "unshare"]
profile["syscalls"] = [s for s in profile["syscalls"]
                       if not (s["names"] == ["clone3"] and s["action"] == "SCMP_ACT_ERRNO")]
profile["syscalls"].append({"names": extra, "action": "SCMP_ACT_ALLOW"})
json.dump(profile, sys.stdout, separators=(",", ":"))
print()
