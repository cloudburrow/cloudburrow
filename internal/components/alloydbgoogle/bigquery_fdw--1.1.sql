-- CloudBurrow's bigquery_fdw 1.1 (#2317): a read-only foreign data wrapper
-- over the instance's own BigQuery (configure-access-real-time-data).
\echo Use "CREATE EXTENSION bigquery_fdw" to load this file. \quit

DO $$
BEGIN
	IF coalesce(current_setting('bigquery_fdw.enabled', true), 'on') <> 'on' THEN
		RAISE EXCEPTION 'extension "bigquery_fdw" is not enabled on this instance'
			USING ERRCODE = 'object_not_in_prerequisite_state',
				HINT = 'Set the database flag bigquery_fdw.enabled to on.';
	END IF;
END
$$;

CREATE FUNCTION bigquery_fdw_handler() RETURNS fdw_handler
	AS 'MODULE_PATHNAME' LANGUAGE C STRICT;

CREATE FUNCTION bigquery_fdw_validator(text[], oid) RETURNS void
	AS 'MODULE_PATHNAME' LANGUAGE C STRICT;

CREATE FOREIGN DATA WRAPPER bigquery_fdw
	HANDLER bigquery_fdw_handler
	VALIDATOR bigquery_fdw_validator;

-- The wrapper is the bootstrap superuser's, as a trusted extension's
-- objects are: its creator and alloydbsuperuser's members make servers.
DO $$
BEGIN
	EXECUTE format('GRANT USAGE ON FOREIGN DATA WRAPPER bigquery_fdw TO %I', session_user);
	IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'alloydbsuperuser') THEN
		GRANT USAGE ON FOREIGN DATA WRAPPER bigquery_fdw TO alloydbsuperuser;
	END IF;
END
$$;
