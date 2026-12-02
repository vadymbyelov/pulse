"""Offline checks for choosing and switching agent conversations safely.

All session IDs, API responses, and credentials here are invented. Temporary
directories stand in for the private runtime folder, and the fake terminal
supplies commands without waiting for keyboard input or contacting OpenAI.
"""

from contextlib import contextmanager, redirect_stderr, redirect_stdout
import io
from pathlib import Path
import sys
import tempfile
import time
import unittest
from unittest.mock import patch
import uuid

from agent_session_api import APIError

LOCAL = Path(__file__).resolve().parents[1] / '.local'
if not (LOCAL / 'rejoin_agent.py').is_file():
    raise unittest.SkipTest('The private rejoin client is not installed.')
sys.path.insert(0, str(LOCAL))
import rejoin_agent as rejoin


FIRST = 'sess_first'
SECOND = 'sess_second'


class SessionStub:
    """Provide a separate in-memory conversation for each selected session."""

    def __init__(self, session_id):
        """Start with an idle session, saved greeting, and no submitted input."""
        self.session_id = session_id
        self.calls = []
        self.sent = []
        self.status_value = 'idle'
        self.fail_session = None
        self.saved = [self.message('hello', 'assistant', 'Hello from ' + session_id)]
        self.saved_turns = []
        self.on_send = None

    def message(self, identity, role, text):
        """Build one documented text message in this fake session."""
        return {'id': self.session_id + identity, 'type': 'message', 'role': role,
                'status': 'completed', 'turn_id': 'turn_reply',
                'content': [{'type': 'input_text' if role == 'user' else 'output_text',
                             'text': text}]}

    def session(self):
        """Return current state, or simulate failure to access a target session."""
        self.calls.append('session')
        if self.fail_session:
            raise self.fail_session
        return {'id': self.session_id, 'status': self.status_value,
                'environment': {'status': 'connected'}, 'required_actions': []}

    def items(self):
        """Read saved messages without changing either conversation."""
        self.calls.append('items')
        return list(self.saved)

    def turns(self):
        """Read the root turn outcomes independently of session state."""
        self.calls.append('turns')
        return list(self.saved_turns)

    def send_message(self, text, submission_key):
        """Complete an invented reply immediately so tests never need to poll."""
        self.calls.append('send')
        self.sent.append((text, submission_key))
        if self.on_send:
            self.on_send()
        self.saved.extend([self.message('input', 'user', text),
                           self.message('reply', 'assistant', 'Done in ' + self.session_id)])
        self.saved_turns = [{'id': 'turn_reply', 'status': 'completed', 'subagent_id': None}]


class SessionSelectionTests(unittest.TestCase):
    """Exercise argument selection, read-only views, switching, and local quit."""

    def setUp(self):
        """Create isolated state and one independent stub per conversation."""
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.directory = Path(temporary.name)
        self.apis = {FIRST: SessionStub(FIRST), SECOND: SessionStub(SECOND)}
        self.output = []

    def chat(self, session_id):
        """Build a view whose factory cannot accidentally reuse another API object."""
        return rejoin.Chat(self.apis[session_id], session_id,
                           rejoin.Outbox(self.directory / (session_id + '.pending.json'), session_id),
                           output=self.output.append, session_factory=self.chat)

    def read_commands(self, commands):
        """Turn a finite command list into an input function with normal EOF behavior."""
        remaining = iter(commands)

        def read(prompt):
            """Read one scripted command, raising EOF when the fake terminal closes."""
            try:
                return next(remaining)
            except StopIteration:
                raise EOFError from None

        return read

    def selection(self, argv, commands=()):
        """Resolve arguments with an injectable prompt, never touching credentials."""
        parser = rejoin.build_parser()
        return rejoin.select_start_session(parser.parse_args(argv), parser,
                                           read=self.read_commands(commands))

    def test_positional_and_flag_ids_work_for_every_action(self):
        """The same session selector should work consistently across CLI phases."""
        for action in ('--status', '--history', '--watch', '--quit'):
            for argv in ([FIRST, action], [action, FIRST], [action, '--session', FIRST],
                         ['-s', FIRST, action]):
                with self.subTest(argv=argv):
                    self.assertEqual(self.selection(argv), FIRST)

    def test_identical_repeated_selectors_are_allowed(self):
        """Repeating one unambiguous session ID should not change its meaning."""
        self.assertEqual(self.selection([FIRST, '--session', FIRST]), FIRST)

    def test_conflicting_selectors_fail_before_credentials_or_files(self):
        """Reject ambiguity rather than silently selecting one conversation."""
        with patch.object(rejoin, 'ROOT', self.directory), \
             patch.object(rejoin, 'load_credentials') as credentials, \
             patch.object(rejoin, 'SessionAPI') as api, redirect_stderr(io.StringIO()):
            with self.assertRaises(SystemExit) as error:
                rejoin.main([FIRST, '--session', SECOND, '--status'])
        self.assertEqual(error.exception.code, 2)
        credentials.assert_not_called()
        api.assert_not_called()
        self.assertEqual(list(self.directory.iterdir()), [])

    def test_invalid_ids_fail_before_credentials_or_local_paths(self):
        """An ID cannot become a path traversal, URL suffix, or credential lookup."""
        for invalid in ('../outside', 'sess_../../outside', 'not-a-session'):
            with self.subTest(invalid=invalid), \
                 patch.object(rejoin, 'ROOT', self.directory), \
                 patch.object(rejoin, 'load_credentials') as credentials, \
                 patch.object(rejoin, 'SessionAPI') as api, redirect_stderr(io.StringIO()):
                with self.assertRaises(SystemExit):
                    rejoin.main(['--quit', invalid])
                credentials.assert_not_called()
                api.assert_not_called()
        self.assertEqual(list(self.directory.iterdir()), [])

    def test_startup_blank_uses_default_and_explicit_id_skips_prompt(self):
        """Pressing Return keeps Taurus; an explicit ID needs no extra question."""
        with patch.object(rejoin.sys.stdin, 'isatty', return_value=True):
            self.assertEqual(self.selection([], ['']), rejoin.DEFAULT_SESSION)
            self.assertEqual(self.selection([SECOND]), SECOND)

    def test_startup_invalid_input_can_be_corrected(self):
        """A mistyped ID should show guidance and prompt again before connecting."""
        with patch.object(rejoin.sys.stdin, 'isatty', return_value=True), redirect_stdout(io.StringIO()):
            self.assertEqual(self.selection([], ['../bad', SECOND]), SECOND)

    def test_startup_quit_uses_no_credentials_or_network(self):
        """Leaving the selection prompt must remain a purely local operation."""
        with patch.object(rejoin.sys.stdin, 'isatty', return_value=True), \
             patch.object(rejoin.TerminalReader, 'read', return_value='/quit') as read, \
             patch.object(rejoin, 'load_credentials') as credentials, \
             patch.object(rejoin, 'SessionAPI') as api:
            self.assertEqual(rejoin.main([]), 0)
        credentials.assert_not_called()
        api.assert_not_called()
        read.assert_called_once()

    def test_history_and_status_for_other_session_leave_current_target_unchanged(self):
        """Inspecting another conversation must not redirect the next typed message."""
        chat = self.chat(FIRST)
        original_outbox = chat.outbox
        self.assertEqual(chat.interact(self.read_commands([
            '/history ' + SECOND, '/status ' + SECOND, 'Continue here', '/quit'])), 0)
        self.assertIs(chat.api, self.apis[FIRST])
        self.assertIs(chat.outbox, original_outbox)
        self.assertEqual([text for text, key in self.apis[FIRST].sent], ['Continue here'])
        self.assertEqual(self.apis[SECOND].sent, [])
        self.assertIn('Hello from ' + SECOND, '\n'.join(self.output))

    def test_same_session_commands_need_no_factory(self):
        """The current ID is explicit but behaves like bare /history and /status."""
        chat = self.chat(FIRST)
        chat.session_factory = None
        self.assertEqual(chat.interact(self.read_commands([
            '/history ' + FIRST, '/status ' + FIRST, '/quit ' + FIRST])), 0)
        self.assertIn('Hello from ' + FIRST, '\n'.join(self.output))
        self.assertEqual(self.apis[FIRST].sent, [])

    def test_invalid_interactive_id_does_not_change_or_submit(self):
        """Bad command arguments should remain local validation errors."""
        chat = self.chat(FIRST)
        self.assertEqual(chat.interact(self.read_commands([
            '/history ../bad', '/status ../bad', '/session ../bad', '/quit ../bad', '/quit'])), 0)
        self.assertIs(chat.api, self.apis[FIRST])
        self.assertEqual(self.apis[FIRST].calls, [])
        self.assertEqual(self.apis[SECOND].calls, [])

    def test_switch_failure_keeps_original_chat_available(self):
        """A forbidden destination must not strand the already working conversation."""
        self.apis[SECOND].fail_session = APIError('Forbidden', status=403)
        chat = self.chat(FIRST)
        self.assertEqual(chat.interact(self.read_commands([
            '/session ' + SECOND, 'Still here', '/quit'])), 0)
        self.assertEqual([text for text, key in self.apis[FIRST].sent], ['Still here'])
        self.assertIn('Forbidden', '\n'.join(self.output))

    def test_quit_other_client_targets_only_its_lock(self):
        """Request another local client's exit while keeping this chat usable."""
        chat = self.chat(FIRST)
        with patch.object(rejoin, 'ROOT', self.directory), \
             patch.object(rejoin, 'request_quit', return_value=True) as quit_request:
            self.assertEqual(chat.interact(self.read_commands([
                '/quit ' + SECOND, '/status', '/quit'])), 0)
        quit_request.assert_called_once_with(
            self.directory / '.local' / 'agent-chat' / (SECOND + '.lock'))
        self.assertIn('session', self.apis[FIRST].calls)
        self.assertEqual(self.apis[SECOND].calls, [])

    def test_quit_absent_client_is_local_and_creates_no_files(self):
        """Local quit should work without a key, network, or preexisting state."""
        with patch.object(rejoin, 'ROOT', self.directory), \
             patch.object(rejoin, 'load_credentials') as credentials, \
             patch.object(rejoin, 'SessionAPI') as api, redirect_stdout(io.StringIO()):
            self.assertEqual(rejoin.main(['--quit', SECOND]), 0)
        credentials.assert_not_called()
        api.assert_not_called()
        self.assertEqual(list(self.directory.iterdir()), [])

    def test_cli_inspection_passes_selected_id_without_state_files(self):
        """Both one-shot reads must reach the explicit ID rather than Taurus."""
        for option in ('--history', '--status'):
            with self.subTest(option=option), \
                 patch.object(rejoin, 'ROOT', self.directory), \
                 patch.object(rejoin, 'load_credentials', return_value=('invented-key-for-test', 'test')), \
                 patch.object(rejoin, 'SessionAPI', return_value=self.apis[SECOND]) as api, \
                 redirect_stdout(io.StringIO()):
                self.assertEqual(rejoin.main([option, SECOND]), 0)
            self.assertEqual(api.call_args.args[1], SECOND)
            self.assertFalse((self.directory / '.local').exists())
        self.assertEqual(self.apis[SECOND].sent, [])

    def test_main_switch_preserves_old_pending_and_sends_only_to_new_session(self):
        """Move between local locks while keeping each conversation's receipt separate."""
        active_locks = set()
        commands = self.read_commands(['/session ' + SECOND, 'New-session question', '/quit'])
        first_receipt = self.directory / '.local' / 'agent-chat' / (FIRST + '.pending.json')
        pending = {'session_id': FIRST, 'text': 'Earlier first-session question', 'accepted': True,
                   'submission_key': str(uuid.uuid4()), 'created_at': time.time(), 'baseline_items': []}
        rejoin.Outbox(first_receipt, FIRST).save(pending)
        self.apis[FIRST].status_value = 'requires_action'

        class ControlStub:
            """Expose interruptible terminal methods without OS or clock delays."""

            def check(self):
                """Keep this invented client connected until its scripted /quit."""

            def wait(self, seconds):
                """Fail if the immediate-completion fixture unexpectedly needs polling."""
                raise AssertionError('This fixture should not wait')

            def read(self, prompt):
                """Share the user's command stream across the session transition."""
                return commands(prompt)

        @contextmanager
        def lock(path, reader=None):
            """Track ownership so a send cannot happen under another session's lock."""
            name = path.stem
            if name in active_locks:
                raise rejoin.ChatError('Duplicate writer')
            if name == SECOND:
                self.assertIn(FIRST, active_locks, 'Acquire the destination before releasing the original lock')
            active_locks.add(name)
            try:
                yield ControlStub()
            finally:
                active_locks.remove(name)

        def verify_target_lock():
            """Assert that the final prompt is protected only by its selected session."""
            self.assertEqual(active_locks, {SECOND})

        self.apis[SECOND].on_send = verify_target_lock
        with patch.object(rejoin, 'ROOT', self.directory), \
             patch.object(rejoin, 'load_credentials', return_value=('invented-key-for-test', 'test')), \
             patch.object(rejoin, 'SessionAPI', side_effect=lambda key, identity, **kwargs: self.apis[identity]), \
             patch.object(rejoin, 'session_lock', side_effect=lock), \
             patch.object(rejoin.sys.stdin, 'isatty', return_value=True), redirect_stdout(io.StringIO()):
            self.assertEqual(rejoin.main([FIRST]), 0)
        self.assertEqual(active_locks, set())
        self.assertEqual(rejoin.Outbox(first_receipt, FIRST).load(), pending)
        self.assertFalse((first_receipt.parent / (SECOND + '.pending.json')).exists())
        self.assertEqual(self.apis[FIRST].sent, [])
        self.assertEqual([text for text, key in self.apis[SECOND].sent], ['New-session question'])

    def test_busy_destination_leaves_first_session_connected(self):
        """A second local writer should not make a failed switch drop the original chat."""
        commands = self.read_commands(['/session ' + SECOND, 'Stay in the first chat', '/quit'])
        with patch.object(rejoin, 'ROOT', self.directory), \
             patch.object(rejoin, 'load_credentials', return_value=('invented-key-for-test', 'test')), \
             patch.object(rejoin, 'SessionAPI', side_effect=lambda key, identity, **kwargs: self.apis[identity]), \
             patch.object(rejoin.ClientControl, 'read', side_effect=commands), \
             patch.object(rejoin.sys.stdin, 'isatty', return_value=True), \
             rejoin.session_lock(rejoin.runtime_path(SECOND, '.lock')), redirect_stdout(io.StringIO()):
            self.assertEqual(rejoin.main([FIRST]), 0)
        self.assertEqual([text for text, key in self.apis[FIRST].sent], ['Stay in the first chat'])
        self.assertEqual(self.apis[SECOND].sent, [])


if __name__ == '__main__':
    unittest.main()
