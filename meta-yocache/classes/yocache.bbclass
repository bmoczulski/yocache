# yocache.bbclass — shared sstate + DL mirror wiring and automatic upload.
#
# Enable per build with:
#     INHERIT += "yocache"
#     YOCACHE_URL = "http://yocache.local:6768"
#
# Inheriting this class wires bitbake's mirrors at the yocache server: it
# prepends PREMIRRORS (source downloads) and prepends SSTATE_MIRRORS (sstate) from
# YOCACHE_URL (see the mirror wiring below), so no separate mirror lines are
# needed in local.conf.
#
# Artifact upload (see the "Artifact upload" section below and
# notes/sstate-upload-hook.md): the SSTATEPOSTCREATEFUNCS / do_fetch[postfuncs]
# hooks notify a cooker-resident uploader thread (lib/yocache/uploader.py) over a
# unix socket, which PUTs each blob to the server the instant it's produced.
#
# A build must never break because of this class: every network/parse failure
# in the mirror wiring, the uploader, and the lifecycle handler below is caught
# and downgraded to a bb.warn/bb.note.

# Base URL of the yocache server. The canonical place to set this is
# local.conf / site.conf; this weak default just keeps the class self-contained.
YOCACHE_URL ??= "http://localhost:6768"

# The layer's lib/ dir, put on sys.path by the handlers below. layer.conf sets
# it up to blacksail; from garburn on, bitbake drops variables set in
# layer.conf, but sets LAYERDIR_yocache globally (see conf/layer-garburn.inc).
YOCACHE_LAYER_LIBDIR ??= "${LAYERDIR_yocache}/lib"

# Import yocache.<name> from the layer's lib/ dir.
def _yocache_lib(d, name):
    import importlib, sys
    lib = d.getVar("YOCACHE_LAYER_LIBDIR")
    if lib and lib not in sys.path:
        sys.path.insert(0, lib)
    return importlib.import_module("yocache." + name)

# --- TLS and credentials ---------------------------------------------------
# For a server behind an HTTPS reverse proxy (see lib/yocache/transport.py):
#   YOCACHE_CA_BUNDLE    CA certificate(s) to trust for it, a PEM file or a
#                        hashed directory, on top of the system store (or of
#                        SSL_CERT_FILE / SSL_CERT_DIR, which are honored too)
#   YOCACHE_CLIENT_CERT  client certificate (PEM), for mTLS
#   YOCACHE_CLIENT_KEY   its private key, if not in YOCACHE_CLIENT_CERT
# Credentials (HTTP Basic) come from user:password in YOCACHE_URL, else from
# the ~/.netrc entry for its host, which is also what bitbake's fetcher uses.
YOCACHE_CA_BUNDLE ??= ""
YOCACHE_CLIENT_CERT ??= ""
YOCACHE_CLIENT_KEY ??= ""

# wget, which bitbake runs to download mirror objects, gets the same TLS
# settings as arguments: GnuTLS builds (Debian, Ubuntu) ignore SSL_CERT_FILE,
# and none reads a client certificate from the environment. Only for an
# https:// YOCACHE_URL. The arguments apply to every wget download, upstream
# ones too: --ca-certificate adds to the system store rather than replacing
# it, and a client certificate is sent only to a server that asks for one.
# OE-core doesn't set FETCHCMD_wget (bitbake has a built-in default), so a
# default is set here for the :append, only when it has anything to add.
def _yocache_wget_tls(d):
    if not (d.getVar("YOCACHE_URL") or "").startswith("https://"):
        return ""
    import os, shlex
    s = _yocache_lib(d, "transport").settings(d)
    args = []
    ca = s["ca_bundle"] or s["cert_file"] or s["cert_dir"]
    if ca:
        args.append(("--ca-directory=" if os.path.isdir(ca) else "--ca-certificate=") + ca)
    if s["client_cert"]:
        args.append("--certificate=" + s["client_cert"])
        args.append("--private-key=" + (s["client_key"] or s["client_cert"]))
    return " ".join(shlex.quote(a) for a in args)

FETCHCMD_wget ??= "${@'/usr/bin/env wget --tries=2 --timeout=100' if _yocache_wget_tls(d) else ''}"
FETCHCMD_wget:append = "${@' ' + _yocache_wget_tls(d) if _yocache_wget_tls(d) else ''}"

# bitbake's hash-equivalence client can't be given a CA, a client certificate
# or credentials other than in BB_HASHSERVE itself, which gets logged (see
# lib/yocache/hashequiv_client.py); give it the layer's, in this process,
# when BB_HASHSERVE is this server.
def _yocache_hashequiv_client(d):
    try:
        hashserve = d.getVar("BB_HASHSERVE")
        client = _yocache_lib(d, "hashequiv_client")
        if client.needed(hashserve):
            client.install(hashserve, _yocache_lib(d, "transport").from_datastore(d))
    except Exception as exc:
        bb.warn("yocache: hash equivalence TLS settings and credentials not applied: %s" % exc)

# --- Hash-equivalence (BB_HASHSERVE) default -------------------------------
# Point bitbake's hash-equivalence at this yocache instance unless the user
# already set BB_HASHSERVE somewhere (local.conf/site.conf/a distro conf):
# ws:// (wss:// for an https:// YOCACHE_URL, keeping its path) on Yocto >=
# Scarthgap, whose hashserv client supports it, else the dedicated raw-TCP
# listener (--hashequiv-addr, default :6767) for older releases. "??=" is the
# key: it only takes effect if BB_HASHSERVE has no real assignment (=, ?=,
# etc.) ANYWHERE, regardless of parse order, so a user's own setting always
# wins — but it still overrides bitbake.conf's own "BB_HASHSERVE ??= auto",
# because that's also a weak default and this class is inherited (via INHERIT)
# after bitbake.conf is parsed, so this one wins the fallback slot when nothing
# else set the variable for real.
#
# The raw-TCP listener lives on its own port, not the HTTP one in YOCACHE_URL,
# so we can't derive its external address from the URL when the server sits
# behind a port-remapping proxy. YOCACHE_HASHEQUIV_TCP_PORT is the escape
# hatch: set it to whatever port the proxy forwards to the server's 6767.
# It's TCP-only — on scarthgap and newer the WebSocket URL carries its port
# in YOCACHE_URL itself.
#
# Without user:password, even if YOCACHE_URL has them: OE-core logs this URL
# in every task log that reports a unihash. The layer sends credentials for it
# another way (see _yocache_hashequiv_client below).
YOCACHE_HASHEQUIV_TCP_PORT ??= "6767"

def _yocache_hashserve_default(d):
    import urllib.parse
    url = urllib.parse.urlsplit(d.getVar("YOCACHE_URL"))
    if hasattr(__import__('hashserv'), 'ADDR_TYPE_WS'):
        # Follow YOCACHE_URL's TLS and path, so a server behind a reverse
        # proxy at https://proxy/cache1 gets wss://proxy/cache1/hashequiv.
        scheme = "wss" if url.scheme == "https" else "ws"
        path = url.path.rstrip("/")
        return "%s://%s%s/hashequiv" % (scheme, url.netloc.rpartition("@")[2], path)
    host = url.hostname or ""
    port = d.getVar("YOCACHE_HASHEQUIV_TCP_PORT") or "6767"
    return "%s:%s" % ("[%s]" % host if ":" in host else host, port)

BB_HASHSERVE ??= "${@_yocache_hashserve_default(d)}"

# --- DL (downloads) + sstate mirror wiring --------------------------------
# Composed once here; the inc files below use them via ${...} expansion so the
# URL is not repeated per-protocol. Direct PREMIRRORS prepend avoids touching
# SOURCE_MIRROR_URL, which collapses multi-URL mirrors into 3-token lines that
# bitbake rejects with "should have paired members".
#
# Identity prefix: the server can't read X-* headers from bitbake's internal
# mirror fetcher, so build context is embedded as /key/value/ path segments
# before the kind sentinel ("sstate" or "downloads"). All keys are optional;
# missing values are silently omitted. The prefix is signature-neutral —
# SSTATE_MIRRORS and PREMIRRORS never enter a task hash (verified in sstate.bbclass).
def _yocache_identity_prefix(d):
    parts = []
    for key, var in [("machine", "MACHINE"), ("buildname", "BUILDNAME")]:
        val = (d.getVar(var) or "").strip()
        if val:
            parts += [key, val]
    return "/".join(parts) + "/" if parts else ""

#
# Downloads are a flat namespace, like any Yocto source mirror (an rsync'd
# DL_DIR, downloads.yoctoproject.org/mirror/sources): the replacement ends in
# "/" with no PATH, and bitbake's uri_replace() appends the basename it would
# store locally — the localpath basename, or the git2_*/gitshallow_* mirror
# tarball name for a VCS source. That is exactly the name yocache_notify_dl
# uploads under, so lookup and upload agree without re-implementing
# uri_replace() here. Do not add PATH back: it nests the lookup under the
# upstream path (downloads/gnu/tar/tar-1.35.tar.bz2) so it never matches the
# upload, and it mangles uninative.bbclass's own premirror, which appends
# "/uninative/<chksum>/<tarball>" to our replacement.
#
# sstate, by contrast, really is nested (<hash[:2]>/<hash[2:4]>/<file>), so its
# mirror keeps PATH.
#
# Future idea, kept on purpose: bitbake can put more than PATH into a mirror
# URL. All replacements defined in build_mirroruris() in
# bitbake/lib/bb/fetch2/__init__.py:
#   TYPE       origud.type        e.g. git / https / crate / gitsm
#   HOST       origud.host        e.g. git.openembedded.org
#   PATH       origud.path        leading-slash repo/file path
#   BASENAME   path.split('/')[-1]
#   MIRRORNAME host+path flattened (':'->'.', '/'->'.', '*'->'.')
# e.g. "type=TYPE/host=HOST/mirrorname=MIRRORNAME/basename=BASENAME/path=PATH/"
# Embedded in the downloads URL as /key=value/ segments ahead of the flat
# basename (the replacement still ends in "/", so uri_replace() still appends
# it), they would tell the server where each download came from upstream, worth
# recording in the db. That only works once the server strips such segments
# off before resolving the blob name, the way parseIdentityPath strips the
# /machine/<m>/ prefix. Until then they would break the flat lookup.
YOCACHE_DL_URL = "${YOCACHE_URL}/${@_yocache_identity_prefix(d)}downloads/"
YOCACHE_SS_URL = "${YOCACHE_URL}/${@_yocache_identity_prefix(d)}sstate/PATH;downloadfilename=PATH"

# Faster setscene check (see yocache_checkhashes and lib/yocache/sstate_fetcher.py
# below):
#   YOCACHE_BATCH_HASHCHECK = "1"  one POST /api/v1/sstate/exists for all objects,
#                                  chained in front of BB_HASHCHECK_FUNCTION; on by
#                                  default, "0" turns it off
#   YOCACHE_SSTATE_FETCHER = "1"   EXPERIMENTAL opt-in: a cheap per-object HEAD for
#                                  the yocache sstate mirror instead of Wget's
#
# The sstate fetcher is on by default, though, when the layer has TLS settings
# or credentials that bitbake's Wget.checkstatus can't use: it trusts only the
# system store or SSL_CERT_FILE (not YOCACHE_CA_BUNDLE), presents no client
# certificate, and fails on user:password in YOCACHE_URL (it keeps them in the
# host name it resolves). Without the fetcher, each setscene task would then
# find nothing and its task would run in full.
def _yocache_sstate_fetcher_default(d):
    import urllib.parse
    url = urllib.parse.urlsplit(d.getVar("YOCACHE_URL") or "")
    if url.username is not None:
        return "1"
    if url.scheme == "https" and (d.getVar("YOCACHE_CA_BUNDLE") or d.getVar("YOCACHE_CLIENT_CERT")):
        return "1"
    return "0"

YOCACHE_SSTATE_FETCHER ??= "${@_yocache_sstate_fetcher_default(d)}"
YOCACHE_BATCH_HASHCHECK ??= "1"
# Paths per batched request to start with (default 4000, ~620 KB, under
# nginx's 1 MiB default body limit); adapts down on a 413, see sstate_batch.py.
YOCACHE_BATCH_CHUNK ??= ""

def _yocache_register_fetcher(d):
    """Put the yocache sstate fetcher in front of Wget in this process."""
    if d.getVar("YOCACHE_SSTATE_FETCHER") != "1":
        return
    import sys
    lib = d.getVar("YOCACHE_LAYER_LIBDIR")
    if lib and lib not in sys.path:
        sys.path.insert(0, lib)
    from yocache import sstate_fetcher
    sstate_fetcher.register()

def _yocache_skip_fetch(d, kind):
    types = (d.getVar("YOCACHE_SKIP_FETCH_TYPES") or "").split()
    return "all" in types or kind in types or ("sstate-cache" in types and kind == "sstate")

# Build PREMIRRORS dynamically: only include protocols whose fetch2 module is
# present in this bitbake version. cvs/bzr/osc were dropped in modern bitbake;
# rather than hard-coding which version removed them, probe via importlib so
# this adapts automatically as modules come and go.
def _yocache_premirrors(d):
    import importlib
    dl_url = d.getVar("YOCACHE_DL_URL")
    # (premirror pattern, bb.fetch2.<module> that handles it)
    candidates = [
        ("svn://.*/.*",    "svn"),
        ("git://.*/.*",    "git"),
        ("gitsm://.*/.*",  "gitsm"),
        ("hg://.*/.*",     "hg"),
        ("p4://.*/.*",     "perforce"),
        ("https?://.*/.*", "wget"),
        ("ftp://.*/.*",    "wget"),
        ("npm://.*/?.*",   "npm"),
        # Legacy protocols removed in modern bitbake — included only if present.
        ("cvs://.*/.*",    "cvs"),
        ("bzr://.*/.*",    "bzr"),
        ("osc://.*/.*",    "osc"),
    ]
    seen = {}
    lines = []
    for pattern, module in candidates:
        if module not in seen:
            try:
                importlib.import_module("bb.fetch2." + module)
                seen[module] = True
            except ImportError:
                seen[module] = False
        if seen[module]:
            lines.append("%s    %s" % (pattern, dl_url))
    return " \\n ".join(lines) + " \\n "

YOCACHE_PREMIRRORS = "${@'' if _yocache_skip_fetch(d, 'downloads') else _yocache_premirrors(d)}"
YOCACHE_SS_MIRRORS = "${@'' if _yocache_skip_fetch(d, 'sstate') else 'file://.* ' + d.getVar('YOCACHE_SS_URL') + ' \\n '}"

# --- Per-recipe task-time ledger -------------------------------------------
# Backs the build-time attribution described near yocache_task_started
# below: a plain-text, append-only file (one "<task> <ms>" line per real
# task completion) under ${T}, so a downstream sstate task can credit
# itself with the wall-clock time of every upstream (non-sstate) task that
# fed it, not just its own. ${T} = ${WORKDIR}/temp, and bitbake's own
# _exec_task creates it unconditionally for every task before TaskStarted
# even fires, so there's no directory race to guard against here.
#
# Locking uses a dedicated sibling path (<ledger>.lock), never the ledger
# file itself: bb.utils.lockfile() opens whatever path it's given and holds
# its own fd on it for the lock's duration, so using a separate path keeps
# that fd completely independent of this code's own open() calls on the
# ledger's actual content.
def _yocache_ledger_path(d):
    import os
    return os.path.join(d.getVar("T"), "yocache-tasktimes.log")

# Append one task's own elapsed ms, tagged with this invocation's BUILDNAME.
# O(1): no read, no parse, no rewrite of existing content — cheap enough to
# call on every single task completion in the build. The BUILDNAME tag is
# what lets a sweep (below) tell "upstream work from THIS build" apart from
# a leftover from an earlier, unrelated invocation of the same recipe in the
# same WORKDIR (e.g. a partial/forced rebuild — "bitbake -c compile -f" —
# that skips do_fetch entirely because its stamp is still valid, so nothing
# ever resets the ledger between invocations).
def _yocache_ledger_write(d, task, ms):
    path = _yocache_ledger_path(d)
    buildname = d.getVar("BUILDNAME") or ""
    lf = bb.utils.lockfile(path + ".lock")
    if lf is None:
        return
    try:
        with open(path, "a") as f:
            f.write("%s %s %d\n" % (buildname, task, ms))
    except Exception as exc:
        bb.note("yocache: ledger append failed: %s" % exc)
    finally:
        bb.utils.unlockfile(lf)

# Sum only the lines tagged with THIS invocation's BUILDNAME, then truncate
# the ledger to empty so the next sstate task to consume it starts from
# zero. A line tagged with a different (or missing) BUILDNAME is a leftover
# from an earlier, unrelated invocation — silently ignored, never credited
# to this build, and flushed out by the truncate below regardless. A
# malformed line (e.g. a torn write from a crash) is skipped the same way —
# telemetry must never break a build. Returns 0 on any failure.
def _yocache_ledger_sweep_and_clear(d):
    path = _yocache_ledger_path(d)
    buildname = d.getVar("BUILDNAME") or ""
    lf = bb.utils.lockfile(path + ".lock")
    if lf is None:
        return 0
    total = 0
    try:
        try:
            with open(path, "r") as f:
                for line in f:
                    parts = line.split()
                    if len(parts) == 3 and parts[0] == buildname:
                        try:
                            total += int(parts[2])
                        except ValueError:
                            pass
        except FileNotFoundError:
            pass
        with open(path, "w"):
            pass  # truncate — also flushes out any foreign-BUILDNAME lines
    except Exception as exc:
        bb.note("yocache: ledger sweep failed: %s" % exc)
    finally:
        bb.utils.unlockfile(lf)
    return total

# Dunfell..Honister require _prepend; Kirkstone+ require :prepend.
# LAYERSERIES_CORENAMES is set by meta/conf/layer.conf and is available here.
require classes/${@'yocache-mirrors-compat.inc' if bb.utils.filter('LAYERSERIES_CORENAMES', 'dunfell gatesgarth hardknott honister', d) else 'yocache-mirrors-new.inc'}

python () {
    # The sstate fetcher must be registered wherever an sstate mirror URL is
    # fetched: here for the task workers (setscene downloads), and in
    # yocache_config_parsed for the cooker (the setscene check). Where it
    # isn't, the same http(s) URL simply goes to stock Wget.
    _yocache_register_fetcher(d)
    # Likewise for the hash-equivalence client's TLS and credentials: here for the
    # task workers (they report unihashes), at ConfigParsed for the cooker.
    _yocache_hashequiv_client(d)

    # SSTATEPOSTCREATEFUNCS: must be set via d.appendVar, not a text operator.
    # sstate.bbclass hard-assigns SSTATEPOSTCREATEFUNCS = "" at parse time;
    # this anonymous function runs after that, so d.appendVar() survives to
    # expansion time when sstate_package() reads the variable.
    d.appendVar("SSTATEPOSTCREATEFUNCS", " yocache_notify_sstate")
}

# --- Batched setscene check (YOCACHE_BATCH_HASHCHECK, on by default) ------
# bitbake asks BB_HASHCHECK_FUNCTION which setscene tasks are likely to
# succeed: fn(sq_data, d, siginfo=, currentcount=, summary=, **kwargs), stable
# since bitbake 1.44 (2019) and documented to tolerate an inexact answer.
# Rather than replace OE-core's sstate_checkhashes, yocache_checkhashes is
# chained in front of whatever function is configured (saved as
# YOCACHE_HASHCHECK_NEXT at ConfigParsed, after every conf file and global
# class has had its say): it asks yocache about every object not present
# locally in one POST, and hands only the rest to the next function, which
# keeps doing the local SSTATE_DIR check, other mirrors (yocache's own is
# switched off for it: yocache already answered), siggen.checkhashes (locked
# signatures) and the toaster event for them. Since the next function
# then sees a subset, it is called with summary=False and the summary line is
# printed here, in the same format, over the whole set.

def _yocache_sstate_relpath(tid, sq_data, siginfo, d):
    # Same as sstate_checkhashes' getsstatefile() in OE-core sstate.bbclass,
    # which is nested and can't be called from here. Keep in sync.
    splithashfn = sq_data['hashfn'][tid].split(" ")
    spec = splithashfn[1]
    extrapath = d.getVar("NATIVELSBSTRING") + "/" if splithashfn[0] == "True" else ""
    tname = bb.runqueue.taskname_from_tid(tid)[3:]
    if tname in ["fetch", "unpack", "patch", "populate_lic", "preconfigure"] and splithashfn[2]:
        spec = splithashfn[2]
        extrapath = ""
    return extrapath + generate_sstatefn(spec, sq_data['unihash'][tid], tname, siginfo, d)

def yocache_checkhashes(sq_data, d, siginfo=False, currentcount=0, summary=True, **kwargs):
    import os, time
    nxt = d.getVar("YOCACHE_HASHCHECK_NEXT") or "sstate_checkhashes"

    def call_next(sqd, summ, dd=d):
        locs = {"sqd": sqd, "d": dd, "siginfo": siginfo, "currentcount": currentcount,
                "summ": summ, "kwargs": kwargs}
        return bb.utils.better_eval(
            nxt + "(sqd, d, siginfo=siginfo, currentcount=currentcount, summary=summ, **kwargs)", locs)

    tids = list(sq_data['hash'])
    if siginfo or not tids or _yocache_skip_fetch(d, "sstate") or not d.getVar("YOCACHE_URL"):
        return call_next(sq_data, summary)

    t0 = time.time()
    sstate_dir = d.getVar("SSTATE_DIR")
    local, ask, paths = set(), [], []
    for tid in tids:
        rel = _yocache_sstate_relpath(tid, sq_data, siginfo, d)
        if os.path.exists(os.path.join(sstate_dir, rel)):
            local.add(tid)  # the next function finds, touches and counts it
        else:
            ask.append(tid)
            paths.append(rel)

    remote = set()
    if ask:
        import sys
        lib = d.getVar("YOCACHE_LAYER_LIBDIR")
        if lib and lib not in sys.path:
            sys.path.insert(0, lib)
        from yocache import sstate_batch
        ident = {}
        for key, var in (("machine", "MACHINE"), ("buildname", "BUILDNAME")):
            val = (d.getVar(var) or "").strip()
            if val:
                ident[key] = val
        try:
            # Chunked, sized to fit the server's and any proxy's body limit;
            # see lib/yocache/sstate_batch.py.
            exists = sstate_batch.exists(d.getVar("YOCACHE_URL"), paths, ident,
                                         chunk_paths=int(d.getVar("YOCACHE_BATCH_CHUNK") or 0) or None,
                                         transport=_yocache_lib(d, "transport").from_datastore(d))
            remote = {tid for tid, ok in zip(ask, exists) if ok}
        except sstate_batch.BatchUnsupported as e:
            # An older server: say so once per process, not on each of the
            # possibly hundreds of re-checks a build makes.
            if e.first:
                bb.warn("yocache: %s; checking per object (upgrade the server, or set "
                        "YOCACHE_BATCH_HASHCHECK = \"0\" to stop this warning)" % e)
            return call_next(sq_data, summary)
        except Exception as e:
            # Never break a build over this: the next function asks the
            # mirror object by object, as without this class.
            bb.warn("yocache: batched sstate check failed (%s), checking per object" % e)
            return call_next(sq_data, summary)

    rest = [t for t in tids if t not in remote]
    sub = {k: ({t: v[t] for t in rest if t in v} if isinstance(v, dict) else v)
           for k, v in sq_data.items()}
    # yocache has answered for every object it was asked about, so the next
    # function must not ask it again one HEAD at a time (on a miss-heavy build
    # that undid nearly all the gain): give it a datastore with yocache's sstate
    # mirror switched off. It still checks SSTATE_DIR and any other mirrors.
    nd = bb.data.createCopy(d)
    nd.setVar("YOCACHE_SKIP_FETCH_TYPES", ((d.getVar("YOCACHE_SKIP_FETCH_TYPES") or "") + " sstate").strip())
    found = set(call_next(sub, False, nd)) | remote
    bb.debug(1, "yocache: batched sstate check: %d asked, %d on yocache, %d left to %s, %.2fs"
             % (len(ask), len(remote), len(rest), nxt, time.time() - t0))

    if summary:
        # Same line as sstate_checkhashes prints, over the whole set.
        total = len(tids)
        found_local = len(local & found)
        complete = (len(found) + currentcount) / (total + currentcount) * 100 if currentcount else 0
        match = len(found) / total * 100 if total else 0
        bb.plain("Sstate summary: Wanted %d Local %d Mirrors %d Missed %d Current %d (%d%% match, %d%% complete)" %
            (total, found_local, len(found) - found_local, total - len(found), currentcount, match, complete))
    return found

python yocache_config_parsed () {
    # Cooker side of the sstate fetcher (see the anonymous function above).
    _yocache_register_fetcher(d)
    _yocache_hashequiv_client(d)
    # Chain yocache_checkhashes in front of the configured hash check. Idempotent:
    # a memory-resident server re-fires ConfigParsed on every reparse.
    if d.getVar("YOCACHE_BATCH_HASHCHECK") == "1":
        current = d.getVar("BB_HASHCHECK_FUNCTION")
        if current and current != "yocache_checkhashes":
            d.setVar("YOCACHE_HASHCHECK_NEXT", current)
            d.setVar("BB_HASHCHECK_FUNCTION", "yocache_checkhashes")
}
addhandler yocache_config_parsed
yocache_config_parsed[eventmask] = "bb.event.ConfigParsed"

# --- Artifact upload (sstate + DL) ---------------------------------------
# The read side above pulls from yocache; this is the write side. bitbake has no
# push path, so the SSTATEPOSTCREATEFUNCS / do_fetch[postfuncs] hooks below
# notify a cooker-resident uploader thread (lib/yocache/uploader.py) over a unix
# socket, and it PUTs each blob to ${YOCACHE_URL}/{sstate,downloads}/<name>.
# Why a thread in the cooker and not the hook itself: a hook runs in a short-lived
# worker that os._exit()s, so it can neither block on the upload nor spawn a
# surviving thread — see notes/sstate-upload-hook.md.

# Unix socket the worker hooks send notifies to; the cooker uploader listens here.
# Any length works: a path over the 107-byte unix socket limit is reached
# through a shorter name for its directory (lib/yocache/unix_socket.py).
YOCACHE_UPLOAD_SOCK ??= "${TMPDIR}/yocache-upload.sock"

# Per-type upload opt-out: space-separated list of artifact types to skip.
# Valid values: "sstate" (or "sstate-cache"), "downloads", "all". Example:
#   YOCACHE_SKIP_UPLOAD_TYPES = "downloads"   # fetch from cache but don't push DL artifacts
#   YOCACHE_SKIP_UPLOAD_TYPES = "sstate"      # only suppress sstate uploads
#   YOCACHE_SKIP_UPLOAD_TYPES = "all"         # upload nothing (shortcut for "sstate downloads")
YOCACHE_SKIP_UPLOAD_TYPES ??= ""

# Per-type fetch opt-out: omit the relevant PREMIRRORS / SSTATE_MIRRORS entry so
# bitbake never tries yocache for that artifact type. Use on CI builders that
# should populate the cache but never read from it (cold builds must stay cold).
# Valid values: "sstate" (or "sstate-cache"), "downloads", "all". Example:
#   YOCACHE_SKIP_FETCH_TYPES = "downloads"    # fetch sstate from cache; never DL from it
#   YOCACHE_SKIP_FETCH_TYPES = "sstate"       # fetch DL from cache; never sstate from it
#   YOCACHE_SKIP_FETCH_TYPES = "all"          # populate-only; never read from yocache
YOCACHE_SKIP_FETCH_TYPES ??= ""

# Space-separated list of recipe names (PN) to exclude from all cache uploads.
# A build-side complement to the server's --block-recipe flag: recipes known to
# produce non-reproducible or broken artifacts are silently skipped before any
# socket or network I/O rather than being rejected after the fact at the server.
#
# Blocking propagates downstream: a recipe that transitively DEPENDS on a
# blocked recipe is skipped too, named as "depends on blocked recipe(s)" in
# the warning, not "blocked recipe" — a consumer of tainted output can be
# just as unsafe to share as the tainted recipe itself, even though its own
# taskhash never reflects that (see _yocache_blocked_by below).
YOCACHE_BLOCK_RECIPES ??= ""

# Returns (own_pn_if_directly_blocked, sorted list of blocked upstream PNs
# this task transitively depends on) so a hook can log exactly why it's
# skipping. BB_TASKDEPDATA is bitbake's own recursive dependency closure for
# the task currently executing — set by bitbake-worker for every task (see
# RunQueue.build_taskdepdata in bitbake/lib/bb/runqueue.py) — so no separate
# graph walk is needed here, just a scan of a dict bitbake already built.
def _yocache_blocked_by(d, blocked):
    if not blocked:
        return None, []
    pn = d.getVar("PN") or ""
    own = pn if pn in blocked else None
    taskdepdata = d.getVar("BB_TASKDEPDATA", False) or {}
    upstream = sorted({td[0] for td in taskdepdata.values() if td[0] in blocked and td[0] != pn})
    return own, upstream

# Size of the cooker uploader's PUT worker pool.
YOCACHE_UPLOAD_THREADS ??= "4"

# Per-artifact upload logging: "quiet" (default) only logs failures/conflicts;
# "verbose" also logs a NOTE for every successful PUT and every skip (server
# already has it) — useful for devel, too noisy for routine builds since it's
# one line per artifact.
YOCACHE_UPLOAD_LOG_LEVEL ??= "quiet"

# Make the git mirror tarballs actually exist so there's something to upload:
# without these, DL_DIR holds only the bare git2/<...> clone dir, no tarball
# (see notes/git-mirror-tarballs.md). Weak so a build can still opt out.
# Bitbake master (2.21.0, for garburn) reads these with d.getBool() since
# commit 0b059b6aa and refuses to parse a git:// SRC_URI if they are "1";
# 2.20 and older make no hg mirror tarballs unless it is exactly "1".
BB_GENERATE_MIRROR_TARBALLS ??= "${@'True' if hasattr(d, 'getBool') else '1'}"
BB_GENERATE_SHALLOW_TARBALLS ??= "${@'True' if hasattr(d, 'getBool') else '1'}"

# The uninative shim is fetched by uninative.bbclass in its own BuildStarted
# handler, not by any recipe's do_fetch, so yocache_notify_dl never sees it.
# Upload it under the "uninative/<chksum>/<tarball>" name that
# uninative.bbclass's own premirror entry looks it up by. Runs in the cooker,
# next to the uploader, so it queues directly with submit() instead of going
# through the socket. Every later build re-submits once; the server answers
# with a cheap 412 skip.
#
# One attempt per build, claimed first thing: this is called on every
# heartbeat, so every call after the first must cost next to nothing (one
# uncontended lock and a set lookup). One attempt is enough even when it
# finds nothing: the shim can only appear during BuildStarted, which is over
# before the first heartbeat.
def _yocache_notify_uninative(d):
    from yocache import uploader
    if not uploader.claim_once("uninative"):
        return
    import os
    if not bb.data.inherits_class("uninative", d):
        return
    chksum = d.getVarFlag("UNINATIVE_CHECKSUM", d.getVar("BUILD_ARCH"))
    tarball = d.getVar("UNINATIVE_TARBALL")
    dldir = d.getVar("UNINATIVE_DLDIR")
    if not (chksum and tarball and dldir):
        return
    # May be a symlink to wherever the fetcher stored it (see
    # uninative.bbclass); isfile() and the uploader's open() follow it.
    path = os.path.join(dldir, chksum, tarball)
    if os.path.isfile(path):
        uploader.submit("downloads", path, "uninative/%s/%s" % (chksum, tarball),
                        {"sha256": chksum})

# When to call it: as early as possible, without touching INHERIT order. Our
# BuildStarted handler runs before uninative's (a local.conf INHERIT lands
# ahead of INHERIT_DISTRO), so the shim isn't there yet at that point. The
# cooker enables HeartbeatEvent only after every BuildStarted handler has
# returned, and uninative fetches synchronously inside its own, so the first
# heartbeat (BB_HEARTBEAT_EVENT, 1s by default) already finds it on disk.
# yocache_build_lifecycle retries at BuildCompleted for a build too short to
# see a heartbeat. Everything is caught: an exception escaping a heartbeat
# handler makes bitbake's server idle loop quit.
python yocache_uninative_upload () {
    try:
        _yocache_notify_uninative(e.data)
    except Exception as exc:
        bb.note("yocache: uninative upload notify failed: %s" % exc)
}
addhandler yocache_uninative_upload
yocache_uninative_upload[eventmask] = "bb.event.HeartbeatEvent"

python yocache_build_lifecycle () {
    import json
    import urllib.parse

    d = e.data

    import sys
    _yclib = d.getVar('YOCACHE_LAYER_LIBDIR')
    if _yclib and _yclib not in sys.path:
        sys.path.insert(0, _yclib)

    def yocache_print_build_stats():
        # One-line "yocache helped you" / "you helped your teammates" summary,
        # printed once at BuildCompleted next to bitbake's own built-in
        # "Sstate summary: Wanted ... Mirrors ..." line. Fetched from
        # GET /api/build-stats/<BUILDNAME> only after uploader.stop(d) above
        # has drained, so this build's own final uploads are already
        # reflected in the server's numbers. Best-effort like everything else
        # here: a fetch/parse failure is a bb.note, never a build problem.
        buildname = d.getVar("BUILDNAME")
        base_url = d.getVar("YOCACHE_URL")
        if not (buildname and base_url):
            bb.note("yocache: build stats summary skipped (BUILDNAME=%r, YOCACHE_URL %s)"
                    % (buildname, "set" if base_url else "unset"))
            return
        try:
            from yocache import transport
            tr = transport.from_datastore(d)
            path = "api/build-stats/%s" % urllib.parse.quote(buildname, safe="")
            with tr.urlopen(path, timeout=5) as resp:
                stats = json.loads(resp.read().decode("utf-8"))
        except Exception as exc:
            bb.note("yocache: could not fetch build stats: %s" % exc)
            return

        def _hms(seconds):
            h, rem = divmod(int(seconds or 0), 3600)
            m, s = divmod(rem, 60)
            return "%02d:%02d:%02d" % (h, m, s)

        def _object_bits(ss, dl):
            # Only mention a category if it actually has something to report,
            # so a build that only touched sstate (or only downloads) doesn't
            # get a misleading "0 download object(s)" tacked on.
            bits = []
            if ss.get("count", 0):
                bits.append("%d sstate" % ss["count"])
            if dl.get("count", 0):
                bits.append("%d download" % dl["count"])
            return bits

        up_ss = stats.get("uploads", {}).get("sstate", {})
        up_dl = stats.get("uploads", {}).get("downloads", {})
        dn_ss = stats.get("downloads", {}).get("sstate", {})
        dn_dl = stats.get("downloads", {}).get("downloads", {})

        clauses = []
        reused_bits = _object_bits(dn_ss, dn_dl)
        if reused_bits:
            clause = "reused %s object(s)" % " + ".join(reused_bits)
            if dn_ss.get("count", 0):
                clause += ", saving ~%s of rebuild time" % _hms(dn_ss.get("seconds", 0))
            clauses.append(clause)
        contributed_bits = _object_bits(up_ss, up_dl)
        if contributed_bits:
            clause = "contributed %s object(s)" % " + ".join(contributed_bits)
            if up_ss.get("count", 0):
                clause += ", worth ~%s to your teammates, you rock! ❤️" % _hms(up_ss.get("seconds", 0))
            clauses.append(clause)

        # Nothing on either side (e.g. a build with no cache interaction at
        # all) — say nothing rather than an empty "yocache summary:" line.
        if not clauses:
            clauses.append("not used in this build")
        bb.plain("yocache summary: " + " | ".join(clauses))

    # Start the cooker-resident artifact uploader for this build. This
    # handler runs in the cooker (BuildStarted fires there), the only place
    # a thread can outlive a task. Fail-soft: an upload must never break a
    # build.
    if isinstance(e, bb.event.BuildStarted):
        try:
            from yocache import uploader
            uploader.start(d)
        except Exception as exc:
            bb.warn("yocache: could not start uploader: %s" % exc)

    # Drain and stop the uploader before the build is considered finished. The
    # synchronous drain here is the barrier that guarantees queued PUTs complete
    # before teardown (critical in a kas-container, which exits at build end and
    # would otherwise kill in-flight uploads).
    if isinstance(e, bb.event.BuildCompleted):
        try:
            # Fallback for a build that ended before its first heartbeat
            # (see yocache_uninative_upload); a no-op if that already ran.
            _yocache_notify_uninative(d)
        except Exception as exc:
            bb.warn("yocache: uninative upload notify failed: %s" % exc)
        try:
            from yocache import uploader
            uploader.stop(d)
        except Exception as exc:
            bb.warn("yocache: could not stop uploader: %s" % exc)
        try:
            yocache_print_build_stats()
        except Exception as exc:
            bb.warn("yocache: could not print build stats summary: %s" % exc)
        try:
            # Repeated here, where the build ends, as the warning at its
            # start is easily lost among thousands of task lines.
            from yocache import uploader
            why = uploader.start_error()
            if why:
                bb.warn("yocache: nothing from this build was uploaded, the uploader "
                        "could not start: %s" % why)
        except Exception as exc:
            bb.warn("yocache: could not check the uploader: %s" % exc)
}

addhandler yocache_build_lifecycle
yocache_build_lifecycle[eventmask] = "bb.event.BuildStarted bb.event.BuildCompleted"


# --- Upload notify hooks (run in worker processes) -----------------------
# These fire the instant an artifact is produced and do the cheapest possible
# thing: send one line to the cooker uploader's unix socket and return. No
# blocking on the network, no thread (a worker os._exit()s and would kill it).
# All failures are caught — an upload must never break a build.

# Wall-clock task timing, so an uploaded sstate artifact can carry "this took
# N seconds to build" to the server — including the upstream, non-sstate
# tasks (do_fetch/do_unpack/do_patch/do_configure/do_compile/do_install, none
# of which are ever in SSTATETASKS) that a cache hit on THIS artifact also
# lets bitbake skip. That upstream time can't be measured inside a single
# task the way buildstats.bbclass measures its own (classes-global/
# buildstats.bbclass: stash start on TaskStarted, read back on TaskSucceeded
# in the same forked worker process) — it has to be carried across several
# different tasks' separate forked processes, i.e. persisted to disk. See
# the per-recipe task-time ledger helpers above (_yocache_ledger_*).
#
# The mechanism, in three pieces:
#   1. yocache_task_started (below): stash this task's own start time, same
#      as before. Every ledger line is tagged with BUILDNAME at write time
#      (see _yocache_ledger_write), so — unlike an earlier version of this
#      mechanism — there's no need to guess when a build is "starting over"
#      (e.g. by resetting on do_fetch): a partial/forced rebuild that skips
#      do_fetch (its stamp still valid) gets its own fresh BUILDNAME anyway,
#      so anything it writes is automatically distinguishable from — and
#      never mixed with — a leftover from an earlier, unrelated invocation
#      of the same recipe in the same WORKDIR.
#   2. yocache_task_finished (bb.build.TaskSucceeded, new): for every real
#      task, appends its own elapsed ms to the ledger — UNLESS the stash is
#      already gone, which happens whenever this same task is itself
#      sstate-cacheable and yocache_notify_sstate (below) already consumed
#      it. That single consume-on-read (d.delVar) is what stops a task's
#      own time from being reported twice — once directly by its own sstate
#      upload, and again by whichever later task sweeps the ledger. It also
#      means no SSTATETASKS lookup is needed here to know "this task
#      already reported itself". _setscene tasks (cache-hit restores) are
#      excluded explicitly instead: sstate.bbclass never wraps them with
#      sstate_task_prefunc/postfunc, so their stash is never consumed by
#      step 3, and restore latency must not be credited as rebuild time.
#   3. yocache_notify_sstate (below): sweeps and clears the ledger, crediting
#      only this invocation's own BUILDNAME-tagged lines (anything else is a
#      foreign leftover, ignored but still flushed out by the clear), and
#      adds that total to its own task's elapsed time. Whichever sstate
#      sibling gets there first (e.g. do_populate_sysroot vs. do_package,
#      which can run in genuinely parallel forked processes) claims the
#      whole currently-unclaimed pool; the loser finds it already empty.
#      Because an ancestor task's TaskSucceeded (hence its ledger append)
#      always completes before any descendant even starts, the only real
#      race is sibling vs. sibling, which the ledger's lock resolves — each
#      millisecond is claimed exactly once.
python yocache_task_started () {
    d.setVar("__yocache_task_started", e.time)
}
addhandler yocache_task_started
yocache_task_started[eventmask] = "bb.build.TaskStarted"

# Records every real task's own elapsed time into the per-recipe ledger, for
# a later sstate task to absorb. See the three-piece mechanism described
# above yocache_task_started. Deliberately its own addhandler, separate from
# yocache_build_lifecycle: local bookkeeping only, fires on a task event
# neither of that handler's two subscriptions cover.
python yocache_task_finished () {
    import time
    task = getattr(e, "task", None)
    if not task or task.endswith("_setscene"):
        return
    started = d.getVar("__yocache_task_started", False)
    if started is None:
        # Either never stashed, or already consumed by this same task's own
        # yocache_notify_sstate (it deletes the stash right after using it)
        # — either way, nothing new to credit.
        return
    ms = int(round((time.time() - started) * 1000))
    _yocache_ledger_write(d, task, ms)
    # Also this task's own time on its own, for rebuild_cost (see
    # yocache_notify_sstate). Only non-sstate tasks get here, and only those
    # are ever summed: an sstate ancestor stops the walk.
    try:
        import sys
        _yclib = d.getVar('YOCACHE_LAYER_LIBDIR')
        if _yclib and _yclib not in sys.path:
            sys.path.insert(0, _yclib)
        from yocache import rebuild_cost
        rebuild_cost.record(d.getVar("T"), task, ms)
    except Exception as exc:
        bb.note("yocache: task time record failed: %s" % exc)
}
addhandler yocache_task_finished
yocache_task_finished[eventmask] = "bb.build.TaskSucceeded"

# After an sstate archive is created and signed, hand it (and its sidecars) to
# the uploader. SSTATE_PKG is the finished blob; runs in SSTATE_BUILDDIR (see
# sstate.bbclass). A fully usable mirror needs the sidecars too: bitbake HEADs
# <pkg>.siginfo on every restore, and <pkg>.sig when sstate is signed.
python yocache_notify_sstate () {
    import os, sys, time
    _yclib = d.getVar('YOCACHE_LAYER_LIBDIR')
    if _yclib and _yclib not in sys.path:
        sys.path.insert(0, _yclib)
    try:
        _blocked = set((d.getVar("YOCACHE_BLOCK_RECIPES") or "").split())
        _own, _upstream = _yocache_blocked_by(d, _blocked)
        if _own:
            bb.warn("yocache: skipping sstate upload for blocked recipe %s" % _own)
            return
        if _upstream:
            bb.warn("yocache: skipping sstate upload for %s — depends on blocked recipe(s): %s"
                    % (d.getVar("PN"), ", ".join(_upstream)))
            return
        from yocache import uploader
        path = d.getVar("SSTATE_PKG")
        if not (path and os.path.exists(path)):
            bb.warn("yocache: sstate upload missing path: %s" % path)
            return

        # Wall-clock time this task took to run, if yocache_task_started caught
        # its start above, PLUS whatever upstream (non-sstate) task time this
        # sstate object also lets bitbake skip (see the ledger mechanism
        # described above yocache_task_started). Stashed as a plain datastore
        # var so it flows out through recipe_meta below, exactly like
        # PN/PV/etc., and reaches the server as the
        # X-BitBake-var-YOCACHE_BUILD_MS PUT header. Milliseconds, not whole
        # seconds: most sstate-producing tasks (e.g. admin/packaging steps,
        # *-native quick builds) finish in well under a second, and
        # int()-truncating to whole seconds would report 0 for every one of
        # them.
        _started = d.getVar("__yocache_task_started", False)
        _now = time.time()
        if _started is not None:
            # Consume the stash: this is what tells yocache_task_finished
            # (bb.build.TaskSucceeded, fires after this postfunc) that this
            # task's own time has already been reported here, so it must not
            # write it into the ledger too — that would let a later sstate
            # task absorb it a second time.
            d.delVar("__yocache_task_started")
            own_ms = int(round((_now - _started) * 1000))
            absorbed_ms = _yocache_ledger_sweep_and_clear(d)
            d.setVar("YOCACHE_BUILD_MS", str(own_ms + absorbed_ms))
            # What a miss on this object costs: own time plus every
            # non-sstate ancestor in this recipe, each in full (compile
            # counts for populate_sysroot AND package). Unlike build_ms,
            # not a share of the recipe's time. Left unset when an ancestor
            # has no record (older WORKDIR): a lower bound would underprice
            # the object.
            try:
                from yocache import rebuild_cost
                # BB_CURRENTTASK has no do_ prefix (siggen.py adds it too)
                _task = "do_" + d.getVar("BB_CURRENTTASK")
                _rb, _missing = rebuild_cost.from_datastore(d, _task, own_ms)
                if _missing:
                    bb.note("yocache: no rebuild_ms, no time recorded for %s" % " ".join(_missing))
                else:
                    d.setVar("YOCACHE_REBUILD_MS", str(_rb))
            except Exception as exc:
                bb.note("yocache: rebuild_ms failed: %s" % exc)

        sock = d.getVar("YOCACHE_UPLOAD_SOCK")
        sstate_dir = d.getVar("SSTATE_DIR")
        recipe_meta = {var: d.getVar(var) for var in uploader._RECIPE_META_VARS}

        def notify(p):
            # Upload under the SSTATE_DIR-relative path, NOT the bare basename:
            # bitbake stores/fetches sstate as <hash[:2]>/<hash[2:4]>/<file>
            # (generate_sstatefn in sstate.bbclass), and SSTATE_MIRRORS looks it
            # up at exactly that path. Sending the basename drops the two-level
            # prefix, so the GET/HEAD from the mirror never finds the blob. Use
            # the path bitbake itself computed (authoritative) rather than
            # re-deriving the prefix from the hash.
            name = os.path.relpath(p, sstate_dir) if sstate_dir \
                else os.path.basename(p)
            bb.note("yocache: notifying about sstate path: %s, name: %s" % (p, name))
            uploader.notify(sock, "sstate", p, name, recipe_meta=recipe_meta)

        notify(path)

        # .siginfo: sstate_package() dumps this just AFTER SSTATEPOSTCREATEFUNCS
        # (this hook), so it does not exist yet here. Create it the same way
        # sstate is about to — dump_this_task is idempotent, so sstate's later
        # call simply utime()s our file — then upload it. SSTATE_PKG was already
        # finalized by sstate_report_unihash (which ran before this hook), so the
        # path is correct.
        siginfo = path + ".siginfo"
        if not os.path.exists(siginfo):
            bb.siggen.dump_this_task(siginfo, d)
        if os.path.exists(siginfo):
            notify(siginfo)
        else:
            bb.warn("yocache: siginfo still missing: %s" % siginfo)

        # .sig: written by sstate_create_and_sign_package BEFORE this hook, but
        # only for signed sstate (SSTATE_SIG_KEY). Ship it iff it exists.
        sig = path + ".sig"
        if os.path.exists(sig):
            notify(sig)
    except Exception as exc:
        bb.warn("yocache: sstate upload notify failed: %s" % exc)
}
# The hook registration (d.appendVar in the anonymous python () above) must
# not perturb taskhashes/unihashes — a cache layer must be transparent, so
# enabling yocache must not force a full rebuild or prevent sstate sharing
# with non-yocache builds.  The vardep*exclude flags below achieve that; they
# use [flag] syntax which is stable across all bitbake versions.
SSTATEPOSTCREATEFUNCS[vardepvalueexclude] .= "| yocache_notify_sstate"
sstate_package[vardepsexclude] += "yocache_notify_sstate"
# BB_TASKDEPDATA (read by _yocache_blocked_by, called above) is bitbake's
# own per-invocation dependency-closure snapshot, not recipe metadata — it
# must never enter a task's signature, same reasoning as the excludes above.
yocache_notify_sstate[vardepsexclude] += "BB_TASKDEPDATA"

# After a recipe's do_fetch, hand every fetched artifact to the uploader:
# the mirror tarballs (git2_*/gitshallow_*) and the plain SRC_URI downloads.
# Reconstructs the Fetch object the same way base_do_fetch does, then notifies
# whichever of each url's localpath/fullmirror/fullshallow exist on disk.
# bitbake 1.46 (dunfell) predates Fetch.expanded_urldata() and
# FetchMethod.implicit_urldata(), so list a gitsm:// URL's submodules, nested
# ones too, the way 1.48's GitSM.implicit_urldata() later did: through the
# process_submodules() walker that 1.46's GitSM.download() itself uses.
def _yocache_implicit_urldata(fetch_cls, ud, d):
    import os
    method = ud.method
    if not hasattr(method, "process_submodules"):
        return []
    urldata = []
    def add_submodule(ud, url, module, modpath, workdir, ld):
        url += ";bareclone=1;nobranch=1"
        sub = fetch_cls([url], ld, cache=False)
        for su in sub.urls:
            urldata.append(sub.ud[su])
            urldata.extend(_yocache_implicit_urldata(fetch_cls, sub.ud[su], ld))
    if os.path.isdir(ud.clonedir):
        method.process_submodules(ud, ud.clonedir, add_submodule, d)
    elif getattr(ud, "shallow", False) and os.path.exists(ud.fullshallow):
        # Only the shallow tarball was fetched: its .gitmodules is inside.
        import shutil, subprocess, tempfile
        tmpdir = tempfile.mkdtemp(dir=d.getVar("DL_DIR"))
        try:
            subprocess.check_call(["tar", "-xzf", ud.fullshallow], cwd=tmpdir)
            method.process_submodules(ud, tmpdir, add_submodule, d)
        finally:
            shutil.rmtree(tmpdir)
    return urldata

python yocache_notify_dl () {
    import os, sys
    _yclib = d.getVar('YOCACHE_LAYER_LIBDIR')
    if _yclib and _yclib not in sys.path:
        sys.path.insert(0, _yclib)
    try:
        _blocked = set((d.getVar("YOCACHE_BLOCK_RECIPES") or "").split())
        _own, _upstream = _yocache_blocked_by(d, _blocked)
        if _own:
            bb.warn("yocache: skipping downloads upload for blocked recipe %s" % _own)
            return
        if _upstream:
            bb.warn("yocache: skipping downloads upload for %s — depends on blocked recipe(s): %s"
                    % (d.getVar("PN"), ", ".join(_upstream)))
            return
        from bb import fetch2
        from yocache import uploader
        src_uri = (d.getVar("SRC_URI") or "").split()
        if not src_uri:
            return
        sock = d.getVar("YOCACHE_UPLOAD_SOCK")
        recipe_meta = {var: d.getVar(var) for var in uploader._RECIPE_META_VARS}
        fetcher = fetch2.Fetch(src_uri, d)
        seen = set()
        # Bitbake stores recipe-declared checksums as ud.<algo>_expected after
        # verifying them in do_fetch.  These are only meaningful for the actual
        # downloaded file (localpath) — mirror tarballs (fullmirror / fullshallow)
        # are generated by bitbake and have no recipe checksum, so we send nothing
        # for them and let the server compute its own.
        _CHECKSUM_ATTRS = ("sha256", "sha1", "md5", "sha384", "sha512")
        # gitsm:// fetches each submodule through a nested Fetch of its own,
        # so its mirror tarballs are not in fetcher.urls; expanded_urldata()
        # adds them (recursively). Expanded one URL at a time so a failure
        # there costs only that URL's submodules, not the whole recipe.
        # bitbake < 1.48 (dunfell) has no expanded_urldata, see
        # _yocache_implicit_urldata.
        urldata = []
        for u in fetcher.urls:
            try:
                if hasattr(fetcher, "expanded_urldata"):
                    urldata += fetcher.expanded_urldata([u])
                else:
                    urldata.append(fetcher.ud[u])
                    urldata += _yocache_implicit_urldata(fetch2.Fetch, fetcher.ud[u], d)
            except Exception as _e:
                bb.warn("yocache: listing implicit downloads of %s failed: %s" % (u, _e))
                urldata.append(fetcher.ud[u])
        for ud in urldata:
            if ud.type == "file":
                continue
            # Repack the full mirror tarball if the local bare clone is newer.
            # Without this, a builder that warms from yocache and then fetches
            # upstream updates will never refresh the tarball (bitbake's
            # build_mirror_data guard is "not os.path.exists(fullmirror)").
            if (getattr(ud, 'write_tarballs', False)
                    and getattr(ud, 'fullmirror', None)
                    and getattr(ud, 'localpath', None)
                    and os.path.isfile(ud.fullmirror)
                    and os.path.exists(ud.localpath)
                    and os.path.getmtime(ud.localpath) > os.path.getmtime(ud.fullmirror)):
                _tmp = ud.fullmirror + ".yocache-repack"
                try:
                    os.rename(ud.fullmirror, _tmp)
                    ud.method.build_mirror_data(ud, d)
                    bb.note("yocache: repacked stale mirror tarball %s" % os.path.basename(ud.fullmirror))
                except Exception as _e:
                    bb.warn("yocache: repack of %s failed: %s" % (os.path.basename(ud.fullmirror), _e))
                    if os.path.exists(_tmp) and not os.path.exists(ud.fullmirror):
                        os.rename(_tmp, ud.fullmirror)
                else:
                    if os.path.exists(_tmp):
                        os.remove(_tmp)
            localpath_checksums = {
                algo: getattr(ud, algo + "_expected", None) or ""
                for algo in _CHECKSUM_ATTRS
            }
            # Drop empty values; if the dict is empty, notify() won't include
            # a "checksums" key and the server marks the blob "locally computed".
            localpath_checksums = {k: v for k, v in localpath_checksums.items() if v}
            for cand in (getattr(ud, "localpath", None),
                         getattr(ud, "fullmirror", None),
                         getattr(ud, "fullshallow", None)):
                if cand and cand not in seen and os.path.isfile(cand):
                    seen.add(cand)
                    cksums = localpath_checksums if cand == ud.localpath else {}
                    uploader.notify(sock, "downloads", cand,
                                    os.path.basename(cand), cksums or None,
                                    recipe_meta=recipe_meta)
    except Exception as exc:
        bb.warn("yocache: dl upload notify failed: %s" % exc)
}
do_fetch[postfuncs] += "yocache_notify_dl"
# Transparency, as on the sstate hook: keep the notify out of do_fetch's
# signature so enabling yocache doesn't change do_fetch taskhashes (and the
# unihashes that depend on them). '+=' is fine here — unlike SSTATEPOSTCREATEFUNCS
# nothing hard-resets the do_fetch[postfuncs] flag after this class.
do_fetch[vardepsexclude] += "yocache_notify_dl"
# Same reasoning as yocache_notify_sstate's exclude above: BB_TASKDEPDATA
# (read by _yocache_blocked_by, called above) must never enter do_fetch's
# signature.
yocache_notify_dl[vardepsexclude] += "BB_TASKDEPDATA"
