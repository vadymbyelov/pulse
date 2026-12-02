"""Offline checks for reconnecting without losing or duplicating user input.

These tests use invented session records and temporary directories. They never
load the real launcher, contact OpenAI, or send an actual agent message. The
fake clock advances only when the client asks to sleep, like a controllable
JUnit clock, so the suite does not wait for real-time polling intervals.
"""

from contextlib import redirect_stderr, redirect_stdout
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


SESSION = 'sess_offlinetest'


def message(identity, role, text, turn='turn1', status='completed'):
    """Build the documented visible-message shape with entirely invented data."""
    if not turn.startswith('turn_'):
        turn = 'turn_' + turn
    return {'id': identity, 'type': 'message', 'role': role, 'turn_id': turn,
            'status': status, 'content': [{'type': 'input_text' if role == 'user'
                                         else 'output_text', 'text': text}]}


def turn(identity, status, subagent_id=None):
    """Build a root or delegated turn whose outcome the client must distinguish."""
    if not identity.startswith('turn_'):
        identity = 'turn_' + identity
    return {'id': identity, 'status': status, 'subagent_id': subagent_id}


class FakeAPI:
    """Provide persisted snapshots and record every attempted message submission."""

    def __init__(self, states=None):
        """Keep the last snapshot available until the fake clock advances it."""
        self.states = states or [{}]
        self.index = 0
        self.sent = []
        self.calls = []
        self.on_send = None
        self.elapsed = 0

    def current(self):
        """Return the active scripted snapshot without modifying it."""
        return self.states[self.index]

    def session(self):
        """Read current status without doing any remote work."""
        self.calls.append('session')
        result = {'id': SESSION, 'status': self.current().get('status', 'idle'),
                  'environment': {'status': 'connected'}}
        result.update(self.current().get('session_extra', {}))
        return result

    def items(self):
        """Read the current durable history rather than fabricated live events."""
        self.calls.append('items')
        return self.current().get('items', [])

    def turns(self):
        """Read outcomes independently of idle or active session status."""
        self.calls.append('turns')
        return self.current().get('turns', [])

    def send_message(self, text, key):
        """Record a send and optionally simulate receipt, failure, or interruption."""
        self.calls.append('send')
        self.sent.append((text, key))
        if self.on_send:
            self.on_send(text, key)

    def sleep(self, duration):
        """Advance snapshots and virtual time; never sleep on the wall clock."""
        self.elapsed += duration
        self.index = min(self.index + 1, len(self.states) - 1)

    def clock(self):
        """Expose the fake monotonic clock used by waiting and timeout checks."""
        return self.elapsed


class RejoinChatTests(unittest.TestCase):
    """Protect the recovery and side-effect boundaries of terminal chat."""

    def setUp(self):
        """Give each test a private outbox and captured display."""
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.directory = Path(directory.name)
        self.outbox = rejoin.Outbox(self.directory / 'private' / 'pending.json', SESSION)
        self.output = []

    def chat(self, api=None, **kwargs):
        """Construct a client using fake transport, output, and time."""
        api = api or FakeAPI()
        return rejoin.Chat(api, SESSION, self.outbox, output=self.output.append,
                           sleep=api.sleep, clock=api.clock, **kwargs)

    def pending(self, text='Continue please', accepted=True, baseline=None):
        """Persist an invented receipt in the same format as a real submission."""
        value = {'session_id': SESSION, 'text': text, 'accepted': accepted,
                 'submission_key': str(uuid.uuid4()), 'created_at': time.time(),
                 'baseline_items': baseline or []}
        self.outbox.save(value)
        return value

    def test_history_shows_messages_without_tool_arguments(self):
        """Only user-facing messages should enter the terminal transcript."""
        chat = self.chat()
        items = [message('m1', 'user', 'Question'), message('m2', 'assistant', 'Answer'),
                 {'id': 'tool', 'type': 'function_call', 'arguments': 'PRIVATE_TOOL_INPUT'}]
        chat.render(items)
        chat.render(items)
        shown = '\n'.join(self.output)
        self.assertIn('You:\nQuestion', shown)
        self.assertIn('Agent:\nAnswer', shown)
        self.assertNotIn('PRIVATE_TOOL_INPUT', shown)
        self.assertEqual(shown.count('Answer'), 1)

    def test_in_progress_message_is_revisited_when_completed(self):
        """Seeing an early incomplete item must not suppress its finished reply."""
        chat = self.chat()
        chat.render([message('m1', 'assistant', 'Par', status='in_progress')])
        self.assertEqual(self.output, [])
        chat.render([message('m1', 'assistant', 'Part complete')])
        self.assertIn('Part complete', '\n'.join(self.output))

    def test_correlates_only_new_matching_user_message(self):
        """Old repeated input and assistant echoes must not select a wrong turn."""
        pending = self.pending(baseline=['old'])
        items = [message('old', 'user', pending['text'], 'previous'),
                 message('echo', 'assistant', pending['text'], 'unrelated'),
                 message('new', 'user', pending['text'], 'correct')]
        self.assertEqual(self.chat().correlate(pending, items), 'turn_correct')
        self.assertEqual(self.outbox.load()['turn_id'], 'turn_correct')

    def test_identical_new_inputs_on_two_turns_are_ambiguous(self):
        """A simultaneous browser submission must not be guessed away."""
        pending = self.pending()
        items = [message('m1', 'user', pending['text'], 'one'),
                 message('m2', 'user', pending['text'], 'two')]
        with self.assertRaisesRegex(rejoin.ChatError, 'More than one'):
            self.chat().correlate(pending, items)
        self.assertIsNotNone(self.outbox.load())

    def test_idle_before_persistence_and_other_turns_are_not_completion(self):
        """Follow our input through a lagging idle snapshot and delegated completion."""
        pending = self.pending()
        own_input = message('mine', 'user', pending['text'], 'own')
        api = FakeAPI([
            {'status': 'idle', 'turns': [turn('old', 'completed')]},
            {'status': 'in_progress', 'items': [own_input],
             'turns': [turn('other', 'completed'), turn('child', 'completed', 'sub1'),
                       turn('own', 'in_progress')]},
            {'status': 'idle', 'items': [own_input, message('reply', 'assistant', 'Finished', 'own')],
             'turns': [turn('own', 'completed')]},
        ])
        self.assertEqual(self.chat(api).follow(pending), 0)
        self.assertEqual(api.elapsed, 4)
        self.assertIn('Finished', '\n'.join(self.output))
        self.assertIsNone(self.outbox.load())
        self.assertEqual(api.sent, [])

    def test_failure_and_cancellation_have_nonzero_outcomes(self):
        """An idle session with failed or cancelled work is not reported successful."""
        for status in ('failed', 'cancelled'):
            with self.subTest(status=status):
                pending = self.pending()
                api = FakeAPI([{'items': [message('m1', 'user', pending['text'], 'own')],
                                'turns': [turn('own', status)]}])
                self.assertEqual(self.chat(api).follow(pending), 1)
                self.assertIsNone(self.outbox.load())
                self.assertIn('Turn ' + status, '\n'.join(self.output))

    def test_required_action_is_reported_without_approval_or_resubmission(self):
        """A terminal observer must leave external tool and approval decisions alone."""
        pending = self.pending()
        api = FakeAPI([{'status': 'requires_action', 'session_extra': {
            'required_actions': [{'type': 'computer_use_approval_request',
                                  'arguments': 'HIDDEN_ACTION_ARGUMENTS'}]}}])
        self.assertEqual(self.chat(api).follow(pending), 2)
        self.assertIn('computer_use_approval_request', '\n'.join(self.output))
        self.assertNotIn('HIDDEN_ACTION_ARGUMENTS', '\n'.join(self.output))
        self.assertEqual(api.sent, [])
        self.assertIsNotNone(self.outbox.load())

    def test_receipt_is_private_and_durable_before_post(self):
        """Even an immediate disconnect after sending must leave a retry identity."""
        api = FakeAPI()

        def fail_after_receipt(text, key):
            """Inspect the already-saved receipt at the fake network boundary."""
            saved = self.outbox.load()
            self.assertEqual(saved['text'], text)
            self.assertEqual(saved['submission_key'], key)
            self.assertFalse(saved['accepted'])
            self.assertEqual(self.outbox.path.stat().st_mode & 0o777, 0o600)
            raise APIError('Connection lost')

        api.on_send = fail_after_receipt
        with self.assertRaises(APIError):
            self.chat(api).send('A new message')
        self.assertIsNotNone(self.outbox.load())
        self.assertEqual(len(api.sent), 1)

    def test_uncertain_retry_reuses_exact_message_and_submission_key(self):
        """Explicit retry after an unknown network outcome must not become a new request."""
        api = FakeAPI()
        chat = self.chat(api)
        api.on_send = lambda text, key: (_ for _ in ()).throw(APIError('Connection lost'))
        with self.assertRaises(APIError):
            chat.send('Please continue')
        original = api.sent[0]

        def accept(text, key):
            """Make the persisted input and completed output visible after retry."""
            api.states = [{'items': [message('m1', 'user', text, 'own'),
                                     message('m2', 'assistant', 'Done', 'own')],
                           'turns': [turn('own', 'completed')]}]

        api.on_send = accept
        self.assertEqual(chat.retry(), 0)
        self.assertEqual(api.sent, [original, original])
        self.assertIsNone(self.outbox.load())

    def test_accepted_pending_is_watched_without_resending(self):
        """A saved 202 receipt is followed even before its input becomes visible."""
        pending = self.pending()
        api = FakeAPI([{}, {'items': [message('m1', 'user', pending['text'], 'own')],
                           'turns': [turn('own', 'completed')]}])
        self.assertEqual(self.chat(api).retry(), 0)
        self.assertEqual(api.sent, [])

    def test_old_uncertain_submission_is_not_retried(self):
        """Do not assume a duplicate-prevention key remains valid indefinitely."""
        pending = self.pending(accepted=False)
        pending['created_at'] = time.time() - 7200
        self.outbox.save(pending)
        api = FakeAPI()
        with self.assertRaisesRegex(rejoin.ChatError, 'over an hour'):
            self.chat(api).retry()
        self.assertEqual(api.sent, [])

    def test_pending_submission_blocks_new_message(self):
        """The user cannot accidentally replace an uncertain message's receipt."""
        self.pending()
        api = FakeAPI()
        with self.assertRaisesRegex(rejoin.ChatError, 'previous message'):
            self.chat(api).send('Another message')
        self.assertEqual(api.sent, [])

    def test_clear_http_rejection_releases_pending_receipt(self):
        """A known rejected request should not permanently block the next input."""
        api = FakeAPI()
        api.on_send = lambda text, key: (_ for _ in ()).throw(APIError('Forbidden', status=403))
        with self.assertRaises(APIError):
            self.chat(api).send('Message')
        self.assertIsNone(self.outbox.load())

    def test_keyboard_interrupt_keeps_pending_and_remote_work(self):
        """Detaching in the uncertain send window must preserve the pending identity."""
        api = FakeAPI()
        api.on_send = lambda text, key: (_ for _ in ()).throw(KeyboardInterrupt())
        with self.assertRaises(KeyboardInterrupt):
            self.chat(api).send('Still working')
        self.assertIsNotNone(self.outbox.load())
        self.assertEqual(api.calls.count('send'), 1)
        self.assertNotIn('cancel', api.calls)

    def test_quit_does_not_send_or_cancel(self):
        """A plain /quit closes only the local interactive loop."""
        api = FakeAPI()
        self.assertEqual(self.chat(api).interact(read=lambda prompt: '/quit'), 0)
        self.assertEqual(api.calls, [])

    def test_duplicate_local_writer_is_rejected_and_lock_is_reusable(self):
        """Two independent file descriptors must not concurrently own the outbox."""
        path = self.directory / 'lock'
        with rejoin.session_lock(path):
            with self.assertRaisesRegex(rejoin.ChatError, 'already open'):
                with rejoin.session_lock(path):
                    self.fail('Second writer unexpectedly acquired the lock')
        with rejoin.session_lock(path):
            pass

    def test_outbox_does_not_follow_symlink(self):
        """A replaced receipt must not read an unrelated local file."""
        self.outbox.path.parent.mkdir(parents=True)
        target = self.directory / 'unrelated'
        target.write_text('{}', encoding='utf-8')
        self.outbox.path.symlink_to(target)
        with self.assertRaises(rejoin.ChatError):
            self.outbox.load()
        self.assertEqual(target.read_text(encoding='utf-8'), '{}')

    def test_status_and_history_are_read_only_without_runtime_files(self):
        """CLI inspection must not create a receipt, lock, or submit any message."""
        for option in ('--status', '--history'):
            with self.subTest(option=option):
                api = FakeAPI([{'items': [message('m1', 'assistant', 'Saved reply')],
                                'turns': [turn('t1', 'completed')]}])
                with patch.object(rejoin, 'ROOT', self.directory), \
                     patch.object(rejoin, 'load_credentials', return_value=('fake-key-for-tests', 'test')), \
                     patch.object(rejoin, 'SessionAPI', return_value=api), \
                     redirect_stdout(io.StringIO()), redirect_stderr(io.StringIO()):
                    self.assertEqual(rejoin.main([option]), 0)
                self.assertFalse((self.directory / '.local').exists())
                self.assertEqual(api.sent, [])

    def test_nonterminal_without_explicit_mode_refuses_writes(self):
        """Piping arbitrary input into the command must not silently submit it."""
        api = FakeAPI()
        with patch.object(rejoin, 'ROOT', self.directory), \
             patch.object(rejoin, 'load_credentials', return_value=('fake-key-for-tests', 'test')), \
             patch.object(rejoin, 'SessionAPI', return_value=api), \
             patch.object(rejoin.sys.stdin, 'isatty', return_value=False), \
             redirect_stderr(io.StringIO()):
            self.assertEqual(rejoin.main([]), 2)
        self.assertFalse((self.directory / '.local').exists())
        self.assertEqual(api.calls, [])

    def test_main_interrupt_detaches_without_cancel(self):
        """Top-level Ctrl-C should produce a useful message and leave server work alone."""
        api = FakeAPI()
        output = io.StringIO()
        with patch.object(rejoin, 'ROOT', self.directory), \
             patch.object(rejoin, 'load_credentials', return_value=('fake-key-for-tests', 'test')), \
             patch.object(rejoin, 'SessionAPI', return_value=api), \
             patch.object(rejoin.sys.stdin, 'isatty', return_value=True), \
             patch.object(rejoin.Chat, 'interact', side_effect=KeyboardInterrupt), \
             redirect_stdout(output):
            self.assertEqual(rejoin.main(['--session', SESSION]), 130)
        self.assertIn('not been cancelled', output.getvalue())
        self.assertEqual(api.sent, [])


if __name__ == '__main__':
    unittest.main()
