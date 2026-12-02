"""Small, dependency-free HTTP client for an existing OpenAI agent session.

This module is deliberately concerned only with transport and credentials. The
terminal program decides what to show and when to send a message. For a Java
reader, think of ``SessionAPI`` as a tiny service client, and ``APIError`` as its
checked-exception boundary: callers get useful messages without secret-bearing
HTTP response bodies or request headers leaking into the terminal.

Only an application key configured as OPENAI_API_KEY is used for session calls.
CODEX_API_KEY belongs to executor configuration and is never a fallback. An
explicit credential file is parsed as text; it is never sourced or executed.

Contract: https://developers.openai.com/api/docs/guides/agents-api/sessions
"""

import http.client
import json
import math
import os
from pathlib import Path
import re
import socket
import unicodedata
import urllib.error
import urllib.parse
import urllib.request


MAX_RESPONSE_BYTES = 32 * 1024 * 1024
MAX_INPUT_BYTES = 4 * 1024 * 1024
MAX_CREDENTIAL_FILE_BYTES = 1024 * 1024
MAX_ERROR_BYTES = 16 * 1024
APPLICATION_PERMISSIONS = ('api.agents.read', 'api.agents.write', 'api.responses.write')
KNOWN_PERMISSIONS = APPLICATION_PERMISSIONS + ('api.agents.environments.connect',)
SESSION_PATTERN = re.compile(r"sess_[A-Za-z0-9]+\Z")
ASSIGNMENT_PATTERN = re.compile(
    r"^\s*(?:export[ \t]+)?(OPENAI_API_KEY|CODEX_API_KEY)[ \t]*=[ \t]*(.*)$"
)
LITERAL_PATTERN = re.compile(
    r'''(?P<value>'[^'\r\n]*'|"[^"\r\n]*"|[^\s#'";|&<>]+)'''
    r"[ \t]*(?:\\[ \t]*|#.*)?\Z"
)
ANSI_PATTERN = re.compile(
    r"\x1b(?:\][^\x07\x1b]*(?:\x07|\x1b\\)|\[[0-?]*[ -/]*[@-~]|[@-_])"
)


class APIError(RuntimeError):
    """Describe an API/configuration failure without including private material.

    ``status`` is the HTTP status when one exists; it is ``None`` for local
    validation, malformed responses, or connection errors. Callers can use it
    to distinguish authorization errors from a temporary service failure.
    """

    def __init__(self, message, status=None, code=None, error_type=None,
                 request_id=None, missing_scopes=()):
        """Store a friendly message plus already-sanitized diagnostic metadata."""
        super().__init__(message)
        self.status = status
        self.code = code
        self.error_type = error_type
        self.request_id = request_id
        self.missing_scopes = tuple(missing_scopes)


def safe_text(text, key=""):
    """Make untrusted text safe to print, and redact recognizable credentials.

    Terminal escape sequences can change screen contents or even the clipboard.
    Remove them and other control characters, keeping ordinary newlines and
    tabs so that the agent's prose remains pleasant to read. Exact-key redaction
    also covers a future token format that does not begin with ``sk-``.
    """
    text = ANSI_PATTERN.sub("", str(text))
    text = "".join(character for character in text
                   if character in "\n\t" or unicodedata.category(character) not in ("Cc", "Cf", "Cs"))
    if key:
        text = text.replace(key, "[REDACTED]")
    return re.sub(r"sk-[A-Za-z0-9_-]+", "[REDACTED]", text)


def _validate_key(value):
    """Accept a literal token, rejecting whitespace and shell interpolation.

    OpenAI keys use letters, digits, underscores, and hyphens. Restricting this
    alphabet catches a mistakenly pasted ``$VARIABLE`` or command expression
    without trying to interpret it. We never include the rejected value in an
    exception message.
    """
    if not isinstance(value, str) or not re.fullmatch(r"[A-Za-z0-9_-]{16,8192}", value):
        raise APIError("The API credential must be a literal, nonempty key; shell expressions are not supported.")
    return value


def _missing_application_key(executor_configured=False):
    """Explain the application/executor distinction without inspecting a token's scope."""
    prefix = ("CODEX_API_KEY is reserved here for the executor connection and is not used for chat. "
              if executor_configured else "No application API key is configured. ")
    return APIError(prefix + "Provide a separate OPENAI_API_KEY application key from the session's "
                    "OpenAI project, with api.agents.read and api.agents.write for sessions, "
                    "plus api.responses.write for inference. Keep it outside the executor environment.")


def load_credentials(key_file=None, environ=None):
    """Return an application ``(key, source_label)`` without executing a file.

    Check OPENAI_API_KEY in the environment, then a literal OPENAI_API_KEY
    assignment in an explicitly selected file. CODEX_API_KEY is deliberately
    ignored: executor keys may connect environments but cannot manage chats.
    A variable name alone cannot establish a key's actual permissions; those
    are still checked by the API. Single quotes, double quotes, comments, and
    a trailing shell continuation are supported without interpreting commands.

    ``environ`` is injectable for tests, like passing a configuration map into a
    Java constructor. Omitting it uses the process environment.
    """
    environment = os.environ if environ is None else environ
    value = environment.get('OPENAI_API_KEY')
    if value:
        return _validate_key(value), "OPENAI_API_KEY from the environment"
    executor_configured = bool(environment.get('CODEX_API_KEY'))
    if key_file is None:
        raise _missing_application_key(executor_configured)
    path = Path(key_file).expanduser()
    try:
        with path.open("rb") as stream:
            raw = stream.read(MAX_CREDENTIAL_FILE_BYTES + 1)
        if len(raw) > MAX_CREDENTIAL_FILE_BYTES:
            raise APIError("The credential file is unexpectedly large; use a small configuration file.")
        source = raw.decode("utf-8")
    except (OSError, UnicodeError):
        raise APIError("Cannot read the application credential file. Check --key-file and its file permissions.") from None

    assignments = {}
    for line in source.splitlines():
        assignment = ASSIGNMENT_PATTERN.fullmatch(line)
        if assignment is None:
            continue
        name, expression = assignment.groups()
        if name == 'CODEX_API_KEY':
            # Recognize configuration presence, but do not parse, validate, or
            # select an executor token—even if it is the only available key.
            executor_configured = True
            continue
        if name in assignments:
            raise APIError("The credential file has repeated OPENAI_API_KEY assignments; use one literal assignment.")
        literal = LITERAL_PATTERN.fullmatch(expression)
        if literal is None:
            raise APIError("Cannot safely read the key assignment; use a literal value without shell expressions.")
        value = literal.group("value")
        if value[:1] in ("'", '"'):
            value = value[1:-1]
        assignments[name] = _validate_key(value)
    if 'OPENAI_API_KEY' in assignments:
        return assignments['OPENAI_API_KEY'], "OPENAI_API_KEY from " + str(path)
    raise _missing_application_key(executor_configured)


def _header_value(value):
    """Validate an optional identifier before using it as an HTTP header.

    Rejecting newlines prevents an argument from accidentally becoming a second
    header. Only identifier characters are useful for project, organization, and
    idempotency identifiers in this client.
    """
    if not isinstance(value, str) or not re.fullmatch(r"[A-Za-z0-9_.:-]{1,255}", value):
        raise APIError("An API header identifier is invalid; use a plain project, organization, or submission ID.")
    return value


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    """Keep the Authorization header on the one official API host."""

    def redirect_request(self, request, response, code, message, headers, new_url):
        """Reject every redirect instead of forwarding a credential elsewhere."""
        raise APIError("The API returned a redirect, which this client refuses for credential safety.", status=code)


def _diagnostic_identifier(value, pattern, key=''):
    """Accept only a short identifier, never a raw message or credential string."""
    if (not isinstance(value, str) or re.fullmatch(pattern, value) is None
            or 'sk-' in value.lower() or (key and key in value)):
        return None
    return value


def _error_diagnostics(error, key=''):
    """Read bounded error metadata without exposing the server's free-form text.

    The error message may contain request content, tokens, or other private
    details. We never return it. Only validated code/type/request identifiers
    and a fixed list of known permission names may leave this helper.
    """
    details = {}
    headers = error.headers or {}
    request_id = _diagnostic_identifier(headers.get('x-request-id'), r'req_[A-Za-z0-9_-]{1,196}', key)
    if request_id:
        details['request_id'] = request_id
    try:
        body = json.loads(error.read(MAX_ERROR_BYTES))
    except (OSError, ValueError, UnicodeError, http.client.HTTPException):
        return details
    failure = body.get('error') if isinstance(body, dict) else None
    if not isinstance(failure, dict):
        return details
    for field, target in (('code', 'code'), ('type', 'error_type')):
        value = _diagnostic_identifier(failure.get(field), r'[A-Za-z0-9_.:-]{1,100}', key)
        if value:
            details[target] = value
    message = failure.get('message')
    if isinstance(message, str) and re.search(r'\bmissing\s+(?:required\s+)?(?:scopes?|permissions?)\b', message, re.I):
        # Enumerating known values instead of copying words from the response
        # makes it impossible for an arbitrary scope string to echo a secret.
        scopes = set(re.findall(r'\bapi(?:\.[A-Za-z0-9_]+)+\b', message))
        missing = tuple(scope for scope in KNOWN_PERMISSIONS if scope in scopes)
        if missing:
            details['missing_scopes'] = missing
    return details


def _http_error(status, diagnostics=None):
    """Combine actionable status guidance with safe, allowlisted diagnostics."""
    diagnostics = diagnostics or {}
    messages = {
        401: "OpenAI rejected the API key. Check that the configured key is valid.",
        403: "OpenAI denied access. Use an application key from the session's project with "
             "api.agents.read and api.agents.write for sessions, plus api.responses.write for inference. "
             "An executor environment key cannot authorize session operations.",
        404: "The session was not found for this API key. Check the session ID and the key's OpenAI project.",
        409: "The API reported a conflict. Refresh the session state before sending more input.",
        413: "The message is too large for the Agents API.",
        429: "OpenAI is rate-limiting requests or the project has reached a usage limit. Wait and check project usage.",
    }
    message = messages.get(status)
    if message is None:
        message = ("OpenAI is temporarily unavailable. Check the session before retrying a message."
                   if status >= 500 else "The API rejected the request. Check session access and configuration.")
    message += " (HTTP " + str(status) + ")"
    for name, label in (('code', 'Code'), ('error_type', 'Type'), ('request_id', 'Request ID')):
        if diagnostics.get(name):
            message += '\n' + label + ': ' + diagnostics[name]
    if diagnostics.get('missing_scopes'):
        message += '\nReported missing permissions: ' + ', '.join(diagnostics['missing_scopes'])
    return APIError(message, status=status, **diagnostics)


class SessionAPI:
    """Read and continue one existing session over the public Agents API.

    There is no session-creation, deletion, model-change, or environment-start
    method here. Requests use the supplied session ID and the official API host.
    A failed send is never retried implicitly: the caller must preserve the same
    message and submission key when resolving an uncertain network outcome.
    """

    def __init__(self, key, session_id, timeout=30, project=None, organization=None):
        """Prepare an authenticated client; constructing it makes no request."""
        if not isinstance(session_id, str) or SESSION_PATTERN.fullmatch(session_id) is None:
            raise APIError("Invalid session ID; expected sess_ followed by letters and digits.")
        if isinstance(timeout, bool) or not isinstance(timeout, (int, float)) or not math.isfinite(timeout) or not 0 < timeout <= 300:
            raise APIError("The HTTP timeout must be greater than zero and at most 300 seconds.")
        self._key = _validate_key(key)
        self.session_id = session_id
        self.timeout = timeout
        self._url = "https://api.openai.com/v1/agents/sessions/" + session_id
        self._headers = {
            "Authorization": "Bearer " + self._key,
            "OpenAI-Beta": "agents=v1",
            "Accept": "application/json",
            "User-Agent": "pulse-agent-session-client/1.0",
        }
        if project:
            self._headers["OpenAI-Project"] = _header_value(project)
        if organization:
            self._headers["OpenAI-Organization"] = _header_value(organization)
        self._opener = urllib.request.build_opener(_NoRedirect())

    def _request(self, method, suffix="", payload=None, submission_key=None):
        """Perform one bounded request and return an object, or ``None`` on POST.

        Do not attach the original exception to our friendly error. Some network
        libraries include headers, URLs, or response text in their diagnostics.
        Suppressing that chain prevents accidental credential disclosure when a
        caller displays an error.
        """
        headers = dict(self._headers)
        body = None
        if payload is not None:
            body = json.dumps(payload, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
            if len(body) > MAX_INPUT_BYTES:
                raise APIError("The message exceeds the Agents API's 4 MiB input limit.")
            headers["Content-Type"] = "application/json"
        if submission_key is not None:
            headers["Idempotency-Key"] = _header_value(submission_key)
        request = urllib.request.Request(self._url + suffix, data=body, headers=headers, method=method)
        try:
            with self._opener.open(request, timeout=self.timeout) as response:
                raw = response.read(MAX_RESPONSE_BYTES + 1)
                if len(raw) > MAX_RESPONSE_BYTES:
                    raise APIError("The API response is too large to read safely; narrow the requested history.")
                if method == "POST":
                    return None
                result = json.loads(raw)
                if not isinstance(result, dict):
                    raise APIError("The API returned an unexpected response shape.")
                return result
        except urllib.error.HTTPError as error:
            status = error.code
            try:
                diagnostics = _error_diagnostics(error, self._key)
            finally:
                error.close()
            raise _http_error(status, diagnostics) from None
        except (urllib.error.URLError, socket.timeout, TimeoutError, OSError, http.client.HTTPException) as error:
            # urllib wraps DNS errors in URLError; direct socket users can raise
            # gaierror itself. Inspect only its type, never its private details.
            reason = error.reason if isinstance(error, urllib.error.URLError) else error
            message = ("Cannot resolve api.openai.com from this environment."
                       if isinstance(reason, socket.gaierror)
                       else "Cannot reach the OpenAI API. Check network access.")
            if method == "POST":
                message += " A timed-out message may still have been accepted."
            raise APIError(message) from None
        except (UnicodeError, ValueError):
            raise APIError("The API returned an unreadable JSON response.") from None

    def session(self):
        """Retrieve the current session state without changing it."""
        return self._request("GET")

    def _pages(self, collection, order):
        """Read every page with a checked cursor so history is not truncated.

        The server's cursor must advance while ``has_more`` is true. A repeated
        cursor indicates a broken response; stop instead of polling forever.
        """
        rows = []
        cursors = set()
        after = None
        while True:
            query = {"order": order, "limit": 100}
            if after is not None:
                query["after"] = after
            page = self._request("GET", "/" + collection + "?" + urllib.parse.urlencode(query))
            data = page.get("data")
            if not isinstance(data, list) or any(not isinstance(row, dict) for row in data):
                raise APIError("The API returned an unexpected history page.")
            rows.extend(data)
            more = page.get("has_more", False)
            if not isinstance(more, bool):
                raise APIError("The API returned an invalid pagination flag.")
            if not more:
                return rows
            after = page.get("last_id")
            if not data or not isinstance(after, str) or not after or after in cursors:
                raise APIError("The API history cursor did not advance; stopped to avoid an endless request loop.")
            cursors.add(after)
            if len(cursors) >= 10000:
                raise APIError("The session history exceeds this client's pagination safety limit.")

    def items(self):
        """Return saved root-agent conversation items, oldest first."""
        return self._pages("items", "asc")

    def turns(self):
        """Return recorded turns, newest first, including their outcome status."""
        return self._pages("turns", "desc")

    def send_message(self, text, submission_key):
        """Submit one follow-up to this session using a caller-owned retry key.

        Save ``submission_key`` together with the exact message before calling.
        If the connection fails, retry that same pair; a new key could duplicate
        the agent's work. Successful submission means acceptance, not completion.
        """
        if not isinstance(text, str) or not text.strip():
            raise APIError("Enter a nonempty message before sending it to the agent.")
        payload = {"events": [{
            "type": "agent.session.input.message",
            "input": [{"role": "user", "content": [{"type": "input_text", "text": text}]}],
        }]}
        self._request("POST", "/events", payload, submission_key=submission_key)
