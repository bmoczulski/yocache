"""Unit tests for meta-yocache/lib/yocache/rebuild_cost.py. From the repo root:
    python3 -m unittest discover -s meta-yocache/tests
A fake datastore stands in for bitbake's: the [deps], [noexec] flags,
__BBTASKS and SSTATETASKS are all rebuild_cost reads.
"""

import os
import sys
import tempfile
import unittest

# The layer's Python lives in ../lib, which bitbake (not this test) puts on
# the path; tests sit outside lib/ so they never ship as layer code.
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), os.pardir, "lib"))

from yocache import rebuild_cost  # noqa: E402

SSTATE = "do_populate_lic do_populate_sysroot do_package do_packagedata do_package_write_rpm"


class FakeData:
    def __init__(self, tdir, deps, noexec=(), sstate=SSTATE, extra_vars=None):
        self.vars = {"T": tdir, "SSTATETASKS": sstate, "__BBTASKS": list(deps)}
        self.vars.update(extra_vars or {})
        self.flags = {t: {"deps": list(v)} for t, v in deps.items()}
        for t in noexec:
            self.flags[t]["noexec"] = "1"

    def getVar(self, name, expand=True):
        return self.vars.get(name)

    def getVarFlag(self, var, flag, expand=True):
        return self.flags.get(var, {}).get(flag)

    def expand(self, s):
        for k, v in self.vars.items():
            if isinstance(v, str):
                s = s.replace("${%s}" % k, v)
        return s


# A plain recipe, trimmed: the shape base.bbclass and friends give one.
RECIPE = {
    "do_fetch": [],
    "do_unpack": ["do_fetch"],
    "do_patch": ["do_unpack"],
    "do_populate_lic": ["do_patch"],
    "do_prepare_recipe_sysroot": [],
    "do_configure": ["do_patch", "do_prepare_recipe_sysroot"],
    "do_compile": ["do_configure", "do_prepare_recipe_sysroot"],
    "do_install": ["do_compile"],
    "do_populate_sysroot": ["do_install"],
    "do_package": ["do_install"],
    "do_packagedata": ["do_package"],
    "do_package_write_rpm": ["do_packagedata", "do_package"],
}
OWN = {"do_fetch": 5, "do_unpack": 7, "do_patch": 11, "do_populate_lic": 1,
       "do_prepare_recipe_sysroot": 13, "do_configure": 100, "do_compile": 1000,
       "do_install": 50}
UPSTREAM = sum(OWN[t] for t in ("do_fetch", "do_unpack", "do_patch",
               "do_prepare_recipe_sysroot", "do_configure", "do_compile", "do_install"))


class RebuildCost(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.tdir = self.tmp.name

    def tearDown(self):
        self.tmp.cleanup()

    def run_tasks(self, own=OWN, skip=()):
        for t, ms in own.items():
            if t not in skip:
                rebuild_cost.record(self.tdir, t, ms)

    def cost(self, task, own_ms, **kw):
        return rebuild_cost.from_datastore(FakeData(self.tdir, RECIPE, **kw), task, own_ms)

    def test_every_sstate_task_after_install_pays_the_whole_chain(self):
        # The point of it all: populate_sysroot AND package each need compile.
        self.run_tasks()
        self.assertEqual(self.cost("do_populate_sysroot", 3), (3 + UPSTREAM, []))
        self.assertEqual(self.cost("do_package", 20), (20 + UPSTREAM, []))

    def test_early_task_pays_only_its_own_ancestors(self):
        self.run_tasks()
        self.assertEqual(self.cost("do_populate_lic", 1), (1 + 5 + 7 + 11, []))

    def test_walk_stops_at_restorable_tasks(self):
        # packagedata needs package's output, which comes back from sstate.
        self.run_tasks()
        self.assertEqual(self.cost("do_packagedata", 4), (4, []))
        self.assertEqual(self.cost("do_package_write_rpm", 9), (9, []))

    def test_diamond_ancestor_counted_once(self):
        # prepare_recipe_sysroot is reached via configure and directly.
        self.run_tasks()
        order = rebuild_cost.closure(
            "do_compile", lambda t: RECIPE[t], lambda t: False)
        self.assertEqual(sorted(order), sorted(set(order)))
        self.assertEqual(order.count("do_prepare_recipe_sysroot"), 1)

    def test_noexec_costs_nothing_and_is_walked_through(self):
        self.run_tasks(skip=("do_configure",))
        total, missing = self.cost("do_populate_sysroot", 3, noexec=("do_configure",))
        self.assertEqual(missing, [])
        self.assertEqual(total, 3 + UPSTREAM - OWN["do_configure"])

    def test_missing_record_reported(self):
        self.run_tasks(skip=("do_compile",))
        total, missing = self.cost("do_package", 20)
        self.assertEqual(missing, ["do_compile"])
        self.assertEqual(total, 20 + UPSTREAM - OWN["do_compile"])

    def test_record_from_an_earlier_run_still_counts(self):
        # compile's stamp was valid, so it didn't run this time; its file is
        # from the run that made the output being packaged now.
        self.run_tasks()
        rebuild_cost.record(self.tdir, "do_install", 60)   # only install re-ran
        self.assertEqual(self.cost("do_package", 20)[0], 20 + UPSTREAM + 10)

    def test_nonexistent_and_unexpanded_deps(self):
        deps = {"do_a": [], "do_b": ["do_${A_TASK}", "do_nosuchtask"], "do_s": ["do_b"]}
        for t, ms in (("do_a", 3), ("do_b", 5)):
            rebuild_cost.record(self.tdir, t, ms)
        d = FakeData(self.tdir, deps, sstate="do_s", extra_vars={"A_TASK": "a"})
        self.assertEqual(rebuild_cost.from_datastore(d, "do_s", 1), (1 + 5 + 3, []))

    def test_cycle_does_not_hang(self):
        deps = {"do_a": ["do_b"], "do_b": ["do_a"], "do_s": ["do_a"]}
        for t in ("do_a", "do_b"):
            rebuild_cost.record(self.tdir, t, 2)
        d = FakeData(self.tdir, deps, sstate="do_s")
        self.assertEqual(rebuild_cost.from_datastore(d, "do_s", 1), (5, []))

    def test_record_read_roundtrip(self):
        rebuild_cost.record(self.tdir, "do_compile", 1234)
        rebuild_cost.record(self.tdir, "do_compile", 99)
        self.assertEqual(rebuild_cost.read(self.tdir, "do_compile"), 99)
        self.assertEqual(sorted(os.listdir(self.tdir)), ["yocache-ms.do_compile"])

    def test_unreadable_record_is_missing(self):
        with open(os.path.join(self.tdir, "yocache-ms.do_compile"), "w") as f:
            f.write("garbage")
        self.assertIsNone(rebuild_cost.read(self.tdir, "do_compile"))
        self.assertIsNone(rebuild_cost.read(self.tdir, "do_install"))


if __name__ == "__main__":
    unittest.main()
