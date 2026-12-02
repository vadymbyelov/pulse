"""Exercise setup configuration safely with temporary files and mocked SQL.

These unittest cases are similar to Java unit tests with a fake database adapter.
They never run Docker, start Colima, or connect to any PostgreSQL database.
"""
import contextlib
import io
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import database


class DatabaseSetupTests(unittest.TestCase):
    """Keep all generated credentials/configuration inside one temporary fixture."""

    def setUp(self):
        """Prepare isolated directories and a SQL recorder for each test.

        @return None; cleanup callbacks restore globals and remove fixture files.
        """
        temporary = tempfile.TemporaryDirectory(prefix='pulse-database-test-')
        self.addCleanup(temporary.cleanup)
        base = Path(temporary.name)
        self.root = base / 'pulse'
        self.taurus = base / 'taurus_docker'
        self.local = self.root / '.local'
        self.local.mkdir(parents=True)
        self.taurus.mkdir()
        (self.taurus / '.env').write_text('POSTGRES_PORT=55432\n')
        for role in ('pulse_app', 'pulse_test'):
            (self.local / (role + '.password')).write_text('f' * 64 + '\n')
        self.statements = []
        for name, value in (('ROOT', self.root), ('TAURUS', self.taurus), ('sql', self.fake_sql)):
            replacement = patch.object(database, name, value)
            replacement.start()
            self.addCleanup(replacement.stop)

    def fake_sql(self, statement, database_name='postgres'):
        """Return deterministic catalog rows without starting a database process.

        @param statement SQL produced by setup; saved for mutation assertions.
        @param database_name Unused default administrative database parameter.
        @return A small psql-style scalar string appropriate to the query.
        """
        self.statements.append(statement)
        if statement.startswith('SELECT count(*)'):
            return '1'
        if statement.startswith('SELECT rolsuper'):
            return 'f'
        if statement.startswith('SELECT pg_get_userbyid'):
            return 'pulse_test' if "datname='pulse_test'" in statement else 'pulse_app'
        return ''

    def test_changed_port_preserves_configuration_and_refuses_ready(self):
        """A stale dev/test URL must fail before SQL mutations and remain untouched."""
        for test, filename, key, role, target in (
                (False, 'dev.env', 'DATABASE_URL', 'pulse_app', 'pulse'),
                (True, 'test.env', 'PULSE_TEST_DATABASE_URL', 'pulse_test', 'pulse_test')):
            with self.subTest(filename=filename):
                contents = f'{key}=postgresql://{role}:fixture@127.0.0.1:5432/{target}?sslmode=disable\n'
                path = self.local / filename
                path.write_text(contents)
                output = io.StringIO()
                with contextlib.redirect_stdout(output), self.assertRaisesRegex(RuntimeError, filename):
                    database.setup(test)
                self.assertEqual(path.read_text(), contents)
                self.assertNotIn('Ready:', output.getvalue())
                self.assertTrue(all(statement.startswith('SELECT ') for statement in self.statements))

    def test_matching_custom_configuration_is_preserved(self):
        """Ordinary quotes/comments and unrelated settings remain user-owned."""
        contents = ('# Keep this customization\nOTHER_SETTING=value\n'
                    'export DATABASE_URL="postgresql://pulse_app:fixture@127.0.0.1:55432/pulse?sslmode=disable" # local\n')
        path = self.local / 'dev.env'
        path.write_text(contents)
        output = io.StringIO()
        with contextlib.redirect_stdout(output):
            database.setup()
        self.assertEqual(path.read_text(), contents)
        self.assertIn('Ready:', output.getvalue())

    def test_new_configuration_uses_current_port(self):
        """The first generated URL includes the current Taurus PostgreSQL port."""
        with contextlib.redirect_stdout(io.StringIO()):
            database.setup()
        path = self.local / 'dev.env'
        self.assertIn('@127.0.0.1:55432/pulse?', path.read_text())
        self.assertEqual(path.stat().st_mode & 0o777, 0o600)

    def test_conflicting_targets_and_ambiguous_values_fail_safely(self):
        """Unexpected role/database/host or query overrides cannot report Ready."""
        secret = 'synthetic-private-password'
        for url in (
                f'postgresql://taurus_app:{secret}@127.0.0.1:55432/pulse',
                f'postgresql://pulse_app:{secret}@127.0.0.1:55432/taurus_research',
                f'postgresql://pulse_app:{secret}@127.0.0.2:55432/pulse',
                f'postgresql://pulse_app:{secret}@127.0.0.1:55432/pulse?dbname=taurus_research',
                f'postgresql://pulse_app:{secret}@127.0.0.1:55432/pulse?dbname=',
                f'postgresql://pulse_app:{secret}@127.0.0.1:55432/pulse?host=elsewhere',
                f'postgresql://pulse_app:{secret}@127.0.0.1:bad/pulse',
                '"unterminated'):
            with self.subTest(url_kind=url.split('@')[-1]):
                path = self.local / 'dev.env'
                contents = 'DATABASE_URL=' + url + '\n'
                path.write_text(contents)
                with self.assertRaises(RuntimeError) as failure:
                    database.setup()
                self.assertNotIn(secret, str(failure.exception))
                self.assertEqual(path.read_text(), contents)


if __name__ == '__main__':
    unittest.main()
