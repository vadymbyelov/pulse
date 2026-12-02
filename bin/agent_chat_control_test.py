"""Offline checks for safe local quit requests and interruptible terminal input.

Temporary directories and tiny child processes stand in for real clients. The
children never contact an API or read a credential; they only own a file lock
and wait, making the operating-system behavior directly observable.
"""

import fcntl
import io
import json
import os
from pathlib import Path
import select
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

from agent_chat_control import ClientControl, ClientControlError, ClientDisconnected, TerminalReader, request_quit


BIN = Path(__file__).resolve().parent
CHILD = '''
import sys
from pathlib import Path
from agent_chat_control import ClientControl, ClientDisconnected
with ClientControl(Path(sys.argv[1])) as control:
    print('ready', flush=True)
    try:
        if sys.argv[2] == 'read':
            control.read('')
        else:
            control.wait(60)
    except ClientDisconnected:
        print('disconnected', flush=True)
'''


class AgentChatControlTests(unittest.TestCase):
    """Exercise real file locks and terminal buffers without arbitrary sleeps."""

    def setUp(self):
        """Give each test an isolated directory, like a JUnit temporary folder."""
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        self.path = self.root / 'runtime' / 'sess_example.lock'

    def test_missing_quit_does_not_create_files(self):
        """A stop request for an absent client must leave no runtime directory."""
        self.assertFalse(request_quit(self.path))
        self.assertFalse(self.path.parent.exists())

    def test_stale_lock_is_not_a_running_client(self):
        """The kernel lock, rather than leftover metadata, establishes liveness."""
        self.path.parent.mkdir()
        self.path.write_text('old metadata', encoding='ascii')
        self.assertFalse(request_quit(self.path))
        self.assertEqual(self.path.read_text(encoding='ascii'), 'old metadata')
        self.assertEqual(list(self.path.parent.iterdir()), [self.path])

    def test_request_targets_owner_and_is_private(self):
        """Only a token-specific request makes the active owner disconnect."""
        with ClientControl(self.path) as control:
            control.check()
            self.assertTrue(request_quit(self.path))
            self.assertEqual(control.stop_path.stat().st_mode & 0o777, 0o600)
            self.assertEqual(self.path.stat().st_mode & 0o777, 0o600)
            with self.assertRaises(ClientDisconnected):
                control.check()
        self.assertFalse(control.stop_path.exists())
        self.assertFalse(request_quit(self.path))

    def test_duplicate_client_cannot_change_live_metadata(self):
        """A second launch must neither own the lock nor replace the first token."""
        with ClientControl(self.path) as first:
            record = self.path.read_text(encoding='ascii')
            with self.assertRaisesRegex(ClientControlError, 'already open'):
                with ClientControl(self.path):
                    self.fail('Second client acquired a live lock')
            self.assertEqual(self.path.read_text(encoding='ascii'), record)
            first.check()
        with ClientControl(self.path) as replacement:
            replacement.check()

    def test_old_request_cannot_stop_replacement_client(self):
        """A delayed request from a previous run cannot affect its successor."""
        with ClientControl(self.path) as old:
            old_request = old.stop_path
            old_token = old.token
        old_request.write_text('delayed', encoding='ascii')
        with ClientControl(self.path) as new:
            self.assertNotEqual(old_token, new.token)
            new.check()
            self.assertTrue(request_quit(self.path))
            with self.assertRaises(ClientDisconnected):
                new.check()
        self.assertTrue(old_request.exists())

    def test_invalid_busy_metadata_does_not_guess_a_target(self):
        """An older client with incompatible metadata needs a manual disconnect."""
        self.path.parent.mkdir()
        with self.path.open('w+') as holder:
            holder.write('{"token":"../../unrelated"}')
            holder.flush()
            fcntl.flock(holder.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
            with self.assertRaisesRegex(ClientControlError, 'no usable'):
                request_quit(self.path)
        self.assertEqual(list(self.path.parent.iterdir()), [self.path])

    def test_symlink_lock_is_refused(self):
        """A replaced lock must not modify an unrelated file through a link."""
        self.path.parent.mkdir()
        target = self.root / 'unrelated'
        target.write_text('keep me', encoding='ascii')
        self.path.symlink_to(target)
        with self.assertRaises(ClientControlError):
            request_quit(self.path)
        self.assertEqual(target.read_text(encoding='ascii'), 'keep me')

    def test_pasted_lines_unicode_and_final_eof_are_preserved(self):
        """Multiple already-buffered lines remain readable without another fd event."""
        reader, writer = os.pipe()
        os.write(writer, 'Hello\nПривет\nlast line'.encode('utf-8'))
        os.close(writer)
        with os.fdopen(reader, 'r', encoding='utf-8') as input_stream:
            output = io.StringIO()
            with ClientControl(self.path, input_stream, output) as control:
                self.assertEqual(control.read('> '), 'Hello')
                self.assertEqual(control.read('> '), 'Привет')
                self.assertEqual(control.read('> '), 'last line')
                with self.assertRaises(EOFError):
                    control.read('> ')
            self.assertEqual(output.getvalue(), '> > > > ')

    def test_quit_is_checked_before_buffered_input(self):
        """A queued pasted message must not be sent after a quit request arrives."""
        reader, writer = os.pipe()
        os.write(writer, b'first\nsecond\n')
        os.close(writer)
        with os.fdopen(reader, 'r', encoding='utf-8') as input_stream:
            with ClientControl(self.path, input_stream, io.StringIO()) as control:
                self.assertEqual(control.read(''), 'first')
                request_quit(self.path)
                with self.assertRaises(ClientDisconnected):
                    control.read('')

    def test_shared_reader_preserves_startup_and_session_switch_input(self):
        """One paste stays intact across startup and two different client locks."""
        reader_fd, writer = os.pipe()
        os.write(writer, 'sess_first\n/session sess_other\nПривет\n/quit\n'.encode('utf-8'))
        os.close(writer)
        with os.fdopen(reader_fd, 'r', encoding='utf-8') as input_stream:
            reader = TerminalReader(input_stream, io.StringIO())
            self.assertEqual(reader.read('Session: '), 'sess_first')
            with ClientControl(self.path, reader=reader) as first:
                self.assertEqual(first.read('You: '), '/session sess_other')
            other_path = self.path.with_name('sess_other.lock')
            with ClientControl(other_path, reader=reader) as second:
                self.assertEqual(second.read('You: '), 'Привет')
                self.assertEqual(second.read('You: '), '/quit')
                with self.assertRaises(EOFError):
                    second.read('You: ')
            with self.assertRaises(EOFError):
                reader.read('Again: ')

    def test_wait_checks_quit_before_sleeping(self):
        """An already-received request should return without even one timer delay."""
        with ClientControl(self.path) as control:
            request_quit(self.path)
            with patch('agent_chat_control.time.sleep') as sleep:
                with self.assertRaises(ClientDisconnected):
                    control.wait(10)
            sleep.assert_not_called()

    def test_directory_gate_wait_is_bounded(self):
        """A stuck startup gate must produce a useful error instead of hanging."""
        self.path.parent.mkdir()
        descriptor = os.open(self.path.parent, os.O_RDONLY | os.O_DIRECTORY)
        try:
            fcntl.flock(descriptor, fcntl.LOCK_EX | fcntl.LOCK_NB)
            with patch('agent_chat_control.GATE_TIMEOUT', 0):
                with self.assertRaisesRegex(ClientControlError, 'busy starting'):
                    request_quit(self.path)
        finally:
            os.close(descriptor)

    def finish_child(self, child):
        """Clean up a harmless test helper even if an assertion fails."""
        if child.stdin is not None and not child.stdin.closed:
            child.stdin.close()
        if child.poll() is None:
            try:
                child.wait(timeout=3)
            except subprocess.TimeoutExpired:
                child.kill()
                child.wait(timeout=3)
        for stream in (child.stdout, child.stderr):
            if stream is not None:
                stream.close()

    def test_quit_interrupts_another_process_read_and_wait(self):
        """The real terminal reader and wait loop both notice a cross-process quit."""
        for mode in ('read', 'wait'):
            with self.subTest(mode=mode):
                child = subprocess.Popen([sys.executable, '-B', '-c', CHILD, str(self.path), mode],
                                         cwd=str(BIN), stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                         stderr=subprocess.PIPE, text=True)
                self.addCleanup(self.finish_child, child)
                ready, _, _ = select.select([child.stdout], [], [], 5)
                self.assertTrue(ready, 'Child did not become ready')
                self.assertEqual(child.stdout.readline().strip(), 'ready')
                self.assertTrue(request_quit(self.path))
                child.wait(timeout=5)
                self.assertEqual(child.returncode, 0)
                self.assertEqual(child.stdout.read().strip(), 'disconnected')
                self.assertEqual(child.stderr.read(), '')
                self.assertFalse(request_quit(self.path))


if __name__ == '__main__':
    unittest.main()
