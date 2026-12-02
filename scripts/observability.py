#!/usr/bin/env python3
"""Set up Pulse's local, workspace-scoped Grafana and Prometheus demo."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import stat
import subprocess
import sys
import tempfile
from urllib.parse import urlsplit
from uuid import UUID

from database import ROOT, TAURUS, private_write, sql


CONFIG = ROOT / 'observability'
LOCAL = ROOT / '.local' / 'observability'
ENV_FILE = LOCAL / 'compose.env'
DISCOVERY = LOCAL / 'discovery'
PASSWORDS = ('PULSE_GRAFANA_DB_PASSWORD', 'PULSE_GRAFANA_ADMIN_PASSWORD')


def metrics_target(value):
    try:
        parts = urlsplit('//' + value)
        if (parts.hostname and parts.port and not parts.username and not parts.password
                and not (parts.path or parts.query or parts.fragment)
                and re.fullmatch(r'[A-Za-z0-9.\[\]:_-]+', value)):
            return value
    except ValueError:
        pass
    raise argparse.ArgumentTypeError('Expected a metrics hostname and port, such as host.docker.internal:9108.')


def private_file(path):
    info = path.lstat()
    if not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o077:
        raise RuntimeError(f'{path.name} must be a private regular file owned by the current user.')


def setup(slug, target):
    if not re.fullmatch(r'[A-Za-z0-9_-]{1,128}', slug):
        raise ValueError('Use the workspace slug from the Pulse status page URL.')
    account = sql(f"SELECT id FROM public.accounts WHERE status_slug = '{slug}';", database='pulse')
    if not account:
        raise RuntimeError('No Pulse workspace matches that status page slug.')
    account = str(UUID(account))

    LOCAL.mkdir(mode=0o700, parents=True, exist_ok=True)
    info = LOCAL.lstat()
    if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o077:
        raise RuntimeError('The local observability directory must be private and owned by the current user.')
    try:
        private_write(ENV_FILE, ''.join(f'{key}={secrets.token_hex(32)}\n' for key in PASSWORDS))
    except FileExistsError:
        pass
    private_file(ENV_FILE)
    rows = dict(line.split('=', 1) for line in ENV_FILE.read_text().splitlines())
    if set(rows) != set(PASSWORDS) or any(not re.fullmatch(r'[0-9a-f]{64}', value) for value in rows.values()):
        raise RuntimeError('The local observability credentials file is invalid.')

    statement = (CONFIG / 'provision.sql').read_text()
    statement = statement.replace('__PULSE_WORKSPACE_UUID__', account)
    statement = statement.replace('__PULSE_GRAFANA_PASSWORD__', rows[PASSWORDS[0]])
    sql(statement, database='pulse')

    DISCOVERY.mkdir(mode=0o755, exist_ok=True)
    if DISCOVERY.is_symlink() or not DISCOVERY.is_dir():
        raise RuntimeError('The local Prometheus discovery path must be a directory.')
    # Keep target changes atomic on the host. Compose transfers the file on up.
    content = json.dumps([{'targets': [target]}]) + '\n'
    with tempfile.NamedTemporaryFile(mode='w', dir=DISCOVERY, delete=False) as stream:
        pending = Path(stream.name)
        try:
            stream.write(content)
            stream.close()
            pending.chmod(0o644)
            pending.replace(DISCOVERY / 'targets.json')
        finally:
            pending.unlink(missing_ok=True)
    print('Grafana’s workspace view and local observability configuration are ready.')


def compose(command):
    target_file = DISCOVERY / 'targets.json'
    if not ENV_FILE.exists() or (command in {'up', 'check'} and not target_file.is_file()):
        raise RuntimeError('Run observability.py setup --workspace <status-page-slug> first.')
    private_file(ENV_FILE)
    environment = os.environ.copy()
    for key in (*PASSWORDS, 'DOCKER_HOST', 'DOCKER_CONTEXT', 'DOCKER_TLS_VERIFY', 'DOCKER_CERT_PATH',
                'COMPOSE_FILE', 'COMPOSE_PROJECT_NAME', 'COMPOSE_ENV_FILES'):
        environment.pop(key, None)
    environment['DOCKER_CONFIG'] = str(TAURUS / '.local' / 'docker')
    environment['COLIMA_HOME'] = str(TAURUS / '.local' / 'colima')
    if command in {'up', 'check'}:
        configs = {
            'PROMETHEUS': {'CONFIG': CONFIG / 'prometheus.yml', 'TARGETS': target_file},
            'GRAFANA': {
                'DATASOURCES': CONFIG / 'grafana/provisioning/datasources/pulse.yaml',
                'PROVIDER': CONFIG / 'grafana/provisioning/dashboards/default.yaml',
                'DASHBOARD': CONFIG / 'grafana/dashboards/pulse-incidents.json',
            },
        }
        for service, files in configs.items():
            contents = {key: path.read_text() for key, path in files.items()}
            environment.update({f'PULSE_OBS_{service}_{key}': value for key, value in contents.items()})
            # Compose hashes service labels to decide whether to recreate containers.
            environment[f'PULSE_OBS_{service}_REVISION'] = hashlib.sha256(
                json.dumps(contents, sort_keys=True).encode()).hexdigest()
    prefix = ['docker', '--context', 'colima-taurus', 'compose', '--project-directory', str(CONFIG),
              '--project-name', 'pulse-observability', '--env-file', str(ENV_FILE),
              '--file', str(CONFIG / 'compose.yaml')]
    actions = {'up': ['up', '-d'], 'down': ['down'], 'status': ['ps'], 'check': ['config', '--quiet']}
    subprocess.run(prefix + actions[command], env=environment, check=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    subcommands = parser.add_subparsers(dest='command', required=True)
    provision = subcommands.add_parser('setup', help='configure the incident view and local credentials')
    provision.add_argument('--workspace', required=True, help='slug from the workspace’s Pulse status page')
    provision.add_argument('--metrics-target', type=metrics_target, default='host.docker.internal:9108')
    for command in ('up', 'down', 'status', 'check'):
        subcommands.add_parser(command)
    args = parser.parse_args()
    try:
        if args.command == 'setup':
            setup(args.workspace, args.metrics_target)
        else:
            compose(args.command)
    except (OSError, ValueError, RuntimeError, subprocess.SubprocessError) as error:
        print(f'ERROR: {error}', file=sys.stderr)
        return 1
    return 0


if __name__ == '__main__':
    sys.exit(main())
