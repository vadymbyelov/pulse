"""Offline transport checks: these tests never need a key or a live session."""

import io
import json
from pathlib import Path
import socket
import tempfile
import unittest
from unittest.mock import Mock, patch
import urllib.error

import agent_session_api as api


KEY = "sk-test-" + "x" * 32
SESSION = "sess_123abc"


class Reply(io.BytesIO):
    """Supply the context-managed byte stream returned by urllib."""

    def __init__(self, value):
        """Encode a fixture object, or preserve supplied raw response bytes."""
        super().__init__(value if isinstance(value, bytes) else json.dumps(value).encode())


class CredentialsTests(unittest.TestCase):
    """Check literal extraction without ever invoking a shell."""

    def read(self, source, environ=None):
        """Give the loader a temporary launcher containing only a fake key."""
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "launcher"
            path.write_text(source)
            return api.load_credentials(path, environ={} if environ is None else environ)

    def test_reads_application_assignment_without_executing_file(self):
        """A continued assignment is readable even when the next line is code."""
        source = "OPENAI_API_KEY='" + KEY + "' \\\n  never-execute-this-command\n"
        key, label = self.read(source)
        self.assertEqual(key, KEY)
        self.assertIn("OPENAI_API_KEY", label)
        self.assertNotIn(KEY, label)

    def test_executor_environment_key_is_never_selected(self):
        """Executor configuration must not silently authorize application requests."""
        with self.assertRaises(api.APIError) as error:
            api.load_credentials(None, {'CODEX_API_KEY': KEY})
        self.assertIn('CODEX_API_KEY is reserved', str(error.exception))
        self.assertIn('api.agents.read', str(error.exception))
        self.assertNotIn(KEY, str(error.exception))

    def test_executor_file_assignment_is_never_selected(self):
        """The original launcher is recognized but not used as a chat key source."""
        source = "CODEX_API_KEY='" + KEY + "' \\\n  codex exec-server --remote nowhere\n"
        with self.assertRaises(api.APIError) as error:
            self.read(source)
        self.assertIn('CODEX_API_KEY is reserved', str(error.exception))
        self.assertNotIn(KEY, str(error.exception))

    def test_application_file_key_wins_over_executor_configuration(self):
        """Irrelevant executor expressions are ignored, not evaluated or selected."""
        source = 'CODEX_API_KEY="$(do-not-execute)"\nOPENAI_API_KEY=' + KEY + '\n'
        value, label = self.read(source, {'CODEX_API_KEY': 'another-executor-value'})
        self.assertEqual(value, KEY)
        self.assertIn('OPENAI_API_KEY from', label)

    def test_environment_precedence_does_not_need_a_file(self):
        """An explicitly supplied environment wins over launcher configuration."""
        second = "sk-second-" + "y" * 32
        result = api.load_credentials("/not/a/file", {"OPENAI_API_KEY": KEY, "CODEX_API_KEY": second})
        self.assertEqual(result, (KEY, "OPENAI_API_KEY from the environment"))

    def test_quotes_comments_and_export(self):
        """Ordinary shell assignment spelling remains friendly to users."""
        for value in (KEY, '"' + KEY + '"', "'" + KEY + "'"):
            with self.subTest(value_style=value[:1]):
                self.assertEqual(self.read("export OPENAI_API_KEY=" + value + " # local\n")[0], KEY)

    def test_rejects_expressions_and_ambiguous_assignments(self):
        """No shell syntax or duplicate assignment can choose a secret for us."""
        sources = [
            'OPENAI_API_KEY="$(cat secret)"\n',
            'OPENAI_API_KEY="$OPENAI_API_KEY"\n',
            'OPENAI_API_KEY=`read-secret`\n',
            'OPENAI_API_KEY=' + KEY + '; echo hello\n',
            'OPENAI_API_KEY="' + KEY + '\n',
            'OPENAI_API_KEY=' + KEY + '\nOPENAI_API_KEY=' + KEY + '\n',
        ]
        for source in sources:
            with self.subTest(source_type=sources.index(source)):
                with self.assertRaises(api.APIError) as error:
                    self.read(source)
                self.assertNotIn(KEY, str(error.exception))

    def test_missing_and_invalid_keys_do_not_leak(self):
        """Even malformed environment credentials are omitted from messages."""
        invalid = KEY + "\nnot-a-header"
        with self.assertRaises(api.APIError) as error:
            api.load_credentials(None, {"OPENAI_API_KEY": invalid})
        self.assertNotIn(KEY, str(error.exception))
        with self.assertRaises(api.APIError):
            self.read("echo launcher\n")


class TransportTests(unittest.TestCase):
    """Exercise actual request creation with a mocked network boundary."""

    def setUp(self):
        """Each test gets a real client with a fake opener."""
        self.client = api.SessionAPI(KEY, SESSION, project="proj_test", organization="org_test")
        self.client._opener = Mock()

    def queue(self, *values):
        """Return independent response streams for consecutive requests."""
        self.client._opener.open.side_effect = [Reply(value) for value in values]

    def test_session_uses_official_host_and_auth_headers(self):
        """The saved session ID is the only URL component supplied by callers."""
        self.queue({"id": SESSION, "status": "idle"})
        self.assertEqual(self.client.session()["id"], SESSION)
        request = self.client._opener.open.call_args.args[0]
        self.assertEqual(request.full_url, "https://api.openai.com/v1/agents/sessions/" + SESSION)
        self.assertEqual(request.get_header("Authorization"), "Bearer " + KEY)
        self.assertEqual(request.get_header("Openai-beta"), "agents=v1")
        self.assertEqual(request.get_header("Openai-project"), "proj_test")
        self.assertEqual(request.get_header("Openai-organization"), "org_test")
        self.assertEqual(self.client._opener.open.call_args.kwargs["timeout"], 30)

    def test_follows_all_pages_in_order(self):
        """A conversation longer than one page is not silently cut short."""
        self.queue({"data": [{"id": "a"}], "has_more": True, "last_id": "a"},
                   {"data": [{"id": "b"}], "has_more": False})
        self.assertEqual(self.client.items(), [{"id": "a"}, {"id": "b"}])
        urls = [call.args[0].full_url for call in self.client._opener.open.call_args_list]
        self.assertIn("order=asc", urls[0])
        self.assertIn("after=a", urls[1])

    def test_turns_order_is_descending(self):
        """Outcome checks can begin with the most recent recorded work."""
        self.queue({"data": [], "has_more": False})
        self.assertEqual(self.client.turns(), [])
        self.assertIn("/turns?order=desc", self.client._opener.open.call_args.args[0].full_url)

    def test_repeated_and_missing_cursors_fail(self):
        """A malformed pagination response cannot create an infinite loop."""
        repeated = {"data": [{"id": "a"}], "has_more": True, "last_id": "a"}
        self.queue(repeated, repeated)
        with self.assertRaises(api.APIError):
            self.client.items()
        self.assertEqual(self.client._opener.open.call_count, 2)
        self.queue({"data": [], "has_more": True})
        with self.assertRaises(api.APIError):
            self.client.items()

    def test_message_payload_and_idempotency(self):
        """Submission uses the exact message and a stable, caller-chosen key."""
        self.queue(b"")
        self.client.send_message("Continue where we left off.", "submission-123")
        request = self.client._opener.open.call_args.args[0]
        self.assertEqual(request.get_method(), "POST")
        self.assertTrue(request.full_url.endswith("/events"))
        self.assertEqual(request.get_header("Idempotency-key"), "submission-123")
        event = json.loads(request.data)["events"][0]
        self.assertEqual(event["type"], "agent.session.input.message")
        self.assertEqual(event["input"], [{"role": "user", "content": [
            {"type": "input_text", "text": "Continue where we left off."}]}])

    def test_failed_send_is_not_retried_or_leaked(self):
        """An uncertain send must be handled by the caller's retry record."""
        self.client._opener.open.side_effect = urllib.error.URLError("private " + KEY)
        with self.assertRaises(api.APIError) as error:
            self.client.send_message("private message", "submission-123")
        self.assertNotIn(KEY, str(error.exception))
        self.assertNotIn("private message", str(error.exception))
        self.assertIn("may still have been accepted", str(error.exception))
        self.assertEqual(self.client._opener.open.call_count, 1)

    def test_get_dns_error_is_specific_without_send_warning(self):
        """A read-only DNS failure never suggests that a message was sent."""
        for failure in (socket.gaierror(-2, KEY),
                        urllib.error.URLError(socket.gaierror(-2, KEY))):
            self.client._opener.open.side_effect = failure
            with self.assertRaises(api.APIError) as error:
                self.client.session()
            self.assertEqual(str(error.exception), "Cannot resolve api.openai.com from this environment.")
            self.assertNotIn(KEY, str(error.exception))

    def test_get_other_network_error_has_no_send_warning(self):
        """Read-only connection failures need only network troubleshooting."""
        self.client._opener.open.side_effect = urllib.error.URLError("private " + KEY)
        with self.assertRaises(api.APIError) as error:
            self.client.session()
        self.assertEqual(str(error.exception), "Cannot reach the OpenAI API. Check network access.")

    def test_http_errors_are_actionable_and_private(self):
        """An unreadable error body never escapes the HTTP failure boundary."""
        for status in (401, 403, 404, 429, 500):
            with self.subTest(status=status):
                self.client._opener.open.side_effect = urllib.error.HTTPError(
                    "https://private/" + KEY, status, KEY, {}, io.BytesIO(KEY.encode()))
                with self.assertRaises(api.APIError) as error:
                    self.client.session()
                self.assertEqual(error.exception.status, status)
                self.assertNotIn(KEY, str(error.exception))

    def test_permission_diagnostics_preserve_only_safe_metadata(self):
        """Codes and request IDs help diagnosis without echoing message content."""
        body = {'error': {'code': 'insufficient_permissions', 'type': 'permission_error',
                          'message': 'Missing scopes: api.agents.read, api.responses.write. '
                                     'Private key: ' + KEY + ' and private prompt text'}}
        stream = io.BytesIO(json.dumps(body).encode())
        self.client._opener.open.side_effect = urllib.error.HTTPError(
            'https://api.openai.com/error', 403, 'Forbidden', {'x-request-id': 'req_test123'}, stream)
        with self.assertRaises(api.APIError) as error:
            self.client.session()
        failure = error.exception
        self.assertEqual(failure.code, 'insufficient_permissions')
        self.assertEqual(failure.error_type, 'permission_error')
        self.assertEqual(failure.request_id, 'req_test123')
        self.assertEqual(failure.missing_scopes, ('api.agents.read', 'api.responses.write'))
        self.assertIn('Request ID: req_test123', str(failure))
        self.assertIn('Reported missing permissions: api.agents.read, api.responses.write', str(failure))
        self.assertNotIn(KEY, str(failure))
        self.assertNotIn('private prompt text', str(failure))
        self.assertTrue(stream.closed)

    def test_secret_or_control_bearing_diagnostic_identifiers_are_omitted(self):
        """Even structured diagnostic fields must not become a secret-printing channel."""
        for secret in (KEY, 'custom_application_key_123456789'):
            with self.subTest(token_kind=secret[:2]):
                self.client._key = secret
                body = {'error': {'code': secret, 'type': '\x1b[31m' + secret,
                                  'message': 'Missing scopes: api.' + secret}}
                self.client._opener.open.side_effect = urllib.error.HTTPError(
                    'https://api.openai.com/error', 403, secret,
                    {'x-request-id': 'req_' + secret}, io.BytesIO(json.dumps(body).encode()))
                with self.assertRaises(api.APIError) as error:
                    self.client.session()
                failure = error.exception
                self.assertIsNone(failure.code)
                self.assertIsNone(failure.error_type)
                self.assertIsNone(failure.request_id)
                self.assertEqual(failure.missing_scopes, ())
                self.assertNotIn(secret, str(failure))

    def test_error_body_read_is_bounded_and_parse_failures_stay_generic(self):
        """Malformed or oversized error payloads must not replace safe status guidance."""
        for raw in (b'{broken', b' ' * (api.MAX_ERROR_BYTES + 100)):
            stream = Mock(wraps=io.BytesIO(raw))
            self.client._opener.open.side_effect = urllib.error.HTTPError(
                'https://api.openai.com/error', 403, 'Forbidden',
                {'x-request-id': 'req_kept'}, stream)
            with self.assertRaises(api.APIError) as error:
                self.client.session()
            stream.read.assert_called_once_with(api.MAX_ERROR_BYTES)
            self.assertEqual(error.exception.request_id, 'req_kept')
            self.assertIsNone(error.exception.code)
            self.assertIn('application key', str(error.exception))
            stream.close.assert_called_once()

    def test_redirect_handler_rejects_destination(self):
        """Even a plausible redirect cannot receive the API credentials."""
        with self.assertRaises(api.APIError) as error:
            api._NoRedirect().redirect_request(None, None, 302, "move", {}, "https://other/" + KEY)
        self.assertEqual(error.exception.status, 302)
        self.assertNotIn(KEY, str(error.exception))

    def test_json_and_size_failures_are_private(self):
        """Unreadable or enormous replies produce bounded, generic failures."""
        self.queue(("not json " + KEY).encode())
        with self.assertRaises(api.APIError) as error:
            self.client.session()
        self.assertNotIn(KEY, str(error.exception))
        self.queue(b"x" * 101)
        with patch.object(api, "MAX_RESPONSE_BYTES", 100):
            with self.assertRaises(api.APIError):
                self.client.session()

    def test_unsafe_ids_and_headers_rejected_before_network(self):
        """Path manipulation and header injection stay outside the HTTP layer."""
        for session in ("sess_abc/../../other", "https://elsewhere", "sess_a?x=y"):
            with self.assertRaises(api.APIError):
                api.SessionAPI(KEY, session)
        with self.assertRaises(api.APIError):
            api.SessionAPI(KEY, SESSION, project="proj_x\r\nAuthorization: bad")
        with self.assertRaises(api.APIError):
            self.client.send_message("hello", "bad\nheader")
        self.client._opener.open.assert_not_called()

    def test_rejects_empty_or_oversized_input(self):
        """Invalid input does not create an API request."""
        with self.assertRaises(api.APIError):
            self.client.send_message("  ", "key")
        with patch.object(api, "MAX_INPUT_BYTES", 10):
            with self.assertRaises(api.APIError):
                self.client.send_message("hello", "key")
        self.client._opener.open.assert_not_called()


class DisplaySafetyTests(unittest.TestCase):
    """Ensure printing a saved agent reply cannot manipulate the terminal."""

    def test_removes_controls_and_redacts_keys(self):
        """Ordinary text stays readable while credentials and escapes vanish."""
        value = "\x1b[31mred\x1b[0m\n\t" + KEY + "\r\x00\u202e hidden"
        self.assertEqual(api.safe_text(value), "red\n\t[REDACTED] hidden")
        self.assertEqual(api.safe_text("my custom-token-here", "custom-token-here"), "my [REDACTED]")

    def test_removes_terminal_clipboard_sequence(self):
        """An OSC sequence cannot set the user's clipboard when displayed."""
        self.assertEqual(api.safe_text("hello\x1b]52;c;secret\x07world"), "helloworld")


if __name__ == "__main__":
    unittest.main()
