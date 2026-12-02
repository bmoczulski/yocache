"""Unit tests for meta-yocache/lib/yocache/sstate_batch.py. From the repo root:
    python3 -m unittest discover -s meta-yocache/tests
A local HTTP server plays yocache (answers, advertises its maximum) and,
optionally, a proxy in front of it (a body-size limit answered with a bare
413, or with a dropped connection).
"""

import http.server
import json
import os
import sys
import threading
import unittest

# The layer's Python lives in ../lib, which bitbake (not this test) puts on
# the path; tests sit outside lib/ so they never ship as layer code.
sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), os.pardir, "lib"))

from yocache import sstate_batch  # noqa: E402


class FakeServer:
    def __init__(self, server_max=None, proxy_max_bytes=None, proxy_resets=False, old=False):
        self.old = old                          # a server without the endpoint (404)
        self.server_max = server_max            # yocache's own path limit (advertised)
        self.proxy_max_bytes = proxy_max_bytes  # a proxy's body limit (not advertised)
        self.proxy_resets = proxy_resets        # proxy drops the connection instead of 413
        self.requests = []                      # (paths in request, status)
        fake = self

        class Handler(http.server.BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def do_POST(self):
                n = int(self.headers["Content-Length"])
                if fake.old:
                    self.rfile.read(n)
                    fake.requests.append((None, 404))
                    self.send_response(404)
                    self.send_header("Content-Length", "0")
                    self.end_headers()
                    return
                if fake.proxy_max_bytes is not None and n > fake.proxy_max_bytes:
                    fake.requests.append((None, 413))
                    if fake.proxy_resets:
                        self.close_connection = True
                        self.connection.close()  # without reading the body
                        return
                    self.send_response(413)
                    self.send_header("Content-Length", "0")
                    self.end_headers()
                    return
                paths = json.loads(self.rfile.read(n))["paths"]
                hdr = {}
                if fake.server_max:
                    hdr[sstate_batch.MAX_PATHS_HEADER] = str(fake.server_max)
                if fake.server_max and len(paths) > fake.server_max:
                    fake.requests.append((len(paths), 413))
                    self.send_response(413)
                    for k, v in hdr.items():
                        self.send_header(k, v)
                    self.send_header("Content-Length", "0")
                    self.end_headers()
                    return
                fake.requests.append((len(paths), 200))
                body = json.dumps({"exists": [p.endswith("-hit") for p in paths]}).encode()
                self.send_response(200)
                for k, v in hdr.items():
                    self.send_header(k, v)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

        self.httpd = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.url = "http://127.0.0.1:%d" % self.httpd.server_address[1]
        threading.Thread(target=self.httpd.serve_forever, daemon=True).start()

    def close(self):
        self.httpd.shutdown()
        self.httpd.server_close()


def make_paths(n):
    # ~150-byte sstate-like names; every third one is stored.
    return ["ab/cd/sstate:recipe-%06d:x86_64-linux:1.0:r0:x86_64:14:%s_populate_sysroot.tar.zst%s"
            % (i, "%064x" % i, "-hit" if i % 3 == 0 else "") for i in range(n)]


class SstateBatchTest(unittest.TestCase):
    def setUp(self):
        sstate_batch.reset()

    def serve(self, **kw):
        s = FakeServer(**kw)
        self.addCleanup(s.close)
        return s

    def check(self, srv, paths, **kw):
        got = sstate_batch.exists(srv.url, paths, {"machine": "m"}, **kw)
        self.assertEqual(got, [p.endswith("-hit") for p in paths])

    def test_chunks_in_order(self):
        srv = self.serve()
        self.check(srv, make_paths(9000))
        self.assertEqual([r for r in srv.requests], [(4000, 200), (4000, 200), (1000, 200)])

    def test_server_limit_adopted_without_halving(self):
        srv = self.serve(server_max=1500)
        self.check(srv, make_paths(5000))
        # One 413 tells the client the limit; every later chunk fits.
        self.assertEqual(srv.requests[0], (4000, 413))
        self.assertTrue(all(st == 200 and n <= 1500 for n, st in srv.requests[1:]))

    def test_proxy_limit_halves_and_is_remembered(self):
        srv = self.serve(proxy_max_bytes=200_000)  # ~1300 paths
        paths = make_paths(6000)
        self.check(srv, paths)
        refused = sum(1 for _, st in srv.requests if st == 413)
        self.assertEqual(refused, 2)  # 4000 -> 2000 -> 1000
        srv.requests.clear()
        self.check(srv, paths)        # a second check starts at the learned size
        self.assertTrue(all(st == 200 for _, st in srv.requests))

    def test_proxy_that_resets_connection(self):
        srv = self.serve(proxy_max_bytes=200_000, proxy_resets=True)
        self.check(srv, make_paths(3000))

    def test_gives_up_below_floor(self):
        srv = self.serve(proxy_max_bytes=1000)  # not even MIN_CHUNK_PATHS fit
        with self.assertRaises(sstate_batch.BatchError):
            sstate_batch.exists(srv.url, make_paths(500))

    def test_old_server_is_asked_once(self):
        srv = self.serve(old=True)
        with self.assertRaises(sstate_batch.BatchUnsupported) as first:
            sstate_batch.exists(srv.url, make_paths(10))
        self.assertTrue(first.exception.first)
        for _ in range(3):  # later checks in the same build: no request, not "first"
            with self.assertRaises(sstate_batch.BatchUnsupported) as again:
                sstate_batch.exists(srv.url, make_paths(10))
            self.assertFalse(again.exception.first)
        self.assertEqual(srv.requests, [(None, 404)])

    def test_server_down(self):
        srv = self.serve()
        url = srv.url
        srv.close()
        with self.assertRaises(sstate_batch.BatchError):
            sstate_batch.exists(url, make_paths(10), timeout=5)


if __name__ == "__main__":
    unittest.main()
