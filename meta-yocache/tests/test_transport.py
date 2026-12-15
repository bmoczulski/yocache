"""Unit tests for meta-yocache/lib/yocache/transport.py.
From the repo root:
    python3 -m unittest discover -s meta-yocache/tests
A local HTTP server checks what the layer's requests carry.
"""

import base64
import http.server
import io
import json
import os
import sys
import tempfile
import threading
import types
import unittest

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), os.pardir, "lib"))

from yocache import sstate_batch, transport  # noqa: E402
from yocache.two_phase_put import TwoPhasePut  # noqa: E402


def basic(user, password):
    return "Basic " + base64.b64encode(("%s:%s" % (user, password)).encode()).decode()


class Netrc:
    """A temporary .netrc, owner-only like ~/.netrc has to be."""

    def __init__(self, text):
        fd, self.path = tempfile.mkstemp()
        os.write(fd, text.encode())
        os.close(fd)
        os.chmod(self.path, 0o600)

    def close(self):
        os.unlink(self.path)


class Datastore:
    def __init__(self, **values):
        self.values = values

    def getVar(self, name, expand=True):
        return self.values.get(name)


class TestCredentials(unittest.TestCase):
    def setUp(self):
        self.netrc = Netrc("machine cache.example login nu password np\n")
        self.addCleanup(self.netrc.close)

    def test_from_url(self):
        t = transport.Transport("https://u%40x:p%3Aw@cache.example:8443/ci/",
                                netrc_file=self.netrc.path)
        self.assertEqual(t.url, "https://cache.example:8443/ci")
        self.assertEqual(t.path, "/ci")
        self.assertEqual((t.host, t.port), ("cache.example", 8443))
        self.assertEqual(t.auth_source, "YOCACHE_URL")
        self.assertEqual(t.headers()["Authorization"], basic("u@x", "p:w"))

    def test_from_netrc(self):
        t = transport.Transport("http://cache.example:6768", netrc_file=self.netrc.path)
        self.assertEqual(t.url, "http://cache.example:6768")
        self.assertEqual(t.auth_source, ".netrc")
        self.assertEqual(t.headers()["Authorization"], basic("nu", "np"))
        self.assertIn("user nu from .netrc", t.describe())
        self.assertNotIn("np", t.describe())

    def test_none(self):
        t = transport.Transport("http://elsewhere:6768", netrc_file=self.netrc.path)
        self.assertIsNone(t.auth_source)
        self.assertEqual(t.headers({"A": "b"}), {"A": "b"})
        self.assertEqual(t.describe(), "")

    def test_netrc_missing(self):
        t = transport.Transport("http://cache.example", netrc_file="/nonexistent/.netrc")
        self.assertIsNone(t.auth_source)
        self.assertIsNone(t.netrc_error)

    def test_netrc_reread_when_changed(self):
        n = Netrc("machine h login a password 1\n")
        self.addCleanup(n.close)
        self.assertEqual(transport.netrc_credentials("h", n.path), (("a", "1"), None))
        with open(n.path, "w") as f:
            f.write("machine h login b password 2\n")
        os.utime(n.path, ns=(1, 1))  # a different mtime, however fast the test runs
        self.assertEqual(transport.netrc_credentials("h", n.path), (("b", "2"), None))


class TestSettings(unittest.TestCase):
    def test_datastore(self):
        d = Datastore(YOCACHE_CA_BUNDLE="/ca.pem", YOCACHE_CLIENT_CERT="/c.pem",
                      SSL_CERT_FILE="/bundle.pem", BB_CHECK_SSL_CERTS="0")
        self.assertEqual(transport.settings(d), dict(
            cert_file="/bundle.pem", cert_dir=None, ca_bundle="/ca.pem",
            client_cert="/c.pem", client_key=None, verify=False))

    def test_ssl_cert_file_from_original_environment(self):
        # As bb.fetch2.get_fetcher_environment: the datastore first, then
        # BB_ORIGENV.
        d = Datastore(BB_ORIGENV=Datastore(SSL_CERT_DIR="/etc/certs"))
        s = transport.settings(d)
        self.assertEqual((s["cert_file"], s["cert_dir"], s["verify"]), (None, "/etc/certs", True))

    def test_context_cached(self):
        self.assertIs(transport.ssl_context(), transport.ssl_context())
        self.assertIsNot(transport.ssl_context(), transport.ssl_context(verify=False))


class Recorder:
    """A server that records each request's method, path and headers."""

    def __init__(self, status=200, body=b"{}"):
        self.requests = []
        rec = self

        class Handler(http.server.BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, *a):
                pass

            def _answer(self):
                rec.requests.append((self.command, self.path, dict(self.headers)))
                n = int(self.headers.get("Content-Length") or 0)
                if self.headers.get("Expect") == "100-continue":
                    self.send_response_only(100)
                    self.end_headers()
                payload = self.rfile.read(n) if n else b""
                out = body
                if self.path.endswith("/exists"):
                    out = json.dumps({"exists": [True] * len(json.loads(payload)["paths"])}).encode()
                self.send_response(status)
                self.send_header("Content-Length", str(len(out)))
                self.end_headers()
                self.wfile.write(out)

            do_GET = do_POST = do_PUT = _answer

        self.httpd = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=self.httpd.serve_forever, daemon=True).start()
        self.base = "http://127.0.0.1:%d" % self.httpd.server_address[1]

    def close(self):
        self.httpd.shutdown()
        self.httpd.server_close()


class TestRequests(unittest.TestCase):
    def setUp(self):
        self.srv = Recorder(status=201)
        self.addCleanup(self.srv.close)
        self.url = self.srv.base.replace("http://", "http://u:p@") + "/prefix"
        sstate_batch.reset()

    def test_urlopen(self):
        t = transport.Transport(self.url)
        with t.urlopen("api/build-stats/x", timeout=5) as r:
            r.read()
        method, path, headers = self.srv.requests[0]
        self.assertEqual((method, path), ("GET", "/prefix/api/build-stats/x"))
        self.assertEqual(headers["Authorization"], basic("u", "p"))

    def test_batch(self):
        self.assertEqual(sstate_batch.exists(self.url, ["a", "b"]), [True, True])
        method, path, headers = self.srv.requests[0]
        self.assertEqual((method, path), ("POST", "/prefix/api/v1/sstate/exists"))
        self.assertEqual(headers["Authorization"], basic("u", "p"))

    def test_two_phase_put(self):
        t = transport.Transport(self.url)
        with TwoPhasePut(t, timeout=5) as put:
            status, _, _ = put.send("/prefix/sstate/x", {
                "Content-Length": "3", "Expect": "100-continue", "If-None-Match": "*"},
                io.BytesIO(b"abc"))
        self.assertEqual(status, 201)
        method, path, headers = self.srv.requests[0]
        self.assertEqual((method, path), ("PUT", "/prefix/sstate/x"))
        self.assertEqual(headers["Authorization"], basic("u", "p"))


class TestNoPasswordInMessages(unittest.TestCase):
    """What the layer logs must never show a password from YOCACHE_URL, also
    when a request fails: bitbake core may print the mirror URLs it gets,
    but the layer's own lines don't."""

    def setUp(self):
        sstate_batch.reset()

    def assertClean(self, text):
        self.assertNotIn("s3cret", text)

    def test_batch_unreachable(self):
        with self.assertRaises(sstate_batch.BatchError) as cm:
            sstate_batch.exists("http://builder:s3cret@127.0.0.1:1/ci", ["a"], timeout=2)
        self.assertClean(str(cm.exception))

    def test_batch_refused(self):
        srv = Recorder(status=401, body=b"no")
        self.addCleanup(srv.close)
        url = srv.base.replace("http://", "http://builder:s3cret@")
        with self.assertRaises(sstate_batch.BatchError) as cm:
            sstate_batch.exists(url, ["a"])
        self.assertClean(str(cm.exception))

    def test_uploader_lines(self):
        from yocache import uploader
        lines = []
        saved = uploader._note, uploader._warn
        uploader._note = uploader._warn = lines.append
        self.addCleanup(lambda: setattr(uploader, "_note", saved[0]))
        self.addCleanup(lambda: setattr(uploader, "_warn", saved[1]))
        srv = Recorder(status=401, body=b"no")
        self.addCleanup(srv.close)
        with tempfile.TemporaryDirectory() as tmp:
            blob = os.path.join(tmp, "blob")
            with open(blob, "wb") as f:
                f.write(b"abc")
            for base in (srv.base.replace("http://", "http://builder:s3cret@"),
                         "http://builder:s3cret@127.0.0.1:1"):
                up = uploader.Uploader(os.path.join(tmp, "sock"), base, 1)
                lines.append(up.base_url + " " + up.transport.describe())
                up._upload("sstate", blob, "x", None)
        self.assertEqual(len(lines), 4)
        for line in lines:
            self.assertClean(line)


if __name__ == "__main__":
    unittest.main()
