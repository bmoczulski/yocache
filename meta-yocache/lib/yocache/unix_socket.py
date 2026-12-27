"""Unix sockets at any path length, for the uploader's notify socket.

A unix socket's address is a path of at most 107 bytes (sun_path is 108,
with the NUL), checked against the string handed to bind()/connect(), not
against where the socket ends up. ${TMPDIR}/yocache-upload.sock easily goes
over that: bitbake-setup alone nests builds four levels deep
(<top>/bitbake-builds/<setup>/build/tmp). So a path that doesn't fit is
reached through a shorter name for the same directory, tried in this order:

  1. /proc/self/fd/<fd>/<name>, where <fd> is the directory, opened. The
     kernel resolves /proc/self/fd/<fd> straight to that open directory,
     without walking its long path again; no process-wide state changes, so
     it's safe in the cooker's threads. Linux with /proc mounted, which is
     checked each time, not assumed: /proc/self/fd/<fd> must be the very
     directory we opened.
  2. chdir into the directory, bind/connect the bare name, chdir back, as
     bitbake's own asyncrpc does for its hash-equivalence socket
     (lib/bb/asyncrpc/client.py, connect_unix). The working directory
     belongs to the whole process, and the GIL is released around
     bind()/connect(), so another thread can run with the borrowed one for
     that moment. Hence only a fallback.

If both fail, the error names each attempt and why it failed.
"""

import errno
import os
import socket
import stat
import threading

# sun_path is 108 bytes on Linux, including the terminating NUL.
MAX_PATH_BYTES = 107

# Where an open fd shows up as a path; a test can point it elsewhere to
# simulate a system without /proc.
_PROC_FD = "/proc/self/fd"

# Serialises our own chdir fallbacks (it can't keep anyone else's threads
# out, see the module docstring).
_chdir_lock = threading.Lock()

# connect() errors that mean "nobody is listening there", which a shorter
# name for the same path can't change: no fallback for these.
NOT_LISTENING = (errno.ENOENT, errno.ECONNREFUSED)


class _Unusable(OSError):
    """This way of naming the path doesn't work here; try the next."""


def fits(path):
    """True if path can be passed to bind()/connect() as it is."""
    return len(os.fsencode(path)) <= MAX_PATH_BYTES


def _open_dir(dirpath):
    flags = getattr(os, "O_PATH", os.O_RDONLY) | getattr(os, "O_DIRECTORY", 0)
    return os.open(dirpath, flags)


def _via_proc_fd(path, op):
    """Run op(sock, address) with address = /proc/self/fd/<fd>/<name>."""
    dirpath, name = os.path.split(path)
    fd = _open_dir(dirpath or ".")
    try:
        alias_dir = "%s/%d" % (_PROC_FD, fd)
        try:
            same = os.path.samestat(os.stat(alias_dir), os.fstat(fd))
        except OSError as exc:
            raise _Unusable(exc.errno, "%s is not usable: %s" % (alias_dir, exc.strerror))
        if not same:
            raise _Unusable(errno.ENOTDIR, "%s is not the directory it should be" % alias_dir)
        alias = "%s/%s" % (alias_dir, name)
        if not fits(alias):
            raise _Unusable(errno.ENAMETOOLONG, "socket name %r is too long" % name)
        return op(alias)
    finally:
        os.close(fd)


def _via_chdir(path, op):
    """Run op(name) from inside path's directory, then go back."""
    dirpath, name = os.path.split(path)
    if not fits(name):
        raise _Unusable(errno.ENAMETOOLONG, "socket name %r is too long" % name)
    with _chdir_lock:
        here = os.open(".", os.O_RDONLY)
        try:
            os.chdir(dirpath or ".")
            try:
                return op(name)
            finally:
                os.fchdir(here)
        finally:
            os.close(here)


def _resolve(path, attempt, final):
    """Call attempt(address) with path itself if it fits, else through each
    shorter name in turn. final(exc) says whether a failure is the answer
    (not worth another way of naming the same path). Returns
    (result, method)."""
    if fits(path):
        return attempt(path), "direct"
    failures = []
    for method, via in (("/proc/self/fd", _via_proc_fd), ("chdir", _via_chdir)):
        try:
            return via(path, attempt), method
        except OSError as exc:
            if final(exc) and not isinstance(exc, _Unusable):
                raise
            failures.append("%s: %s" % (method, exc))
    raise OSError(errno.ENAMETOOLONG, "unix socket path %s is %d bytes, over the %d-byte "
                  "limit, and no shorter name for it worked (%s)"
                  % (path, len(os.fsencode(path)), MAX_PATH_BYTES, "; ".join(failures)))


def listen(path, backlog):
    """A listening unix stream socket bound at path, whatever its length.

    Returns (sock, method): method is "direct", "/proc/self/fd" or "chdir",
    for the log. A bind through a shorter name is only taken as working
    once the socket really is at path."""
    def attempt(address):
        sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        try:
            sock.bind(address)
            if address != path and not _is_socket(path):
                raise OSError(errno.ENOENT, "bound %s, but no socket appeared at %s"
                              % (address, path))
            sock.listen(backlog)
        except BaseException:
            sock.close()
            if address != path:
                _unlink_if_socket(path)
            raise
        return sock

    return _resolve(path, attempt, final=lambda exc: exc.errno == errno.EADDRINUSE)


def connect(path, timeout=None):
    """A unix stream socket connected to path, whatever its length.

    Returns (sock, method), as listen() does. "Nobody listening" errors
    (ENOENT, ECONNREFUSED) are raised as they are, without trying the other
    ways: they'd only say the same."""
    def attempt(address):
        sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        try:
            if timeout is not None:
                sock.settimeout(timeout)
            sock.connect(address)
        except BaseException:
            sock.close()
            raise
        return sock

    return _resolve(path, attempt, final=lambda exc: exc.errno in NOT_LISTENING)


def _is_socket(path):
    try:
        return stat.S_ISSOCK(os.lstat(path).st_mode)
    except OSError:
        return False


def _unlink_if_socket(path):
    if _is_socket(path):
        try:
            os.unlink(path)
        except OSError:
            pass
