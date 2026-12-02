"""Disconnect one local chat client without touching its remote agent session.

The lifetime file lock plays the role of Java's ``FileChannel.tryLock()``. A
second terminal asks the lock owner to leave by creating a small request file
named with that owner's random token. We never send signals or trust a PID.
Each new client gets a new token, so an old request cannot stop a later client.

There are no API calls or credentials in this module. A client notices a quit
request while reading terminal input or waiting between requests. An HTTP call
already in progress can finish or reach its own timeout before the next check.
"""

from contextlib import contextmanager
import fcntl
import json
import math
import os
from pathlib import Path
import re
import select
import stat
import sys
import tempfile
import time
import uuid


POLL_SECONDS = 0.1
GATE_TIMEOUT = 1.0


class ClientControlError(Exception):
    """Explain a local lock or control-file problem without a traceback."""


class ClientDisconnected(Exception):
    """Tell the CLI that another terminal requested this client's departure."""


def _request_path(path, token):
    """Return the quit-request filename for exactly one client instance."""
    return path.with_name(path.name + '.quit-' + token)


@contextmanager
def _startup_gate(path):
    """Serialize brief startup and inspection operations, with a bounded wait.

    A new client first owns its lifetime lock and then writes its token. Without
    this small gate a simultaneous quit command could read an old token in that
    interval. Locking the existing parent directory avoids another state file.
    Nobody holds this gate while waiting for input, networking, or polling.
    """
    descriptor = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        deadline = time.monotonic() + GATE_TIMEOUT
        while True:
            try:
                fcntl.flock(descriptor, fcntl.LOCK_EX | fcntl.LOCK_NB)
                break
            except BlockingIOError:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise ClientControlError('The local chat control is busy starting. Please try again shortly.') from None
                time.sleep(min(0.01, remaining))
        yield
    finally:
        os.close(descriptor)


def _open_lock(path, create=False):
    """Open one regular lock file without following a replaced symbolic link."""
    flags = os.O_RDWR | os.O_NOFOLLOW
    if create:
        flags |= os.O_CREAT
    descriptor = os.open(path, flags, 0o600)
    try:
        if not stat.S_ISREG(os.fstat(descriptor).st_mode):
            raise ClientControlError('The local chat lock is not a regular file.')
        return os.fdopen(descriptor, 'r+', encoding='ascii')
    except BaseException:
        os.close(descriptor)
        raise


def _read_token(stream):
    """Read a small complete metadata record, accepting a safe token alphabet."""
    try:
        stream.seek(0)
        record = json.loads(stream.read(1024))
        token = record.get('token') if isinstance(record, dict) else None
    except (ValueError, UnicodeError):
        token = None
    if not isinstance(token, str) or not re.fullmatch(r'[0-9a-f]{32}', token):
        raise ClientControlError('The running client has no usable quit-control token. '
                                 'Use /quit or Ctrl-C in its own terminal.')
    return token


def request_quit(lock_path):
    """Ask the active local client to disconnect, without waiting for its exit.

    @param lock_path The selected session's local lock file.
    @return True if a request was written for a lock owner, False if no client
        owns the lock. Missing paths stay missing: this never starts a client.
    """
    path = Path(lock_path)
    try:
        with _startup_gate(path):
            with _open_lock(path) as stream:
                try:
                    fcntl.flock(stream.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
                except BlockingIOError:
                    token = _read_token(stream)
                else:
                    return False
                target = _request_path(path, token)
                descriptor, temporary = tempfile.mkstemp(prefix='.chat-quit-', dir=path.parent)
                try:
                    with os.fdopen(descriptor, 'w', encoding='ascii') as output:
                        os.fchmod(output.fileno(), 0o600)
                        output.write('disconnect\n')
                        output.flush()
                        os.fsync(output.fileno())
                    os.replace(temporary, target)
                finally:
                    Path(temporary).unlink(missing_ok=True)
                return True
    except FileNotFoundError:
        return False
    except OSError:
        raise ClientControlError('Cannot access the local chat control. Check its file permissions.') from None


class TerminalReader:
    """Keep terminal input continuous while the selected session changes.

    Share one reader between the startup prompt and every ClientControl in the
    process. A paste may contain a session selector, a switch command, and the
    next message together; retaining the same byte buffer preserves every line.
    """

    def __init__(self, input_stream=None, output_stream=None):
        """Remember streams and create an empty buffer without reading input."""
        self.input_stream = sys.stdin if input_stream is None else input_stream
        self.output_stream = sys.stdout if output_stream is None else output_stream
        self._buffer = bytearray()
        self._eof = False

    def read(self, prompt, check=None):
        """Read one line, optionally checking the active client's quit request.

        We read bytes ourselves because Python's text readline can prefetch
        pasted lines: select would then see an empty OS buffer even though the
        next line is hidden inside Python's buffer. Retaining our own bytes also
        keeps UTF-8 characters intact when one read ends inside a character.

        @param check Optional no-argument callback that raises when this read
            should stop. Startup passes none; an active client passes its check.
        """
        if check is not None:
            check()
        try:
            descriptor = self.input_stream.fileno()
        except (AttributeError, OSError, ValueError):
            raise ClientControlError('Interactive chat needs a terminal input stream.') from None
        self.output_stream.write(prompt)
        self.output_stream.flush()
        while True:
            if check is not None:
                check()
            end = self._buffer.find(b'\n')
            if end >= 0:
                raw = bytes(self._buffer[:end])
                del self._buffer[:end + 1]
                return self._decode(raw.rstrip(b'\r'))
            if self._eof:
                if self._buffer:
                    raw = bytes(self._buffer)
                    self._buffer.clear()
                    return self._decode(raw)
                raise EOFError()
            ready, _, _ = select.select([descriptor], [], [], POLL_SECONDS)
            if ready:
                if check is not None:
                    check()
                chunk = os.read(descriptor, 4096)
                if chunk:
                    self._buffer.extend(chunk)
                else:
                    self._eof = True

    def _decode(self, raw):
        """Decode one complete line using the terminal's configured encoding."""
        encoding = getattr(self.input_stream, 'encoding', None) or 'utf-8'
        return raw.decode(encoding, errors='replace')


class ClientControl:
    """Own one local chat connection and make its waits interruptible.

    Use ``with ClientControl(path) as control``, like Java try-with-resources.
    ``check`` raises ClientDisconnected after --quit targets this instance.
    ``read`` and ``wait`` call it periodically without background threads.
    """

    def __init__(self, path, input_stream=None, output_stream=None, reader=None):
        """Remember paths and use a shared reader when the caller supplies one.

        The original stream arguments remain useful for isolated callers and
        tests. A supplied reader owns its streams and survives session switches.
        Construction creates no files and consumes no terminal input.
        """
        self.path = Path(path)
        self.reader = TerminalReader(input_stream, output_stream) if reader is None else reader
        self.input_stream = self.reader.input_stream
        self.output_stream = self.reader.output_stream
        self.stream = None
        self.token = None
        self.stop_path = None

    def __enter__(self):
        """Acquire the lifetime lock and publish a new instance token atomically."""
        if self.stream is not None:
            raise ClientControlError('This chat control is already open.')
        try:
            self.path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
            with _startup_gate(self.path):
                self.stream = _open_lock(self.path, create=True)
                try:
                    fcntl.flock(self.stream.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
                except BlockingIOError:
                    raise ClientControlError('Another rejoin-agent client is already open for this session. '
                                             'Use --history or --status to inspect it, or --quit to disconnect it.') from None
                self.token = uuid.uuid4().hex
                self.stop_path = _request_path(self.path, self.token)
                self.stream.seek(0)
                self.stream.truncate()
                json.dump({'token': self.token}, self.stream)
                self.stream.write('\n')
                self.stream.flush()
                os.fsync(self.stream.fileno())
            return self
        except BaseException:
            # Python does not call __exit__ when __enter__ fails. Release here
            # so startup errors or Ctrl-C cannot leave a live lock behind.
            if self.stream is not None:
                self.stream.close()
                self.stream = None
            raise

    def __exit__(self, exception_type, exception, traceback):
        """Release the OS lock and remove only this instance's quit request."""
        try:
            if self.stop_path is not None:
                self.stop_path.unlink(missing_ok=True)
        finally:
            if self.stream is not None:
                self.stream.close()
                self.stream = None

    def check(self):
        """Raise a local-disconnect signal if --quit targeted this exact run."""
        if self.stream is None or self.stop_path is None:
            raise ClientControlError('The local chat control is not open.')
        if self.stop_path.exists():
            raise ClientDisconnected('Disconnected by a local --quit request. Remote agent work continues.')

    def wait(self, seconds):
        """Wait between polls while noticing quit requests within a short interval."""
        if not isinstance(seconds, (int, float)) or not math.isfinite(seconds) or seconds < 0:
            raise ClientControlError('The local wait interval must be a finite, nonnegative number.')
        deadline = time.monotonic() + seconds
        while True:
            self.check()
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                return
            time.sleep(min(POLL_SECONDS, remaining))

    def read(self, prompt):
        """Read through the shared buffer, checking this instance's quit token."""
        return self.reader.read(prompt, self.check)
