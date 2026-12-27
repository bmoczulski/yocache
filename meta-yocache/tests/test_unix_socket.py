"""Unit tests for meta-yocache/lib/yocache/unix_socket.py and the uploader's
use of it. From the repo root:
    python3 -m unittest discover -s meta-yocache/tests
Sockets go in a temporary directory nested deep enough to be over the
107-byte limit.
"""

import errno
import os
import shutil
import socket
import sys
import tempfile
import threading
import unittest
from unittest import mock

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), os.pardir, "lib"))

from yocache import unix_socket, uploader  # noqa: E402


class DeepDir(unittest.TestCase):
    def setUp(self):
        self.top = tempfile.mkdtemp(prefix="yocache-sock-")
        self.addCleanup(shutil.rmtree, self.top)
        self.deep = os.path.join(self.top, "bitbake-builds", "d" * 60, "build", "tmp")
        os.makedirs(self.deep)
        self.path = os.path.join(self.deep, "yocache-upload.sock")
        self.assertFalse(unix_socket.fits(self.path))
        self.cwd = os.getcwd()

    def tearDown(self):
        self.assertEqual(os.getcwd(), self.cwd, "working directory not restored")

    def roundtrip(self):
        """listen() then connect(), returning both methods used."""
        ls, lmethod = unix_socket.listen(self.path, 4)
        try:
            self.assertTrue(os.path.exists(self.path), "socket not at its real path")
            c, cmethod = unix_socket.connect(self.path, timeout=5)
            c.sendall(b"hello\n")
            c.close()
            conn, _ = ls.accept()
            self.assertEqual(conn.recv(100), b"hello\n")
            conn.close()
        finally:
            ls.close()
            os.unlink(self.path)
        return lmethod, cmethod


class TestUnixSocket(DeepDir):
    def test_short_path_is_used_as_it_is(self):
        short = os.path.join(self.top, "s.sock")
        self.assertTrue(unix_socket.fits(short))
        ls, method = unix_socket.listen(short, 4)
        ls.close()
        self.assertEqual(method, "direct")

    def test_long_path_via_proc_fd(self):
        if not os.path.isdir("/proc/self/fd"):
            self.skipTest("no /proc")
        self.assertEqual(self.roundtrip(), ("/proc/self/fd", "/proc/self/fd"))

    def test_long_path_via_proc_fd_from_another_process(self):
        if not os.path.isdir("/proc/self/fd"):
            self.skipTest("no /proc")
        ls, _ = unix_socket.listen(self.path, 4)
        self.addCleanup(ls.close)
        pid = os.fork()
        if pid == 0:  # the child: like a task process, its own fds
            try:
                c, method = unix_socket.connect(self.path, timeout=5)
                c.sendall(method.encode() + b"\n")
                c.close()
            finally:
                os._exit(0)
        conn, _ = ls.accept()
        self.assertEqual(conn.recv(100), b"/proc/self/fd\n")
        conn.close()
        os.waitpid(pid, 0)

    def test_falls_back_to_chdir_without_proc(self):
        with mock.patch.object(unix_socket, "_PROC_FD", os.path.join(self.top, "no-proc")):
            self.assertEqual(self.roundtrip(), ("chdir", "chdir"))

    def test_falls_back_to_chdir_when_proc_fd_is_another_directory(self):
        # A /proc that resolves fds to something else: the check must catch it.
        fake = os.path.join(self.top, "fake-proc")
        os.makedirs(fake)
        for fd in range(256):
            os.symlink(self.top, os.path.join(fake, str(fd)))
        with mock.patch.object(unix_socket, "_PROC_FD", fake):
            self.assertEqual(self.roundtrip(), ("chdir", "chdir"))

    def test_error_names_every_attempt_when_all_fail(self):
        with mock.patch.object(unix_socket, "_PROC_FD", os.path.join(self.top, "no-proc")), \
                mock.patch.object(unix_socket, "_via_chdir",
                                  side_effect=unix_socket._Unusable(errno.EPERM, "chdir denied")):
            with self.assertRaises(OSError) as cm:
                unix_socket.listen(self.path, 4)
        msg = str(cm.exception)
        self.assertIn("107-byte limit", msg)
        self.assertIn("/proc/self/fd:", msg)
        self.assertIn("chdir denied", msg)
        self.assertFalse(os.path.exists(self.path))

    def test_nobody_listening_is_reported_as_such(self):
        with self.assertRaises(OSError) as cm:
            unix_socket.connect(self.path, timeout=5)
        self.assertIn(cm.exception.errno, unix_socket.NOT_LISTENING)


class TestUploaderLongPath(DeepDir):
    def make(self):
        return uploader.Uploader(self.path, "http://127.0.0.1:9", 1,
                                 skip_types={"all"})

    def test_uploader_receives_a_notify_on_a_long_path(self):
        up = self.make()
        up.start()
        self.addCleanup(up.stop, 5)
        seen = threading.Event()
        real_put = up._queue.put

        def put(item):
            real_put(item)
            if item is not uploader._SENTINEL and item[2] == "a/b.tar.zst":
                seen.set()
        up._queue.put = put
        uploader.notify(self.path, "sstate", "/nonexistent", "a/b.tar.zst")
        self.assertTrue(seen.wait(5), "notify never reached the uploader")

    def test_start_fails_loudly_when_no_way_works(self):
        d = mock.Mock()
        d.getVar.side_effect = lambda v, *_: {"YOCACHE_UPLOAD_SOCK": self.path,
                                          "YOCACHE_URL": "http://127.0.0.1:9"}.get(v)
        with mock.patch.object(unix_socket, "_PROC_FD", os.path.join(self.top, "no-proc")), \
                mock.patch.object(unix_socket, "_via_chdir",
                                  side_effect=unix_socket._Unusable(errno.EPERM, "chdir denied")), \
                mock.patch.object(uploader, "_warn") as warn:
            uploader.start(d)
        self.assertIn("NOTHING FROM THIS BUILD WILL BE UPLOADED", warn.call_args[0][0])
        self.assertIn("chdir denied", uploader.start_error())


if __name__ == "__main__":
    unittest.main()
