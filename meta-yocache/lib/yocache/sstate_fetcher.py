"""A cheap existence check for the yocache sstate mirror.

EXPERIMENTAL, opt-in via YOCACHE_SSTATE_FETCHER = "1".

bitbake's setscene check (sstate_checkhashes) asks the sstate mirror about
every object with bb.fetch2's Wget.checkstatus(). Per object, that builds a
fresh ssl.create_default_context() (loading the whole CA bundle, ~3 ms, even
for plain http://) and a new urllib opener, and most of it runs under the GIL,
so the check stops scaling at ~4 threads: ~7 s for core-image-minimal's
~2000 objects against a server that answers each HEAD in ~0.1 ms.

YocacheSstate is Wget in every respect but one: checkstatus() sends its HEAD
over a persistent per-thread http.client connection, with one SSL context per
process. It is inserted in front of Wget in bb.fetch2.methods and claims only
http(s) URLs under ${YOCACHE_URL} that point into the sstate store, so every
other URL, and every download, is still Wget's own. The mirror URL itself is
unchanged: in a process where this isn't registered, stock Wget handles it.
Anything unusual (a proxy configured, a redirect, an error) falls back to
Wget's checkstatus rather than guessing.
"""

import http.client
import ssl
import threading
import urllib.parse

import bb.fetch2
from bb.fetch2.wget import Wget


class YocacheSstate(Wget):
    def __init__(self):
        super().__init__()
        self._local = threading.local()
        self._ssl_lock = threading.Lock()
        self._ssl_ctx = None

    def supports(self, ud, d):
        if ud.type not in ("http", "https"):
            return False
        base = (d.getVar("YOCACHE_URL") or "").rstrip("/")
        return bool(base) and ud.url.startswith(base + "/") and "/sstate/" in ud.url

    def _context(self, d):
        with self._ssl_lock:
            if self._ssl_ctx is None:
                if self.check_certs(d):
                    self._ssl_ctx = ssl.create_default_context()
                else:
                    self._ssl_ctx = ssl._create_unverified_context()
            return self._ssl_ctx

    def _conn(self, https, netloc, d, fresh=False):
        conns = getattr(self._local, "conns", None)
        if conns is None:
            conns = self._local.conns = {}
        key = (https, netloc)
        c = conns.get(key)
        if c is None or fresh:
            if c is not None:
                c.close()
            if https:
                c = http.client.HTTPSConnection(netloc, timeout=30, context=self._context(d))
            else:
                c = http.client.HTTPConnection(netloc, timeout=30)
            conns[key] = c
        return c

    def checkstatus(self, fetch, ud, d, try_again=True):
        https = ud.type == "https"
        if d.getVar("https_proxy" if https else "http_proxy") or d.getVar("all_proxy"):
            return super().checkstatus(fetch, ud, d, try_again)
        # Build the request target from the raw URL string, exactly as
        # Wget.checkstatus does, so the path bytes on the wire are the same.
        parts = urllib.parse.urlparse(ud.url.split(";")[0])
        path = (parts.path or "/") + ("?" + parts.query if parts.query else "")
        for attempt in (0, 1):
            c = self._conn(https, parts.netloc, d, fresh=attempt > 0)
            try:
                c.request("HEAD", path, headers={"Accept": "*/*", "User-Agent": "yocache-sstate-check"})
                r = c.getresponse()
                r.read()
            except (OSError, http.client.HTTPException):
                if attempt == 0:
                    continue  # stale keep-alive connection: reconnect once
                return super().checkstatus(fetch, ud, d, try_again)
            if 200 <= r.status < 300:
                return True
            if r.status == 404:
                return False
            return super().checkstatus(fetch, ud, d, try_again)  # redirect, auth, 5xx...
        return False


_registered = False
_lock = threading.Lock()


def register():
    """Put YocacheSstate in front of Wget in bb.fetch2.methods, once per process."""
    global _registered
    with _lock:
        if _registered:
            return
        if not any(isinstance(m, YocacheSstate) for m in bb.fetch2.methods):
            bb.fetch2.methods.insert(0, YocacheSstate())
        _registered = True
