# bench/sstate-check: time the setscene check itself. Chained, at ConfigParsed,
# in front of whatever BB_HASHCHECK_FUNCTION is configured by then (stock
# sstate_checkhashes, or yocache_checkhashes in front of it: this class is
# inherited after yocache, so its handler runs later), it prints the wall time
# of the main call (the one that prints the summary) as
#   BENCH_HASHCHECK <seconds> s for <n> tasks
# Experiment only, never for real builds.

python benchtime_install () {
    current = d.getVar("BB_HASHCHECK_FUNCTION")
    if current and current != "benchtime_checkhashes":
        d.setVar("BENCHTIME_NEXT", current)
        d.setVar("BB_HASHCHECK_FUNCTION", "benchtime_checkhashes")
}
addhandler benchtime_install
benchtime_install[eventmask] = "bb.event.ConfigParsed"

def benchtime_checkhashes(sq_data, d, siginfo=False, currentcount=0, summary=True, **kwargs):
    import time
    locs = {"sq_data": sq_data, "d": d, "siginfo": siginfo, "currentcount": currentcount,
            "summary": summary, "kwargs": kwargs}
    t0 = time.perf_counter()
    found = bb.utils.better_eval(d.getVar("BENCHTIME_NEXT") +
        "(sq_data, d, siginfo=siginfo, currentcount=currentcount, summary=summary, **kwargs)", locs)
    if summary:
        bb.plain("BENCH_HASHCHECK %.3f s for %d tasks via %s" %
                 (time.perf_counter() - t0, len(sq_data["hash"]), d.getVar("BENCHTIME_NEXT")))
    return found
