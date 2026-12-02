-- CloudBurrow's google_plan_management (#2317): AlloyDB's query plan
-- management's views and functions (query-plan-management, read
-- 2026-12-01). The plan repository is the preloaded library's shared
-- memory (_tracked_plans); the managed plans are this database's
-- managed_plans table, which steering reads.
\echo Use "CREATE EXTENSION google_plan_management" to load this file. \quit

DO $$
BEGIN
	IF coalesce(current_setting('google_plan_management.enabled', true), 'off') <> 'on' THEN
		RAISE EXCEPTION 'extension "google_plan_management" is not enabled on this instance'
			USING ERRCODE = 'object_not_in_prerequisite_state',
				HINT = 'Set the database flag google_plan_management.enabled to on.';
	END IF;
	-- "Grant google_plan_management_role to users of the database who want
	-- to use query plan management and manage query plans."
	IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'google_plan_management_role') THEN
		CREATE ROLE google_plan_management_role NOLOGIN;
	END IF;
	IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'alloydbsuperuser') THEN
		GRANT google_plan_management_role TO alloydbsuperuser WITH ADMIN OPTION;
	END IF;
END
$$;

REVOKE ALL ON SCHEMA google_plan_management FROM PUBLIC;
GRANT USAGE ON SCHEMA google_plan_management TO google_plan_management_role;

-- This database's approved and denied plans: config_mask is the planner
-- settings the plan was tracked under, which steering plans with first.
CREATE TABLE google_plan_management.managed_plans (
	logical_query_id numeric NOT NULL,
	plan_id numeric NOT NULL,
	user_id oid NOT NULL,
	status text NOT NULL CHECK (status IN ('approved', 'denied')),
	config_mask int,
	PRIMARY KEY (logical_query_id, plan_id)
);
SELECT pg_catalog.pg_extension_config_dump('google_plan_management.managed_plans', '');
REVOKE ALL ON google_plan_management.managed_plans FROM PUBLIC;

CREATE FUNCTION google_plan_management._tracked_plans(
	OUT db_id oid, OUT user_id oid, OUT logical_query_id numeric, OUT plan_id numeric,
	OUT query text, OUT plan text, OUT total_execution_time float8, OUT num_executions bigint,
	OUT creation_time timestamptz, OUT last_used_time timestamptz, OUT config_mask int)
RETURNS SETOF record
AS 'MODULE_PATHNAME', 'qpm_tracked_plans'
LANGUAGE C STRICT VOLATILE;

CREATE FUNCTION google_plan_management._invalidate()
RETURNS void
AS 'MODULE_PATHNAME', 'qpm_invalidate'
LANGUAGE C STRICT VOLATILE;

CREATE VIEW google_plan_management.tracked_plans_view AS
SELECT t.db_id, d.datname AS db_name, t.user_id, r.rolname AS user_name,
	t.logical_query_id, t.plan_id, t.query, t.plan,
	t.total_execution_time, t.num_executions, t.creation_time, t.last_used_time
FROM google_plan_management._tracked_plans() t
	LEFT JOIN pg_catalog.pg_database d ON d.oid = t.db_id
	LEFT JOIN pg_catalog.pg_roles r ON r.oid = t.user_id;

CREATE VIEW google_plan_management.managed_plans_view AS
SELECT d.oid AS db_id, d.datname AS db_name, m.user_id, r.rolname AS user_name,
	m.logical_query_id, m.plan_id, m.status
FROM google_plan_management.managed_plans m
	CROSS JOIN pg_catalog.pg_database d
	LEFT JOIN pg_catalog.pg_roles r ON r.oid = m.user_id
WHERE d.datname = pg_catalog.current_database();

-- update_plan_status sets a tracked plan of this database approved or
-- denied, or deletes a managed plan. UNVERIFIED: Google's return type and
-- the wording of its errors (query-plan-management shows neither;
-- re-read 2026-12-01).
CREATE FUNCTION google_plan_management.update_plan_status(query_id numeric, plan_id numeric, status text)
RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
	s text := lower(btrim(status));
	uid oid;
	mask int;
BEGIN
	IF query_id IS NULL OR plan_id IS NULL OR s IS NULL THEN
		RAISE EXCEPTION 'query ID, plan ID and status must not be null' USING ERRCODE = 'null_value_not_allowed';
	END IF;
	s := CASE s WHEN 'approve' THEN 'approved' WHEN 'approved' THEN 'approved'
		WHEN 'deny' THEN 'denied' WHEN 'denied' THEN 'denied' WHEN 'delete' THEN 'delete' END;
	IF s IS NULL THEN
		RAISE EXCEPTION 'invalid plan status "%"', status
			USING ERRCODE = 'invalid_parameter_value', HINT = 'The status is approved, denied or delete.';
	END IF;
	IF s = 'delete' THEN
		DELETE FROM google_plan_management.managed_plans m
			WHERE m.logical_query_id = query_id AND m.plan_id = update_plan_status.plan_id;
		IF NOT FOUND THEN
			RAISE EXCEPTION 'plan % of query % is not a managed plan', plan_id, query_id
				USING ERRCODE = 'no_data_found';
		END IF;
	ELSE
		SELECT t.user_id, t.config_mask INTO uid, mask
			FROM google_plan_management._tracked_plans() t
			WHERE t.db_id = (SELECT oid FROM pg_database WHERE datname = current_database())
				AND t.logical_query_id = query_id AND t.plan_id = update_plan_status.plan_id
			ORDER BY t.creation_time LIMIT 1;
		IF NOT FOUND THEN
			SELECT m.user_id, m.config_mask INTO uid, mask
				FROM google_plan_management.managed_plans m
				WHERE m.logical_query_id = query_id AND m.plan_id = update_plan_status.plan_id;
			IF NOT FOUND THEN
				RAISE EXCEPTION 'plan % of query % is not tracked in database "%"', plan_id, query_id, current_database()
					USING ERRCODE = 'no_data_found',
						HINT = 'Find the query''s logical_query_id and plan_id in google_plan_management.tracked_plans_view.';
			END IF;
		END IF;
		INSERT INTO google_plan_management.managed_plans AS m VALUES (query_id, plan_id, uid, s, mask)
			ON CONFLICT ON CONSTRAINT managed_plans_pkey DO UPDATE SET status = excluded.status;
	END IF;
	PERFORM google_plan_management._invalidate();
END
$$;

CREATE FUNCTION google_plan_management.approve_plan(query_id numeric, plan_id numeric)
RETURNS void
LANGUAGE sql SECURITY DEFINER SET search_path = pg_catalog, pg_temp
AS $$ SELECT google_plan_management.update_plan_status(query_id, plan_id, 'approved') $$;

CREATE FUNCTION google_plan_management.deny_plan(query_id numeric, plan_id numeric)
RETURNS void
LANGUAGE sql SECURITY DEFINER SET search_path = pg_catalog, pg_temp
AS $$ SELECT google_plan_management.update_plan_status(query_id, plan_id, 'denied') $$;

REVOKE ALL ON ALL FUNCTIONS IN SCHEMA google_plan_management FROM PUBLIC;
GRANT EXECUTE ON FUNCTION google_plan_management.approve_plan(numeric, numeric),
	google_plan_management.deny_plan(numeric, numeric),
	google_plan_management.update_plan_status(numeric, numeric, text),
	google_plan_management._tracked_plans() TO google_plan_management_role;
GRANT SELECT ON google_plan_management.tracked_plans_view, google_plan_management.managed_plans_view
	TO google_plan_management_role;
