"""The layer's TLS settings and credentials for bitbake's hash-equivalence
client.

bitbake connects to a ws:// or wss:// BB_HASHSERVE with websockets.connect(uri)
and nothing else (bb/asyncrpc/client.py). So:

- it trusts only what a default SSL context trusts (the system store, or
  SSL_CERT_FILE / SSL_CERT_DIR, which siggen sets in the environment while it
  talks to the server), and it can't present a client certificate;
- its only way to send credentials is user:password in BB_HASHSERVE, and
  OE-core logs that URL in every task log that reports a unihash
  ("Reported task ... to wss://user:password@...").

When BB_HASHSERVE points at YOCACHE_URL's host and port, install() wraps
websockets.connect in this process, so that connections there get the layer's
SSL context (when it has a CA or client certificate of its own) and an
Authorization header (when YOCACHE_URL or ~/.netrc has credentials for the
host). BB_HASHSERVE itself carries no credentials. Any other connection goes
through untouched, and a call that passes ssl= or credentials of its own keeps
them.

It has to run in every process that talks to the server: the cooker (the
runqueue asks for unihashes) and each task's worker process (tasks report
them).
"""

import inspect
import threading
import urllib.parse

_lock = threading.Lock()
_targets = {}  # (host, port) -> (SSLContext or None, Authorization or None)


def _key(url):
    parts = urllib.parse.urlsplit(url)
    return (parts.hostname, parts.port or (443 if parts.scheme == "wss" else 80))


def needed(hashserve):
    """Cheap check, without reading any file: could install() apply?"""
    return bool(hashserve) and hashserve.startswith(("ws://", "wss://"))


def _headers_kwarg(connect):
    # websockets >= 14 (the asyncio implementation) calls it
    # additional_headers; the legacy one, extra_headers.
    try:
        params = inspect.signature(connect).parameters
    except (TypeError, ValueError):
        return "additional_headers"
    return "extra_headers" if "extra_headers" in params and "additional_headers" not in params \
        else "additional_headers"


def _add_header(headers, name, value):
    if headers is None:
        return [(name, value)]
    if isinstance(headers, dict):
        return dict(headers, **{name: value})
    return list(headers) + [(name, value)]


def install(hashserve, transport):
    """Give connections to hashserve the transport's SSL context and
    credentials, if hashserve is the transport's server and there is
    anything to give. Returns True when it does."""
    if not needed(hashserve):
        return False
    secure = hashserve.startswith("wss://")
    if _key(hashserve) != (transport.host, transport.port) or secure != transport.https:
        return False
    ctx = transport.ssl_context() if secure and (transport.ca_bundle or transport.client_cert) else None
    auth = transport.headers().get("Authorization")
    if ctx is None and auth is None:
        return False
    try:
        import websockets
    except ImportError:
        return False
    with _lock:
        _targets[_key(hashserve)] = (ctx, auth)
        if getattr(websockets.connect, "_yocache", False):
            return True
        orig = websockets.connect
        headers_kwarg = _headers_kwarg(orig)

        def connect(uri, *args, **kwargs):
            if isinstance(uri, str) and uri.startswith(("ws://", "wss://")):
                c, a = _targets.get(_key(uri), (None, None))
                if c is not None and uri.startswith("wss://") and "ssl" not in kwargs:
                    kwargs["ssl"] = c
                if a is not None and urllib.parse.urlsplit(uri).username is None:
                    kwargs[headers_kwarg] = _add_header(kwargs.get(headers_kwarg), "Authorization", a)
            return orig(uri, *args, **kwargs)

        connect._yocache = True
        connect.__wrapped__ = orig
        websockets.connect = connect
    return True
