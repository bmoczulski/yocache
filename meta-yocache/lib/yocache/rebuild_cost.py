"""What a cache miss on one sstate object costs: the rebuild time.

On a miss, bitbake re-runs the task and every task in the same recipe that
it depends on, down to the nearest sstate tasks: those come back from the
cache, as do the other recipes' outputs. So:

    rebuild_ms(X) = own(X) + own(a) for each a in closure(X)
    closure(X)    = X's ancestors in its recipe's task graph (the [deps]
                    flags), not going past tasks in SSTATETASKS

Every ancestor is counted once, however many paths reach it, and compile's
time counts in full for each sstate task that needs it. That differs from
build_ms, which splits a recipe's time among its objects in the order they
finish so that the stats never count a millisecond twice.

Each task's own time lives in its own file under ${T}, written once per
run (record()). A task that did not run in this build, its stamp still
valid, keeps the file from the run that made its output, which is the
number we want. A noexec task costs 0 and is walked through. A task with
no file (a WORKDIR older than this code) makes the result incomplete.
"""

import os

_PREFIX = "yocache-ms."


def _path(tdir, task):
    return os.path.join(tdir, _PREFIX + task)


def record(tdir, task, ms):
    """Store a task's own run time. Write-then-rename, so a reader never sees
    a torn file; one file per task, so no locking."""
    tmp = _path(tdir, task) + ".tmp"
    with open(tmp, "w") as f:
        f.write("%d\n" % ms)
    os.replace(tmp, _path(tdir, task))


def read(tdir, task):
    """A task's recorded run time, or None when there is no usable record."""
    try:
        with open(_path(tdir, task)) as f:
            return int(f.read().strip())
    except (OSError, ValueError):
        return None


def closure(task, deps_of, restorable):
    """Ancestors of task in its recipe, in BFS order, without task itself.
    Restorable (sstate) ancestors stop the walk and are left out: restoring
    them costs next to nothing compared with re-running them."""
    seen = {task}
    order = []
    queue = list(deps_of(task))
    while queue:
        t = queue.pop(0)
        if t in seen:
            continue
        seen.add(t)
        if restorable(t):
            continue
        order.append(t)
        queue.extend(deps_of(t))
    return order


def rebuild_ms(task, own_ms, deps_of, restorable, ms_of, noexec):
    """Returns (rebuild_ms, missing): missing lists the ancestors that ran
    but have no recorded time, so the total is only a lower bound."""
    total = own_ms
    missing = []
    for t in closure(task, deps_of, restorable):
        if noexec(t):
            continue
        ms = ms_of(t)
        if ms is None:
            missing.append(t)
        else:
            total += ms
    return total, missing


def from_datastore(d, task, own_ms):
    """rebuild_ms() for a task running in bitbake, from its datastore."""
    tasks = set(d.getVar("__BBTASKS", False) or [])
    sstate = set((d.getVar("SSTATETASKS") or "").split())
    tdir = d.getVar("T")

    def deps_of(t):
        # [deps] can name tasks that don't exist (bitbake doesn't check
        # "addtask ... after foo"), and entries may need expanding.
        return [x for x in (d.expand(e) for e in (d.getVarFlag(t, "deps", False) or []))
                if x in tasks]

    def noexec(t):
        return str(d.getVarFlag(t, "noexec", False) or "").strip() not in ("", "0")

    return rebuild_ms(task, own_ms, deps_of, lambda t: t in sstate,
                      lambda t: read(tdir, t), noexec)
