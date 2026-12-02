#!/usr/bin/env python3
"""Run a command, timestamp bitbake's phase markers as they stream by.

knotty in non-tty mode prints "Initialising tasks..." then "done." on the same
line, so line timestamps would only show the end; read raw chunks instead and
note the moment each marker text first appears.

Usage: tsrun.py <cmd...>   (prints the command's output, then a timing table)
"""
import os
import subprocess
import sys
import time

MARKERS = [
    "Initialising tasks...",
    "Initialising tasks...done.",
    "Checking sstate mirror object availability...",
    "Checking sstate mirror object availability...done.",
    "Sstate summary:",
    "NOTE: Executing Tasks",
]

start = time.time()
proc = subprocess.Popen(sys.argv[1:], stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
buf = b""
seen = {}
while True:
    chunk = os.read(proc.stdout.fileno(), 65536)
    if not chunk:
        break
    now = time.time()
    sys.stdout.buffer.write(chunk)
    sys.stdout.flush()
    buf += chunk
    text = buf.decode(errors="replace")
    for m in MARKERS:
        if m not in seen and m in text:
            seen[m] = now
rc = proc.wait()
print("\n=== tsrun timings (s since start, unix ts) ===")
for m in MARKERS:
    if m in seen:
        print(f"{seen[m] - start:8.3f}  {seen[m]:.3f}  {m}")
a = seen.get("Checking sstate mirror object availability...")
b = seen.get("Checking sstate mirror object availability...done.")
if a and b:
    print(f"CHECK_PHASE_SECONDS {b - a:.3f}  START {a:.3f}  END {b:.3f}")
sys.exit(rc)
