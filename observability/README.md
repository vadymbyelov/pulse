# Local Grafana and Prometheus demo

Pulse runs the checks and records incidents in PostgreSQL. Grafana reads those
same records through a view scoped to one workspace. Prometheus separately
scrapes Pulse's existing process metrics. A short outage can appear in the
incident history even when it falls between metric scrapes.

## First-time setup and start

Start the existing Taurus Colima PostgreSQL service, then run `make dev` and
`make demo` from Pulse in separate terminals. The optional stack runs as a
separate Docker Compose project in the same Colima context. Grafana uses a
dedicated database login with access to the incident view. Keep the workspace's
normal Pulse database credentials out of Grafana.

1. Sign in to the intended demo workspace in Pulse. In **Status page**, copy the
   final segment of the `/status/<slug>` link. Publishing the status page is
   unnecessary.
2. From the Pulse directory, run the following, replacing `<slug>` with that value.

   ```sh
   python3 -B scripts/observability.py setup --workspace '<slug>'
   python3 -B scripts/observability.py up
   ```

3. Open `http://127.0.0.1:3000/d/pulse-incidents/pulse-incidents`. Sign in as
   `admin` using the value of `PULSE_GRAFANA_ADMIN_PASSWORD` in the private
   `.local/observability/compose.env`. Setup preserves existing generated
   credentials. Grafana uses the generated admin password on its first start.

Rerunning setup with a different workspace slug replaces the scope of the
Grafana view. The dashboard reads from the newly selected workspace after its
next refresh.

Both container web ports bind to loopback. `PULSE_GRAFANA_PORT` and
`PULSE_PROMETHEUS_PORT` can override `3000` and `9090` when running the script.
Grafana connects to `postgres:5432` on `taurus-docker_default`. Set
`PULSE_POSTGRES_NETWORK` if your existing Taurus Compose network has a different name.
Prometheus scrapes `host.docker.internal:9108`. If your Colima setup requires a
different host alias or port, rerun setup with `--metrics-target HOST:PORT`,
then run `up` to apply the new configuration.
Keep the Pulse metrics listener on loopback for this demo.

Docker Compose transfers the configuration to the containers. The Colima VM can
run the stack with its existing filesystem mounts.

## Verify the demo

- Open `http://127.0.0.1:9090/targets` and check that the `pulse` target is **Up**.
- On Pulse's **Incidents** page, expand **Demo service controls** below the
  incident list and add or resume the Demo API monitor if needed.
  Select **Cause outage**. After a scheduled check opens the incident, verify
  that Grafana shows the same monitor, start time, and **Ongoing** status.
- Select **Restore service**. After the recovery check, verify that the same
  row shows **Resolved** and matches Pulse's recovery timestamp. The Grafana
  table refreshes every five seconds and lists the latest 100 incidents,
  ongoing first. Its date range remains independent of the charts' time picker.

## Status, stop, and restart

After setup, the signed-in Pulse **Status page** has **Start**, **Stop**, and
**Open Grafana dashboard** when Pulse was launched via `make dev` on loopback.
The dashboard link uses port `3000` unless Pulse was started with a
`PULSE_GRAFANA_PORT` override. To disable the browser controls, start Pulse with
`PULSE_OBSERVABILITY_CONTROLS=0 make dev`.

Run these commands from the Pulse directory:

```sh
python3 -B scripts/observability.py status  # Show both containers
python3 -B scripts/observability.py down    # Stop Grafana and Prometheus
python3 -B scripts/observability.py up      # Start them again
```

To restart the stack, run `down` followed by `up`. This keeps the named volumes
and leaves Pulse and PostgreSQL running. Run `setup` again only when changing
the workspace or the Prometheus target.
