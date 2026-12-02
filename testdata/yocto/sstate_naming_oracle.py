#!/usr/bin/env python3
"""Does yocache.bbclass name sstate objects exactly as one OE-core release does?

Used by check-sstate-naming.sh, once per release. No bitbake, no build, no
server: plain Python on two source files.

  sstate_naming_oracle.py <oe-core sstate.bbclass> <yocache.bbclass>

The batched setscene check names sstate objects with _yocache_sstate_relpath,
a copy of path logic OE-core keeps nested inside sstate_checkhashes (and in
older releases inlines into its loop). The oracle is that release's own
sstate_checkhashes, run for real: our copy names a set of synthetic tasks,
empty files with those names go into a temporary SSTATE_DIR, and OE-core's
function (no mirrors configured, so only its local-file check runs) must find
every one of them. It finds a file only if it computes the same name itself,
so this holds however a release structures that code internally.

Exit status: 0 all names match, 1 some don't (listed), 2 can't run (e.g. a
function not found in a source file).
"""

import hashlib
import os
import re
import sys
import tempfile
import textwrap
import types


def extract_def(src, name, path):
    """Return the source of top-level `def name(...)` in a .bbclass."""
    m = re.search(r"^def %s\(.*?(?=^\S)" % re.escape(name), src + "\nEND\n", re.M | re.S)
    if not m:
        print("cannot find def %s in %s" % (name, path), file=sys.stderr)
        sys.exit(2)
    return m.group(0)


class Datastore:
    """Just enough of a bitbake datastore for the code under test."""

    def __init__(self, values):
        self.values = dict(values)

    def getVar(self, name, expand=True):
        v = self.values.get(name)
        return self.expand(v) if (v is not None and expand) else v

    def setVar(self, name, value):
        self.values[name] = value

    def delVar(self, name):
        self.values.pop(name, None)

    def expand(self, s):
        return re.sub(r"\$\{(\w+)\}", lambda m: self.values.get(m.group(1), m.group(0)), s)


def make_bb():
    """A stub `bb` package: logging no-ops, runqueue tid helpers, no siggen hooks."""
    bb = types.ModuleType("bb")
    for f in ("debug", "note", "plain", "warn", "error"):
        setattr(bb, f, lambda *a, **k: None)
    bb.fatal = lambda msg, *a: (_ for _ in ()).throw(RuntimeError(msg))
    rq = types.ModuleType("bb.runqueue")
    rq.taskname_from_tid = lambda tid: tid.rsplit(":", 1)[1]
    rq.fn_from_tid = lambda tid: tid.rsplit(":", 1)[0]
    bb.runqueue = rq
    bb.parse = types.SimpleNamespace(siggen=types.SimpleNamespace())  # no checkhashes
    bb.event = types.SimpleNamespace(fire=lambda *a, **k: None)
    return bb


def make_oe():
    oe = types.ModuleType("oe")
    oe.utils = types.SimpleNamespace(touch=lambda path: None)
    return oe


def vectors():
    """Synthetic setscene tasks covering every branch of the naming logic."""
    recipes = [
        # (recipe file, native?, PKGSPEC, SWSPEC)
        ("/l/meta/recipes-core/zlib/zlib_1.3.bb", False,
         "sstate:zlib:core2-64-poky-linux:1.3.1:r0:core2-64:12:",
         "sstate:zlib::1.3.1:r0::12:"),
        ("virtual:native:/l/meta/recipes-core/zlib/zlib_1.3.bb", True,
         "sstate:zlib-native:x86_64-linux:1.3.1:r0:x86_64:12:",
         "sstate:zlib-native::1.3.1:r0::12:"),
        # no SWSPEC (empty third field): arch-invariant tasks keep PKGSPEC
        ("/l/meta/recipes-x/noswspec/noswspec_1.0.bb", False,
         "sstate:noswspec:core2-64-poky-linux:1.0:r0:core2-64:12:", ""),
        # a long spec that generate_sstatefn has to shorten
        ("/l/meta/recipes-x/long/long_1.0.bb", False,
         "sstate:" + "l" * 60 + ":core2-64-poky-linux:" + "9" * 70 + ":r0:core2-64:12:",
         "sstate:" + "l" * 60 + "::" + "9" * 70 + ":r0::12:"),
    ]
    tasks = ["populate_sysroot", "package", "packagedata", "package_qa",
             "package_write_ipk", "package_write_rpm", "populate_lic",
             "deploy_source_date_epoch", "fetch", "unpack", "patch",
             "preconfigure", "create_spdx", "deploy", "image_complete"]
    sq = {"hash": {}, "hashfn": {}, "unihash": {}}
    n = 0
    for fn, native, pkgspec, swspec in recipes:
        for t in tasks:
            tid = "%s:do_%s" % (fn, t)
            n += 1
            # Real-looking hashes, so the hash-prefix subdirectories vary too.
            sq["hash"][tid] = hashlib.sha256(b"taskhash%d" % n).hexdigest()
            sq["unihash"][tid] = hashlib.sha256(b"unihash%d" % n).hexdigest()
            sq["hashfn"][tid] = "%s %s %s" % ("True" if native else "False", pkgspec, swspec)
    return sq


def main():
    oe_path, yc_path = sys.argv[1:3]
    oe_src = open(oe_path).read()
    yc_src = open(yc_path).read()
    code = "\n".join([
        extract_def(oe_src, "generate_sstatefn", oe_path),
        extract_def(oe_src, "sstate_checkhashes", oe_path),
        extract_def(yc_src, "_yocache_sstate_relpath", yc_path),
    ])
    bb, oe = make_bb(), make_oe()
    sys.modules.update({"bb": bb, "bb.runqueue": bb.runqueue, "oe": oe})
    failures = 0
    for siginfo in (False, True):
        with tempfile.TemporaryDirectory() as sstate_dir:
            d = Datastore({"SSTATE_DIR": sstate_dir, "NATIVELSBSTRING": "universal",
                           "SSTATE_MIRRORS": "", "INHERIT": "", "BB_NUMBER_THREADS": "4"})
            ns = {"bb": bb, "oe": oe, "os": os, "__name__": "oracle"}
            exec(textwrap.dedent(code), ns)
            sq = vectors()
            ours = {tid: ns["_yocache_sstate_relpath"](tid, sq, siginfo, d) for tid in sq["hash"]}
            for rel in ours.values():
                p = os.path.join(sstate_dir, rel)
                os.makedirs(os.path.dirname(p), exist_ok=True)
                open(p, "w").close()
            found = ns["sstate_checkhashes"](sq, d, siginfo=siginfo, currentcount=0, summary=False)
            missed = [tid for tid in sq["hash"] if tid not in found]
            for tid in missed[:10]:
                print("  MISMATCH siginfo=%s %s -> ours: %s" % (siginfo, tid, ours[tid]))
            failures += len(missed)
            print("  siginfo=%-5s %d/%d names match" % (siginfo, len(sq["hash"]) - len(missed), len(sq["hash"])))
    return 1 if failures else 0


if __name__ == "__main__":
    sys.exit(main())
