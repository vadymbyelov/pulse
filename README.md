# Pulse

A service monitoring and incident dashboard built with Go and PostgreSQL.
The repository currently contains project guidance; application code and the
Pulse database have not been created yet.

## First-version scope

Provide account login, HTTP monitors, scheduled checks, uptime and latency charts,
incident history, live browser updates, and a public status page. Run checks from
one location with a small, fixed set of settings.

The demo should make a sample HTTP service fail, detect the outage, open an
incident, update the public status page, and record recovery when the service
returns. Keep the dashboard and its database running throughout the demo.

## Grafana and Prometheus demo

The optional [local observability stack](observability/README.md) mirrors Pulse's
latest incidents in Grafana and charts check failures and latency from Prometheus.

## Local PostgreSQL

Use the existing PostgreSQL instance managed by
[`../taurus_docker`](../taurus_docker/README.md). Go runs locally on macOS;
PostgreSQL runs in Docker on the dedicated `taurus` Colima profile.

Use the existing lifecycle scripts:

```sh
~/bin/colima_start   # Start Colima and PostgreSQL, then check status.
~/bin/colima_stop    # Stop PostgreSQL and its Colima VM, preserving data.
```

Run these scripts as commands, rather than sourcing them, because they change
working directory internally. Stopping this VM also stops database access for
Taurus and any other applications sharing it.

From the Pulse repository, inspect status and recent database logs with:

```sh
../taurus_docker/pg status
../taurus_docker/dc logs --tail 50 postgres
```

The instance binds to `127.0.0.1`, with port `5432` by default. The actual port is
controlled by `POSTGRES_PORT` in `../taurus_docker/.env`.

## Planned application database

Create a dedicated `pulse` database owned by a non-superuser `pulse_app` login
when implementing persistence. Keep Pulse migrations and test data separate
from the existing `taurus_research` database and `taurus_app` account.

Supply Pulse connection settings through environment variables or a local
credential file. Keep passwords out of committed files, logs, and examples.
Document the exact configuration and migration commands alongside their
implementation. Database integration tests must use a separate test database.

The existing Taurus connection helper and password files target its research
account; they are not Pulse application credentials. The Taurus backup helper
also targets its research database; add a Pulse-specific backup procedure when
provisioning `pulse`.

## Contributor guidance

See [AGENTS.md](AGENTS.md) for the proposed source layout, Go conventions,
build and test commands, and pull request expectations. PostgreSQL is the
selected database for the persistence layer described there.
