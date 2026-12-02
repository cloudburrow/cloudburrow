-- CloudBurrow's external_search_fdw 1.0 (#2317): a read-only foreign data
-- wrapper over Elasticsearch, OpenSearch and Solr (elastic-search,
-- opensearch, solr-search, read 2026-12-01).
\echo Use "CREATE EXTENSION external_search_fdw" to load this file. \quit

CREATE FUNCTION external_search_fdw_handler() RETURNS fdw_handler
	AS 'MODULE_PATHNAME' LANGUAGE C STRICT;

CREATE FUNCTION external_search_fdw_validator(text[], oid) RETURNS void
	AS 'MODULE_PATHNAME' LANGUAGE C STRICT;

CREATE FOREIGN DATA WRAPPER external_search_fdw
	HANDLER external_search_fdw_handler
	VALIDATOR external_search_fdw_validator;

-- A foreign table's metadata column: each document's id, its relevance
-- score and the search it answered, opaque to the user.
CREATE SCHEMA external_search_fdw_schema;
CREATE DOMAIN external_search_fdw_schema.OpaqueMetadata AS jsonb;

-- metadata <@> 'QUERY' is the search (Lucene syntax, or Query DSL in
-- JSON) a scan sends to the backend, and each row's relevance score for
-- it. C, so that the planner sees the operator rather than an inlined body.
CREATE FUNCTION external_search_fdw_schema.search_score(external_search_fdw_schema.OpaqueMetadata, text)
	RETURNS double precision
	AS 'MODULE_PATHNAME', 'external_search_score' LANGUAGE C IMMUTABLE STRICT PARALLEL SAFE;

CREATE OPERATOR <@> (
	LEFTARG = external_search_fdw_schema.OpaqueMetadata,
	RIGHTARG = text,
	FUNCTION = external_search_fdw_schema.search_score
);

GRANT USAGE ON SCHEMA external_search_fdw_schema TO PUBLIC;

-- The wrapper is the bootstrap superuser's, as a trusted extension's
-- objects are: its creator and alloydbsuperuser's members make servers.
DO $$
BEGIN
	EXECUTE format('GRANT USAGE ON FOREIGN DATA WRAPPER external_search_fdw TO %I', session_user);
	IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'alloydbsuperuser') THEN
		GRANT USAGE ON FOREIGN DATA WRAPPER external_search_fdw TO alloydbsuperuser;
	END IF;
END
$$;
