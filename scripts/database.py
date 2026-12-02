#!/usr/bin/env python3
"""Provision and back up Pulse databases in the existing Taurus PostgreSQL instance.

For a Java reader, this is a small command-line administration utility, similar
in role to a maintenance main class. It is not imported or run by HTTP handlers.
The application itself uses the restricted pulse_app role; this setup utility
uses the container's postgres administrator to create that restricted role.

Development and integration tests get separate databases and credentials. Local
credential files are private and must never be checked into source control.
No command here starts/stops Colima or initializes the Taurus research schema.
"""
import argparse
import os
from pathlib import Path
import re
import secrets
import shlex
import subprocess
import sys
from urllib.parse import parse_qsl, unquote, urlsplit

# __file__ anchors paths to this script, like locating resources relative to a JAR;
# it does not depend on the terminal’s current working directory.
ROOT = Path(__file__).resolve().parents[1]
TAURUS = ROOT.parent / 'taurus_docker'


def sql(statement, database='postgres'):
    """Run SQL through the existing Docker Compose wrapper and host a psql process.

    @param statement SQL written by this utility, not arbitrary browser input.
    @param database Target database, defaulting to the administrative database.
    @return Trimmed stdout, suitable for reading a one-row scalar query.
    @raises RuntimeError If psql fails; its SQL-bearing stderr is intentionally hidden.
    @raises subprocess.TimeoutExpired If the command exceeds thirty seconds.

    Java comparison: subprocess.run is like ProcessBuilder plus waiting for an
    exit code. Passing an argument list avoids shell parsing. SQL goes through
    stdin so a CREATE ROLE password is not exposed in the process argument list.
    -X ignores personal psql startup files; ON_ERROR_STOP stops on the first error.
    """
    # Capture diagnostics privately: errors from password-bearing SQL must not
    # be echoed to the terminal by a failing administrative command.
    result = subprocess.run([str(TAURUS / 'dc'), 'exec', '-T', 'postgres', 'psql',
                             '-X', '-v', 'ON_ERROR_STOP=1', '-At', '-U', 'postgres', '-d', database],
                            input=statement, text=True, capture_output=True, timeout=30)
    if result.returncode:
        # PostgreSQL can include the SQL text (including a new password) in errors.
        raise RuntimeError('PostgreSQL command failed; check that ~/bin/colima_start has completed.')
    return result.stdout.strip()


def private_write(path, text):
    """Create a new owner-readable/writable file without replacing an existing one.

    @param path pathlib.Path destination whose parent already exists.
    @param text Complete text content, potentially containing a credential.
    @return None; writes the file as a side effect.
    @raises OSError If the path exists or cannot be created/written.

    O_EXCL makes “create only if absent” atomic, unlike a separate existence
    check followed by ordinary open. 0o600 is an octal Unix permission mask:
    the owner may read/write; group and other users receive no permission.
    The with block closes the descriptor like Java try-with-resources.
    """
    with os.fdopen(os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), 'w') as stream:
        stream.write(text)


def validate_environment(path, key, role, database, port):
    """Check an existing generated connection setting without replacing it.

    @param path Existing dev.env/test.env path, or a path not created yet.
    @param key Expected DATABASE_URL or PULSE_TEST_DATABASE_URL assignment.
    @param role Expected PostgreSQL login name.
    @param database Expected isolated Pulse database name.
    @param port Current PostgreSQL port configured in the Taurus environment.
    @return None when absent or consistent with setup's connection target.
    @raises RuntimeError For an unreadable assignment or a conflicting target.

    This is validation, not shell evaluation: a local configuration file must
    never be executed by the provisioning utility. shlex reads ordinary quoted
    assignments, much like tokenizing configuration text in Java. Other settings
    and comments are preserved. A complex custom assignment needs an explicit
    connection URL before this utility can safely report that setup is ready.
    """
    if not path.exists():
        return
    message = (f'Existing {path.name} does not match the current Pulse connection settings. '
               f'Update its {key} for role {role}, database {database}, and '
               f'127.0.0.1:{port}, then rerun setup. The file was preserved.')
    value = None
    pattern = re.compile(r'^\s*(?:export\s+)?' + re.escape(key) + r'=(.*)$')
    try:
        for line in path.read_text().splitlines():
            match = pattern.match(line)
            if match:
                # The final assignment wins when a shell sources the file.
                tokens = shlex.split(match.group(1), comments=True)
                if len(tokens) != 1:
                    raise ValueError('not one literal value')
                value = tokens[0]
        if value is None:
            raise ValueError('missing connection assignment')
        connection = urlsplit(value)
        # Query parameters can override a URL's visible host, user, or database
        # in PostgreSQL clients. Our generated URLs need none of these aliases;
        # require the target to be expressed unambiguously in the URL itself.
        overrides = {'host', 'hostaddr', 'port', 'user', 'dbname', 'database', 'service', 'servicefile'}
        query_keys = {name.lower() for name, _ in parse_qsl(connection.query, keep_blank_values=True)}
        if (connection.scheme not in {'postgresql', 'postgres'}
                or connection.hostname != '127.0.0.1'
                or (connection.port if connection.port is not None else 5432) != int(port)
                or unquote(connection.username or '') != role
                or unquote(connection.path) != '/' + database
                or connection.fragment
                or query_keys & overrides):
            raise ValueError('connection target differs')
    except ValueError:
        # Parsing errors can include URL/password text. Emit our own explanation
        # instead, so even malformed credentials never appear in terminal logs.
        raise RuntimeError(message) from None


def setup(test=False):
    """Create or validate one Pulse role/database pair and its local configuration.

    @param test True selects pulse_test; False selects pulse and pulse_app.
    @return None; prints a non-secret summary after setup.
    @raises RuntimeError For unsafe ownership, privilege, or credential conditions.
    @raises OSError/subprocess.SubprocessError For filesystem or process failures.

    Existing passwords are never silently reset. An existing role without its
    local credential file needs deliberate operator repair. Ownership and role
    privileges are checked before using existing database objects. SQL identifiers
    come from fixed internal names; the password is validated hexadecimal text,
    so neither is an unvalidated SQL fragment from an external caller.

    DDL runs in several steps, not one transaction (CREATE DATABASE cannot be in
    one). A failed run may leave completed earlier steps; rerunning validates and
    resumes them. Existing environment files are preserved, not refreshed.
    """
    role = 'pulse_test' if test else 'pulse_app'
    database = 'pulse_test' if test else 'pulse'
    local = ROOT / '.local'
    local.mkdir(mode=0o700, exist_ok=True)
    password_file = local / (role + '.password')
    # psql -At returns an unadorned scalar rather than a formatted result table.
    exists = sql(f"SELECT count(*) FROM pg_roles WHERE rolname='{role}';") == '1'
    if exists and not password_file.exists():
        raise RuntimeError(f'{role} exists but its Pulse credential file is missing; refusing to reset its password.')
    if not password_file.exists():
        private_write(password_file, secrets.token_hex(32) + '\n')
    password = password_file.read_text().strip()
    if not re.fullmatch('[0-9a-f]{64}', password):
        raise RuntimeError('Invalid local credential file')
    port = '5432'
    for line in (TAURUS / '.env').read_text().splitlines():
        if line.startswith('POSTGRES_PORT='):
            port = line.split('=', 1)[1].strip()
    if not port.isascii() or not port.isdigit() or not 1 <= int(port) <= 65535:
        raise RuntimeError('Invalid PostgreSQL port')
    env_file = local / ('test.env' if test else 'dev.env')
    key = 'PULSE_TEST_DATABASE_URL' if test else 'DATABASE_URL'
    # Validate preserved settings before changing roles/databases. A changed
    # PostgreSQL port must not leave an old generated URL behind while saying Ready.
    validate_environment(env_file, key, role, database, port)
    if not exists:
        sql(f"CREATE ROLE {role} LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION PASSWORD '{password}';")
    # A role being present is not enough: the application must not gain cluster
    # administration powers merely because someone pre-created its name.
    if sql(f"SELECT rolsuper OR rolcreatedb OR rolcreaterole OR rolreplication FROM pg_roles WHERE rolname='{role}';") != 'f':
        raise RuntimeError('Pulse must use an unprivileged role')
    owner = sql(f"SELECT pg_get_userbyid(datdba) FROM pg_database WHERE datname='{database}';")
    if owner and owner != role:
        raise RuntimeError(f'{database} belongs to another role; refusing to modify it')
    if not owner:
        sql(f'CREATE DATABASE {database} OWNER {role};')
    # PostgreSQL’s PUBLIC pseudo-role means every role, not the web status page.
    # Revoke default database access before granting the intended owner access.
    sql(f'REVOKE ALL ON DATABASE {database} FROM PUBLIC; GRANT CONNECT ON DATABASE {database} TO {role};')
    if not env_file.exists():
        private_write(env_file, f'{key}=postgresql://{role}:{password}@127.0.0.1:{port}/{database}?sslmode=disable\n')
    print(f'Ready: {database}, owned by {role}. Configuration: {env_file.relative_to(ROOT)} (credentials hidden).')


def backup():
    """Export Pulse into a timestamped custom-format PostgreSQL dump.

    @return None; prints the destination after pg_dump succeeds.
    @raises OSError For directory/file problems, including a filename collision.
    @raises subprocess.SubprocessError For a failed or timed-out dump.

    The container's matching pg_dump writes bytes into a private host file,
    outside the VM's database volume. --no-owner/--no-acl make later restoration
    independent of the original database ownership and grants. This backs up
    pulse only, not pulse_test or taurus_research. A failed dump can leave a
    partial file; successful process completion is required before trusting it.
    """
    dest = ROOT / 'backups'
    dest.mkdir(mode=0o700, exist_ok=True)
    from datetime import datetime, timezone
    path = dest / ('pulse_' + datetime.now(timezone.utc).strftime('%Y%m%dT%H%M%SZ') + '.dump')
    with path.open('xb') as out:
        os.chmod(path, 0o600)
        subprocess.run([str(TAURUS / 'dc'), 'exec', '-T', 'postgres', 'pg_dump', '-U', 'postgres',
                        '-d', 'pulse', '-Fc', '--no-owner', '--no-acl'], stdout=out, check=True, timeout=120)
    print(f'Saved {path}')


# Like a Java main entry point, this block runs only when invoked as a program.
# Importing the module for inspection does not provision databases.
if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('command', choices=['setup', 'setup-test', 'backup'])
    args = parser.parse_args()
    try:
        if args.command == 'backup':
            backup()
        else:
            setup(args.command == 'setup-test')
    except (RuntimeError, OSError, subprocess.SubprocessError) as error:
        print(f'ERROR: {error}', file=sys.stderr)
        sys.exit(1)
