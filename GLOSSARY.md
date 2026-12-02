# Pulse glossary

- **Monitor** — An account-owned configuration for checking an HTTP URL on a schedule. It sets the interval, timeout, and public visibility.
- **Check** — One attempt to reach a monitor’s URL. The recorded result includes the time, success or failure, duration, and HTTP status when a response arrived.
- **Monitor state** — `pending` before the first recorded check, `up` after a successful check, or `down` after a failed check. Pausing a monitor suspends scheduled checks.
- **Incident** — A period of failure for one monitor. The first failed check opens it, and the next successful check resolves it. Subsequent failures during an open incident preserve its original start time and cause.
- **Uptime** — The percentage of recorded checks that succeeded within a time window. Time without checks contributes no observations.
- **Response time (latency)** — How long a check took, measured in milliseconds. The dashboard’s response-time chart averages successful checks.
- **Public status page** — The account’s unauthenticated page showing the health and incident history of monitors marked public.
