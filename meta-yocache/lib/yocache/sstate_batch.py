"""Batched sstate existence check against a yocache server.

Used by yocache_checkhashes (YOCACHE_BATCH_HASHCHECK, on by default).

exists() asks POST /api/v1/sstate/exists which of many sstate objects the server
has, in chunks, so the request body stays under whatever limit sits on the
way:

- Chunks start at DEFAULT_CHUNK_PATHS paths (~620 KB of JSON at ~156 bytes a
  path), under nginx's default client_max_body_size of 1 MiB.
- The server advertises its own maximum in X-Yocache-Batch-Max-Paths on
  every answer, 413 included; the client adopts it at once.
- A 413 without that header comes from something in between (a reverse
  proxy): the chunk is halved and resent. So is a connection reset while
  sending, the way some proxies refuse a body instead of answering 413.
- The size that works is remembered per server for the rest of the process
  (the bitbake cooker), so later checks don't pay for finding it again.
- Below MIN_CHUNK_PATHS, or on any other failure (server down, 5xx, a
  malformed answer), BatchError is raised and the caller falls back to
  bitbake's own per-object check.
- A server without the endpoint (older than 0.2.0: 404, 405 or 501) is
  remembered as such for the rest of the process: BatchUnsupported is raised
  at once on every later call, without a request, with .first set only the
  first time so the caller can say so once. A build may run the check
  hundreds of times (bitbake re-checks after hash-equivalence redirects).

No bitbake imports: this module is tested on its own
(meta-yocache/tests/test_sstate_batch.py).
"""

import json
import threading
import urllib.error

from . import transport as _transport

DEFAULT_CHUNK_PATHS = 4000
MIN_CHUNK_PATHS = 100
MAX_PATHS_HEADER = "X-Yocache-Batch-Max-Paths"
ENDPOINT = "/api/v1/sstate/exists"

_lock = threading.Lock()
_learned = {}  # server base URL -> chunk size (paths) known to work
_unsupported = set()  # server base URLs that have no batch endpoint


class BatchError(Exception):
    """The batched check could not be completed; check per object instead."""


class BatchUnsupported(BatchError):
    """The server has no batch endpoint. first is True only the first time
    this is raised for that server in this process."""

    def __init__(self, msg, first):
        super().__init__(msg)
        self.first = first


class _Missing(Exception):
    pass


class _TooLarge(Exception):
    def __init__(self, server_max):
        super().__init__("request too large")
        self.server_max = server_max


def reset():
    """Forget learned chunk sizes and unsupported servers (for tests)."""
    with _lock:
        _learned.clear()
        _unsupported.clear()


def _advertised(headers):
    try:
        n = int(headers.get(MAX_PATHS_HEADER) or 0)
    except ValueError:
        return None
    return n if n > 0 else None


def _post(tr, endpoint, ident, chunk, timeout):
    body = json.dumps(dict(ident, paths=chunk)).encode()
    try:
        with tr.urlopen(ENDPOINT, data=body, method="POST", timeout=timeout,
                        headers={"Content-Type": "application/json"}) as resp:
            answer = json.load(resp)
            server_max = _advertised(resp.headers)
    except urllib.error.HTTPError as e:
        # An error answer is an open response too: close it now rather than
        # whenever the exception, kept as the raised error's __context__,
        # gets collected.
        e.close()
        if e.code == 413:
            raise _TooLarge(_advertised(e.headers)) from None
        if e.code in (404, 405, 501):
            raise _Missing() from None
        raise BatchError("HTTP %d from %s" % (e.code, endpoint)) from None
    except (ConnectionResetError, BrokenPipeError):
        # Some proxies drop the connection instead of answering 413.
        raise _TooLarge(None) from None
    except urllib.error.URLError as e:
        if isinstance(e.reason, (ConnectionResetError, BrokenPipeError)):
            raise _TooLarge(None) from None
        raise BatchError("%s: %s" % (endpoint, e.reason)) from None
    except (OSError, ValueError) as e:
        raise BatchError("%s: %s" % (endpoint, e)) from None
    exists = answer.get("exists") if isinstance(answer, dict) else None
    if not isinstance(exists, list) or len(exists) != len(chunk):
        raise BatchError("malformed answer from %s" % endpoint)
    return [bool(x) for x in exists], server_max


def exists(url, paths, ident=None, chunk_paths=None, timeout=60, transport=None):
    """Return one bool per path, in order: does the yocache server at url
    (its base URL, e.g. http://host:6768) store that sstate object?

    ident is the build identity ({"machine": ..., "buildname": ...}) the
    server records the lookups under. chunk_paths overrides the starting
    chunk size (a learned size takes precedence). transport (a
    yocache.transport.Transport for url) carries TLS settings and
    credentials; without one, url's own user:password or ~/.netrc apply.
    Raises BatchError when the check can't be completed.
    """
    tr = transport or _transport.Transport(url)
    base = tr.url
    endpoint = tr.endpoint(ENDPOINT)
    ident = ident or {}
    with _lock:
        if base in _unsupported:
            raise BatchUnsupported("%s has no batch endpoint" % base, first=False)
        size = _learned.get(base) or chunk_paths or DEFAULT_CHUNK_PATHS
    size = max(size, MIN_CHUNK_PATHS)

    result = []
    i = 0
    while i < len(paths):
        chunk = paths[i:i + size]
        try:
            answer, server_max = _post(tr, endpoint, ident, chunk, timeout)
        except _Missing:
            with _lock:
                first = base not in _unsupported
                _unsupported.add(base)
            raise BatchUnsupported("%s has no %s (server older than 0.2.0?)"
                                   % (base, endpoint[len(base):]), first=first) from None
        except _TooLarge as e:
            if e.server_max and e.server_max < len(chunk):
                size = max(e.server_max, 1)      # the server said what fits
            elif len(chunk) > MIN_CHUNK_PATHS:
                size = max(len(chunk) // 2, MIN_CHUNK_PATHS)  # a proxy: halve
            else:
                raise BatchError("%s refuses even %d paths per request" % (endpoint, len(chunk))) from None
            continue
        result.extend(answer)
        i += len(chunk)
        if server_max and server_max < size:
            size = server_max
        with _lock:
            _learned[base] = size
    return result
