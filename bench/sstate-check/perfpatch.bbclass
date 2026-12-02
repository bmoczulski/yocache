# bench/sstate-check variants "sslcache" and "nocheck": patch the cooker at
# ConfigParsed to measure which parts of the sstate mirror check cost what.
# Experiment only, never for real builds.
PERFPATCH ??= ""
python perfpatch_apply() {
    import ssl, bb.fetch2.wget as w
    mode = d.getVar("PERFPATCH")
    if mode == "sslcache" and not getattr(ssl, "_perf_patched", False):
        orig = ssl.create_default_context
        cache = {}
        def cached(*a, **kw):
            k = (a, tuple(sorted(kw.items())))
            if k not in cache:
                cache[k] = orig(*a, **kw)
            return cache[k]
        ssl.create_default_context = cached
        ssl._perf_patched = True
    if mode == "nocheck" and not getattr(w.Wget, "_perf_patched", False):
        w.Wget.checkstatus = lambda self, fetch, ud, d, try_again=True: True
        w.Wget._perf_patched = True
}
addhandler perfpatch_apply
perfpatch_apply[eventmask] = "bb.event.ConfigParsed"
