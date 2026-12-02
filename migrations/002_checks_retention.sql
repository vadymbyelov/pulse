-- Maintenance deletes oldest expired observations across every monitor.
-- The existing (monitor_id, checked_at) index serves each monitor's charts;
-- this separate index serves the global retention cutoff and batch ordering.
CREATE INDEX checks_expiry ON checks(checked_at,id);
