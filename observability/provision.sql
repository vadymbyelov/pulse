-- Render the two validated placeholders in the local setup command and apply
-- this transaction as the Pulse PostgreSQL administrator.
BEGIN;
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '15s';
SET LOCAL search_path = pg_catalog;
-- The administrator runs this private transaction with a generated credential.
SET LOCAL log_statement = 'none';
SET LOCAL log_min_duration_statement = -1;
SET LOCAL log_min_error_statement = 'panic';
SELECT pg_advisory_xact_lock(77331483, 498016);

DO $provision$
DECLARE
    workspace_id constant uuid := '__PULSE_WORKSPACE_UUID__';
    reader_password constant text := '__PULSE_GRAFANA_PASSWORD__';
    reader_oid oid;
    view_oid oid;
BEGIN
    IF current_database() <> 'pulse' THEN
        RAISE EXCEPTION 'Provision Grafana in the pulse database';
    END IF;
    IF reader_password !~ '^[0-9a-f]{64}$' THEN
        RAISE EXCEPTION 'Expected the generated Grafana reader credential';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM public.accounts WHERE id = workspace_id) THEN
        RAISE EXCEPTION 'The selected Pulse workspace does not exist';
    END IF;

    SELECT oid INTO reader_oid FROM pg_roles WHERE rolname = 'pulse_grafana';
    IF NOT FOUND THEN
        EXECUTE format(
            'CREATE ROLE pulse_grafana LOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS PASSWORD %L',
            reader_password
        );
        COMMENT ON ROLE pulse_grafana IS 'Pulse local observability reader';
        SELECT oid INTO STRICT reader_oid FROM pg_roles WHERE rolname = 'pulse_grafana';
    ELSE
        IF NOT EXISTS (
            SELECT 1 FROM pg_roles
            WHERE oid = reader_oid
              AND rolcanlogin AND NOT rolinherit AND NOT rolsuper
              AND NOT rolcreatedb AND NOT rolcreaterole AND NOT rolreplication AND NOT rolbypassrls
              AND shobj_description(oid, 'pg_authid') = 'Pulse local observability reader'
        ) OR EXISTS (
            SELECT 1 FROM pg_auth_members WHERE member = reader_oid OR roleid = reader_oid
        ) THEN
            RAISE EXCEPTION 'The existing pulse_grafana role is not a dedicated reader';
        END IF;
        EXECUTE format('ALTER ROLE pulse_grafana PASSWORD %L', reader_password);
    END IF;

    IF to_regnamespace('pulse_observability') IS NULL THEN
        CREATE SCHEMA pulse_observability;
        COMMENT ON SCHEMA pulse_observability IS 'Pulse local observability';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM pg_namespace
        WHERE nspname = 'pulse_observability'
          AND pg_get_userbyid(nspowner) = current_user
          AND obj_description(oid, 'pg_namespace') = 'Pulse local observability'
          AND NOT EXISTS (
              SELECT 1 FROM aclexplode(nspacl)
              WHERE privilege_type = 'CREATE' AND grantee <> nspowner
          )
    ) THEN
        RAISE EXCEPTION 'The existing pulse_observability schema is not dedicated to Pulse observability';
    END IF;

    EXECUTE format($view$
        CREATE OR REPLACE VIEW pulse_observability.incidents WITH (security_barrier = true) AS
        SELECT i.id AS incident_id, m.name AS monitor, i.started_at, i.resolved_at
        FROM public.incidents AS i
        JOIN public.monitors AS m ON m.id = i.monitor_id
        WHERE m.account_id = %L::uuid
        ORDER BY (i.resolved_at IS NULL) DESC, i.started_at DESC, i.id DESC
        LIMIT 100
    $view$, workspace_id);
    view_oid := 'pulse_observability.incidents'::regclass;

    -- Include effective privileges inherited through PUBLIC and column grants.
    -- Catalog and information_schema metadata remain available for the driver.
    IF has_database_privilege(reader_oid, current_database(), 'CREATE, TEMPORARY')
       OR EXISTS (
           SELECT 1 FROM pg_namespace
           WHERE nspname NOT IN ('pg_catalog', 'information_schema')
             AND nspname !~ '^pg_'
             AND has_schema_privilege(reader_oid, oid, 'CREATE')
       )
       OR EXISTS (
           SELECT 1 FROM pg_class AS relation
           JOIN pg_namespace AS namespace ON namespace.oid = relation.relnamespace
           WHERE namespace.nspname NOT IN ('pg_catalog', 'information_schema')
             AND namespace.nspname !~ '^pg_'
             AND CASE
                 WHEN relation.relkind IN ('r', 'p', 'v', 'm', 'f') THEN (
                     has_table_privilege(reader_oid, relation.oid, 'INSERT, UPDATE, DELETE, TRUNCATE, REFERENCES, TRIGGER, MAINTAIN')
                     OR has_any_column_privilege(reader_oid, relation.oid, 'INSERT, UPDATE, REFERENCES')
                     OR (relation.oid <> view_oid AND has_any_column_privilege(reader_oid, relation.oid, 'SELECT'))
                 )
                 WHEN relation.relkind = 'S' THEN
                     has_sequence_privilege(reader_oid, relation.oid, 'USAGE, SELECT, UPDATE')
                 ELSE false
             END
       )
       OR has_any_column_privilege(reader_oid, view_oid, 'SELECT WITH GRANT OPTION')
       OR EXISTS (
           SELECT 1 FROM pg_class AS relation
           CROSS JOIN LATERAL aclexplode(relation.relacl) AS grant_entry
           WHERE relation.oid = view_oid
             AND grant_entry.grantee NOT IN (reader_oid, relation.relowner)
       ) OR EXISTS (
           SELECT 1 FROM pg_class
           WHERE oid = view_oid AND pg_get_userbyid(relowner) <> current_user
       ) OR EXISTS (
           SELECT 1 FROM pg_attribute AS column_info
           CROSS JOIN LATERAL aclexplode(column_info.attacl) AS grant_entry
           WHERE column_info.attrelid = view_oid
             AND grant_entry.grantee <> reader_oid
       ) THEN
        RAISE EXCEPTION 'The database or incident view has unexpected privileges';
    END IF;

    GRANT CONNECT ON DATABASE pulse TO pulse_grafana;
    GRANT USAGE ON SCHEMA pulse_observability TO pulse_grafana;
    GRANT SELECT ON pulse_observability.incidents TO pulse_grafana;
END
$provision$;
COMMIT;
