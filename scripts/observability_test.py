"""Verify local observability setup without connecting to PostgreSQL or Docker."""

import contextlib
import io
import json
import os
from pathlib import Path
import stat
import tempfile
import unittest
from unittest.mock import patch

import observability


WORKSPACE_ID = 'e09ffa48-dcd4-4c87-8d86-bc8f6e1d6b24'
WORKSPACE_SLUG = 'demo-workspace'
METRICS_TARGET = 'host.docker.internal:9108'


class ObservabilitySetupTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory(prefix='pulse-observability-test-')
        self.addCleanup(temporary.cleanup)
        self.local = Path(temporary.name) / 'observability'
        self.env_file = self.local / 'compose.env'
        self.discovery = self.local / 'discovery'
        stack = contextlib.ExitStack()
        self.addCleanup(stack.close)
        stack.enter_context(patch.multiple(observability, LOCAL=self.local,
                                           ENV_FILE=self.env_file, DISCOVERY=self.discovery))
        self.sql = stack.enter_context(patch.object(observability, 'sql', side_effect=self.fake_sql))
        self.output = io.StringIO()
        stack.enter_context(contextlib.redirect_stdout(self.output))

    @staticmethod
    def fake_sql(statement, *, database):
        if statement.startswith('SELECT id FROM public.accounts '):
            return WORKSPACE_ID
        return ''

    def test_setup_scopes_sql_and_keeps_credentials_out_of_discovery(self):
        observability.setup(WORKSPACE_SLUG, METRICS_TARGET)
        lookup, provision = self.sql.call_args_list
        self.assertIn(f"status_slug = '{WORKSPACE_SLUG}'", lookup.args[0])
        self.assertEqual(lookup.kwargs['database'], 'pulse')
        self.assertEqual(provision.kwargs['database'], 'pulse')
        self.assertIn(WORKSPACE_ID, provision.args[0])
        self.assertNotIn('__PULSE_WORKSPACE_UUID__', provision.args[0])

        config = self.env_file.read_text()
        passwords = dict(line.split('=', 1) for line in config.splitlines())
        self.assertEqual(set(passwords), set(observability.PASSWORDS))
        for password in passwords.values():
            self.assertRegex(password, r'^[0-9a-f]{64}$')
            self.assertNotIn(password, self.output.getvalue())
        self.assertIn(passwords['PULSE_GRAFANA_DB_PASSWORD'], provision.args[0])
        self.assertNotIn(passwords['PULSE_GRAFANA_ADMIN_PASSWORD'], provision.args[0])
        self.assertEqual(stat.S_IMODE(self.local.stat().st_mode), 0o700)
        self.assertEqual(stat.S_IMODE(self.env_file.stat().st_mode), 0o600)

        targets = self.discovery / 'targets.json'
        self.assertEqual(json.loads(targets.read_text()), [{'targets': [METRICS_TARGET]}])
        self.assertEqual(stat.S_IMODE(targets.stat().st_mode), 0o644)
        observability.setup(WORKSPACE_SLUG, 'host.docker.internal:9200')
        self.assertEqual(self.env_file.read_text(), config)
        self.assertEqual(json.loads(targets.read_text()), [{'targets': ['host.docker.internal:9200']}])

    def test_unsafe_or_unknown_workspace_does_not_provision(self):
        with self.assertRaisesRegex(ValueError, 'workspace slug'):
            observability.setup("demo'; SELECT 1;--", METRICS_TARGET)
        self.sql.assert_not_called()
        self.sql.side_effect = None
        self.sql.return_value = ''
        with self.assertRaisesRegex(RuntimeError, 'No Pulse workspace'):
            observability.setup('missing-workspace', METRICS_TARGET)
        self.assertEqual(self.sql.call_count, 1)
        self.assertFalse(self.local.exists())

    def test_group_readable_credentials_are_preserved_and_refused(self):
        self.local.mkdir(mode=0o700)
        original = 'user-managed content\n'
        self.env_file.write_text(original)
        self.env_file.chmod(0o640)
        with self.assertRaisesRegex(RuntimeError, 'private regular file'):
            observability.setup(WORKSPACE_SLUG, METRICS_TARGET)
        self.assertEqual(self.env_file.read_text(), original)
        self.assertEqual(self.sql.call_count, 1)

    def test_compose_uses_observability_directory_and_the_private_env_file(self):
        observability.setup(WORKSPACE_SLUG, METRICS_TARGET)
        caller_env = dict.fromkeys((*observability.PASSWORDS, 'DOCKER_HOST', 'COMPOSE_PROJECT_NAME'), 'ignored')
        with patch.dict(os.environ, caller_env), patch.object(observability.subprocess, 'run') as run:
            observability.compose('check')
        command = run.call_args.args[0]
        self.assertEqual(command[command.index('--project-directory') + 1], str(observability.CONFIG))
        self.assertEqual(command[command.index('--env-file') + 1], str(self.env_file))
        self.assertEqual(command[-2:], ['config', '--quiet'])
        self.assertTrue(caller_env.keys().isdisjoint(run.call_args.kwargs['env']))

    def test_up_transfers_configs_and_recreates_only_the_service_with_changed_config(self):
        observability.setup(WORKSPACE_SLUG, METRICS_TARGET)
        with patch.object(observability.subprocess, 'run') as run:
            observability.compose('up')
            first = run.call_args.kwargs['env']
            observability.setup(WORKSPACE_SLUG, 'host.docker.internal:9200')
            observability.compose('up')
            second = run.call_args.kwargs['env']
        self.assertIn('host.docker.internal:9200', second['PULSE_OBS_PROMETHEUS_TARGETS'])
        self.assertIn('$PULSE_GRAFANA_DB_PASSWORD', second['PULSE_OBS_GRAFANA_DATASOURCES'])
        self.assertNotEqual(first['PULSE_OBS_PROMETHEUS_REVISION'], second['PULSE_OBS_PROMETHEUS_REVISION'])
        self.assertEqual(first['PULSE_OBS_GRAFANA_REVISION'], second['PULSE_OBS_GRAFANA_REVISION'])
