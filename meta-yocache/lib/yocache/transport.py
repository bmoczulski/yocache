"""How the layer's own requests reach the YoCache server: TLS trust, a client
certificate, and HTTP Basic credentials.

bitbake fetches mirror objects itself, with wget and its own urllib code. This
module covers everything else the layer sends (uploads, the batched sstate
check, the sstate fetcher's HEADs, the end-of-build summary), so that those
requests get past an authenticating reverse proxy the same way bitbake's own
do:

- Credentials: user:password in YOCACHE_URL, else the ~/.netrc entry for its
  host. bitbake's fetcher does the same (wget reads ~/.netrc, and
  Wget.checkstatus looks it up itself), so one .netrc entry covers both. They
  are sent as Basic on the first request, not after a 401: a POST body or an
  Expect: 100-continue upload can't be replayed after a challenge.
- TLS trust: SSL_CERT_FILE / SSL_CERT_DIR when set, as bitbake's fetcher and
  hash-equivalence client use them (from the datastore, else the original
  environment, the way bb.fetch2.get_fetcher_environment looks them up), else
  the system store. Plus YOCACHE_CA_BUNDLE (a PEM file or a directory of
  hashed certificates), which is added to that store, not used instead of it.
- A client certificate for mTLS: YOCACHE_CLIENT_CERT, with its key in
  YOCACHE_CLIENT_KEY or in the same PEM file. It is sent only when the server
  asks for one.
- BB_CHECK_SSL_CERTS = "0" turns verification off, as it does for bitbake's
  fetcher.

No bitbake imports: this module is tested on its own
(meta-yocache/tests/test_transport.py).
"""

import base64
import http.client
import netrc
import os
import ssl
import threading
import urllib.parse
import urllib.request

_ctx_lock = threading.Lock()
_contexts = {}  # ssl_context()'s arguments -> SSLContext


def ssl_context(ca_bundle=None, client_cert=None, client_key=None, verify=True,
                cert_file=None, cert_dir=None):
    """An SSLContext for these settings, made once per process: loading the
    system store costs milliseconds, too much to pay per request.

    cert_file and cert_dir are SSL_CERT_FILE and SSL_CERT_DIR: as in OpenSSL,
    they replace the system store. ca_bundle is added to whichever is used."""
    key = (ca_bundle or None, client_cert or None, client_key or None, bool(verify),
           cert_file or None, cert_dir or None)
    with _ctx_lock:
        ctx = _contexts.get(key)
        if ctx is None:
            if verify:
                if cert_file or cert_dir:
                    ctx = ssl.create_default_context(cafile=cert_file or None,
                                                     capath=cert_dir or None)
                else:
                    ctx = ssl.create_default_context()
                if ca_bundle:
                    if os.path.isdir(ca_bundle):
                        ctx.load_verify_locations(capath=ca_bundle)
                    else:
                        ctx.load_verify_locations(cafile=ca_bundle)
            else:
                ctx = ssl._create_unverified_context()
            if client_cert:
                ctx.load_cert_chain(client_cert, client_key or None)
            _contexts[key] = ctx
        return ctx


_netrc_lock = threading.Lock()
_netrc_cache = {}  # path -> (mtime, netrc.netrc or None, error)


def _load_netrc(path):
    """The parsed .netrc at path (None: ~/.netrc), re-read only when it
    changes: a Transport may be made per recipe parse."""
    default = path is None
    if default:
        path = os.path.join(os.path.expanduser("~"), ".netrc")
    try:
        mtime = os.stat(path).st_mtime_ns
    except OSError:
        return None, None
    with _netrc_lock:
        hit = _netrc_cache.get(path)
        if hit and hit[0] == mtime:
            return hit[1], hit[2]
    try:
        # None for ~/.netrc, so Python checks its permissions as it does
        # for bitbake's Wget.checkstatus.
        parsed, err = netrc.netrc(None if default else path), None
    except (netrc.NetrcParseError, OSError) as e:
        parsed, err = None, str(e)
    with _netrc_lock:
        _netrc_cache[path] = (mtime, parsed, err)
    return parsed, err


def netrc_credentials(host, netrc_file=None):
    """((login, password), None) from the .netrc entry for host (its default
    entry included), or (None, None) when there is none. (None, error) when
    the file can't be used, e.g. because it's readable by others, which
    Python refuses for ~/.netrc."""
    parsed, err = _load_netrc(netrc_file)
    if parsed is None:
        return None, err
    auth = parsed.authenticators(host)
    if not auth:
        return None, None
    login, _, password = auth
    return (login or "", password or ""), None


class Transport:
    """Where and how to reach one YoCache server.

    url is YOCACHE_URL, possibly with user:password in it. Transport.url is
    the same URL without them, safe to log.
    """

    def __init__(self, url, ca_bundle=None, client_cert=None, client_key=None,
                 verify=True, cert_file=None, cert_dir=None, netrc_file=None):
        parts = urllib.parse.urlsplit(url.strip().rstrip("/"))
        self.scheme = parts.scheme or "http"
        self.https = self.scheme == "https"
        self.host = parts.hostname or ""
        self.port = parts.port or (443 if self.https else 80)
        self.path = parts.path.rstrip("/")
        host = "[%s]" % self.host if ":" in self.host else self.host
        netloc = "%s:%d" % (host, parts.port) if parts.port else host
        self.url = urllib.parse.urlunsplit((self.scheme, netloc, self.path, "", ""))
        self.ca_bundle = ca_bundle or None
        self.client_cert = client_cert or None
        self.client_key = client_key or None
        self.verify = verify
        self.cert_file = cert_file or None
        self.cert_dir = cert_dir or None
        self.netrc_error = None

        if parts.username is not None:
            creds = (urllib.parse.unquote(parts.username),
                     urllib.parse.unquote(parts.password or ""))
            self.auth_source = "YOCACHE_URL"
        else:
            creds, self.netrc_error = netrc_credentials(self.host, netrc_file)
            self.auth_source = ".netrc" if creds else None
        self.username = creds[0] if creds else None
        self._authorization = None
        if creds:
            token = base64.b64encode(("%s:%s" % creds).encode("utf-8")).decode("ascii")
            self._authorization = "Basic " + token

    def describe(self):
        """A short description for log lines, without secrets."""
        bits = []
        if self.auth_source:
            bits.append("user %s from %s" % (self.username, self.auth_source))
        if self.https and (self.cert_file or self.cert_dir):
            bits.append("trust store %s" % (self.cert_file or self.cert_dir))
        if self.https and self.ca_bundle:
            bits.append("CA %s" % self.ca_bundle)
        if self.https and self.client_cert:
            bits.append("client cert %s" % self.client_cert)
        if self.https and not self.verify:
            bits.append("certificate not verified")
        return ", ".join(bits)

    def headers(self, extra=None):
        """extra, plus the Authorization header when there are credentials."""
        h = dict(extra or {})
        if self._authorization:
            h["Authorization"] = self._authorization
        return h

    def ssl_context(self):
        return ssl_context(self.ca_bundle, self.client_cert, self.client_key, self.verify,
                           self.cert_file, self.cert_dir)

    def connection(self, timeout):
        """A new http.client connection to the server, not yet connected."""
        if self.https:
            return http.client.HTTPSConnection(self.host, self.port, timeout=timeout,
                                               context=self.ssl_context())
        return http.client.HTTPConnection(self.host, self.port, timeout=timeout)

    def endpoint(self, path):
        """Absolute URL (without credentials) of path under the server's base URL."""
        return self.url + "/" + path.lstrip("/")

    def urlopen(self, path, data=None, method=None, headers=None, timeout=60):
        """urllib's urlopen for path under the server's base URL, with this
        transport's TLS settings and credentials. Proxies from the
        environment apply as for any urllib request."""
        req = urllib.request.Request(self.endpoint(path), data=data, method=method,
                                     headers=self.headers(headers))
        handlers = []
        if self.https:
            handlers.append(urllib.request.HTTPSHandler(context=self.ssl_context()))
        return urllib.request.build_opener(*handlers).open(req, timeout=timeout)


def _fetcher_env(d, name):
    """name as bitbake's fetcher exports it: the datastore's value, else the
    original environment's (BB_ORIGENV)."""
    value = d.getVar(name)
    if not value:
        origenv = d.getVar("BB_ORIGENV", False)
        if origenv:
            value = origenv.getVar(name)
    return value or None


def settings(d):
    """The TLS settings from a bitbake datastore (anything with getVar)."""
    return dict(cert_file=_fetcher_env(d, "SSL_CERT_FILE"),
                cert_dir=_fetcher_env(d, "SSL_CERT_DIR"),
                ca_bundle=d.getVar("YOCACHE_CA_BUNDLE") or None,
                client_cert=d.getVar("YOCACHE_CLIENT_CERT") or None,
                client_key=d.getVar("YOCACHE_CLIENT_KEY") or None,
                verify=(d.getVar("BB_CHECK_SSL_CERTS") or "1") != "0")


def from_datastore(d, url=None):
    """A Transport for YOCACHE_URL (or url), with the datastore's settings."""
    return Transport(url or d.getVar("YOCACHE_URL") or "http://localhost:6768", **settings(d))
