-- CloudBurrow's google_ml_integration 1.6.5 (#2285): AlloyDB AI's SQL
-- surface as Google documents it (docs.cloud.google.com/alloydb/docs/
-- reference/model-endpoint, ai/register-model-endpoint, ai/work-with-
-- embeddings, ai/invoke-predictions, ai/evaluate-semantic-queries-ai-
-- operators, ai/analyze-sentiment, ai/summarize-content, read 2026-11-29).
-- Every model call goes through google_ml.cloudburrow_post to CloudBurrow's
-- AlloyDB model gateway (cloudburrow.ml_gateway), which answers Vertex AI
-- URLs from the instance's local Agent Platform models, calls only
-- endpoints on this machine or its private networks, and never calls Google.
-- CloudBurrow's own code (Apache-2.0).

\echo Use "CREATE EXTENSION google_ml_integration" to load this file. \quit

CREATE SCHEMA google_ml;
CREATE SCHEMA ai;

-- The transport (google_ml_http.c).
CREATE FUNCTION google_ml.cloudburrow_post(url text, headers text[], body text, timeout_ms integer,
    OUT status integer, OUT response text)
  AS 'MODULE_PATHNAME', 'google_ml_cloudburrow_post' LANGUAGE C VOLATILE;

-- The registry: the models create_model registers and the secrets
-- create_sm_secret names, per database.
CREATE TABLE google_ml.model_info_table (
  model_id varchar(100) PRIMARY KEY,
  model_request_url text,
  model_provider text NOT NULL,
  model_type text NOT NULL,
  model_qualified_name text,
  model_auth_type text,
  model_auth_id varchar(100),
  generate_headers_fn text,
  model_in_transform_fn text,
  model_out_transform_fn text,
  model_batch_in_transform_fn text,
  model_batch_out_transform_fn text,
  create_time timestamptz NOT NULL DEFAULT now(),
  update_time timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE google_ml.secret_info_table (
  secret_id varchar(100) PRIMARY KEY,
  secret_path text NOT NULL,
  create_time timestamptz NOT NULL DEFAULT now()
);

-- A setting, or dflt when it is not set.
CREATE FUNCTION google_ml._setting(name text, dflt text) RETURNS text
  LANGUAGE sql STABLE AS $$ SELECT coalesce(nullif(current_setting(name, true), ''), dflt) $$;

-- Whether a google_ml_integration flag is on (dflt when not set).
CREATE FUNCTION google_ml._on(flag text, dflt boolean) RETURNS boolean
  LANGUAGE sql STABLE AS $$
    SELECT lower(google_ml._setting('google_ml_integration.' || flag, CASE WHEN dflt THEN 'on' ELSE 'off' END))
      IN ('on', 'true', 'yes', '1')
  $$;

CREATE FUNCTION google_ml._require(flag text, dflt boolean, what text) RETURNS void
  LANGUAGE plpgsql STABLE AS $$
BEGIN
  IF NOT google_ml._on(flag, dflt) THEN
    RAISE EXCEPTION '% requires the google_ml_integration.% flag to be on', what, flag
      USING ERRCODE = 'feature_not_supported';
  END IF;
END $$;

-- The models registered for every cluster (reference/supported-ai-models
-- and the 1.6.5 release note of 2026-10-29): usable without create_model.
CREATE FUNCTION google_ml._preregistered() RETURNS TABLE (model_id varchar(100), model_provider text, model_type text, model_qualified_name text)
  LANGUAGE sql IMMUTABLE AS $$
  VALUES ('text-embedding-005'::varchar(100), 'google', 'text_embedding', 'text-embedding-005'),
         ('gemini-embedding-001', 'google', 'text_embedding', 'gemini-embedding-001'),
         ('text-multilingual-embedding-002', 'google', 'text_embedding', 'text-multilingual-embedding-002'),
         ('multimodalembedding', 'google', 'multimodal_embedding', 'multimodalembedding@001'),
         ('multimodalembedding@001', 'google', 'multimodal_embedding', 'multimodalembedding@001'),
         ('semantic-ranker-512', 'google', 'reranking', 'semantic-ranker-512@latest'),
         ('semantic-ranker-default-002', 'google', 'reranking', 'semantic-ranker-default-002'),
         ('semantic-ranker-default-003', 'google', 'reranking', 'semantic-ranker-default-003'),
         ('semantic-ranker-default-004', 'google', 'reranking', 'semantic-ranker-default-004'),
         ('semantic-ranker-fast-004', 'google', 'reranking', 'semantic-ranker-fast-004'),
         ('gemini-3.1-flash-lite', 'google', 'llm', 'gemini-3.1-flash-lite'),
         ('gemini-3.5-flash', 'google', 'llm', 'gemini-3.5-flash'),
         ('gemini-3.5-flash-lite', 'google', 'llm', 'gemini-3.5-flash-lite'),
         ('gemini-3.6-flash', 'google', 'llm', 'gemini-3.6-flash'),
         ('gemini-3.7-flash', 'google', 'llm', 'gemini-3.7-flash'),
         ('gemini-3.8-flash', 'google', 'llm', 'gemini-3.8-flash'),
         ('gemini-4-argon', 'google', 'llm', 'gemini-4-argon')
  $$;

-- The Vertex AI URL of a resource path (projects/..., publishers/...,
-- endpoints/...), in the cluster's project and region for a short one.
CREATE FUNCTION google_ml._vertex_url(path text, verb text) RETURNS text
  LANGUAGE plpgsql STABLE AS $$
DECLARE
  project text := google_ml._setting('cloudburrow.ml_project', '');
  region text := google_ml._setting('cloudburrow.ml_location', 'us-central1');
  p text := path;
  loc text;
BEGIN
  IF p LIKE 'publishers/%' OR p LIKE 'endpoints/%' THEN
    p := 'projects/' || project || '/locations/' || region || '/' || p;
  END IF;
  IF p NOT LIKE 'projects/%' THEN
    RETURN NULL;
  END IF;
  IF position(':' IN split_part(p, '/', array_length(string_to_array(p, '/'), 1))) = 0 THEN
    p := p || ':' || verb;
  END IF;
  loc := split_part(p, '/', 4);
  IF loc = 'global' THEN
    RETURN 'https://aiplatform.googleapis.com/v1/' || p;
  END IF;
  RETURN 'https://' || loc || '-aiplatform.googleapis.com/v1/' || p;
END $$;

-- The request URL of a model with built-in support (reference/model-endpoint).
CREATE FUNCTION google_ml.generate_model_request_url(provider_id text, model_type text, model_qualified_name text) RETURNS text
  LANGUAGE plpgsql STABLE AS $$
BEGIN
  IF provider_id = 'google' THEN
    CASE model_type
      WHEN 'llm' THEN
        RETURN google_ml._vertex_url('projects/' || google_ml._setting('cloudburrow.ml_project', '') ||
          '/locations/global/publishers/google/models/' || model_qualified_name, 'generateContent');
      WHEN 'reranking' THEN
        RETURN 'https://discoveryengine.googleapis.com/v1/projects/' || google_ml._setting('cloudburrow.ml_project', '') ||
          '/locations/global/rankingConfigs/default_ranking_config:rank';
      WHEN 'text_embedding', 'multimodal_embedding', 'generic' THEN
        RETURN google_ml._vertex_url('publishers/google/models/' || model_qualified_name, 'predict');
      ELSE RETURN NULL;
    END CASE;
  ELSIF provider_id = 'open_ai' AND model_type = 'text_embedding' THEN
    RETURN 'https://api.openai.com/v1/embeddings';
  ELSIF provider_id = 'anthropic' THEN
    RETURN 'https://api.anthropic.com/v1/messages';
  END IF;
  RETURN NULL;
END $$;

CREATE VIEW google_ml.model_info_view AS
  SELECT model_id, model_request_url, model_provider, model_type, model_qualified_name, model_auth_type, model_auth_id,
         generate_headers_fn, model_in_transform_fn, model_out_transform_fn, model_batch_in_transform_fn, model_batch_out_transform_fn
    FROM google_ml.model_info_table
  UNION ALL
  SELECT p.model_id, google_ml.generate_model_request_url(p.model_provider, p.model_type, p.model_qualified_name), p.model_provider,
         p.model_type, p.model_qualified_name, 'alloydb_service_agent_iam', NULL::varchar(100), NULL, NULL, NULL, NULL, NULL
    FROM google_ml._preregistered() p
   WHERE NOT EXISTS (SELECT 1 FROM google_ml.model_info_table t WHERE t.model_id = p.model_id);

-- A model as a call is made with: its row of model_info_view.
CREATE FUNCTION google_ml._model(id text, fallback_type text) RETURNS google_ml.model_info_view
  LANGUAGE plpgsql STABLE AS $$
DECLARE
  m google_ml.model_info_view;
BEGIN
  SELECT * INTO m FROM google_ml.model_info_view v WHERE v.model_id = id;
  IF FOUND THEN
    RETURN m;
  END IF;
  -- A Vertex AI resource path (reference/model-endpoint: "the model ID
  -- can be the full path"; ml_predict_row's endpoints and publishers).
  IF id LIKE 'projects/%' OR id LIKE 'publishers/%' OR id LIKE 'endpoints/%' THEN
    m.model_id := id;
    m.model_provider := 'google';
    m.model_type := CASE WHEN id LIKE '%/endpoints/%' OR id LIKE 'endpoints/%' THEN 'generic' ELSE coalesce(fallback_type, 'generic') END;
    m.model_qualified_name := regexp_replace(regexp_replace(id, '^.*/', ''), ':.*$', '');
    m.model_request_url := google_ml._vertex_url(id, CASE WHEN m.model_type = 'llm' THEN 'generateContent' ELSE 'predict' END);
    m.model_auth_type := 'alloydb_service_agent_iam';
    RETURN m;
  END IF;
  IF fallback_type IS NOT NULL THEN
    -- public.embedding: a Vertex AI embedding model by its name.
    m.model_id := id;
    m.model_provider := 'google';
    m.model_type := fallback_type;
    m.model_qualified_name := id;
    m.model_request_url := google_ml.generate_model_request_url('google', fallback_type, id);
    m.model_auth_type := 'alloydb_service_agent_iam';
    RETURN m;
  END IF;
  RAISE EXCEPTION 'model "%" does not exist', id USING ERRCODE = 'undefined_object';
END $$;

-- A model's qualified name (register-model-endpoint's Cohere example).
CREATE FUNCTION google_ml.model_qualified_name_of(model_id varchar(100)) RETURNS text
  LANGUAGE sql STABLE AS $$ SELECT (google_ml._model(model_id, NULL)).model_qualified_name $$;

-- Tells the gateway the database's registered models, for the
-- node/mlintegration/registered_models gauge. Never fails a registration.
CREATE FUNCTION google_ml._sync_models() RETURNS void
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  gw text := google_ml._setting('cloudburrow.ml_gateway', '');
  r record;
BEGIN
  IF gw = '' THEN
    RETURN;
  END IF;
  SELECT * INTO r FROM google_ml.cloudburrow_post(gw || '/models', ARRAY['Content-Type: application/json'],
    json_build_object('server', google_ml._setting('cloudburrow.ml_server', ''), 'database', current_database(),
      'models', coalesce((SELECT json_agg(json_build_object('model_id', model_id, 'provider', model_provider, 'model_type', model_type,
        'model_qualified_name', coalesce(model_qualified_name, ''))) FROM google_ml.model_info_table), '[]'::json))::text, 10000);
EXCEPTION WHEN OTHERS THEN
  RAISE DEBUG 'google_ml_integration: the model gateway was not told of the registration: %', SQLERRM;
END $$;

CREATE FUNCTION google_ml._check_fn(fn text, args text, what text) RETURNS void
  LANGUAGE plpgsql STABLE AS $$
BEGIN
  IF fn IS NOT NULL AND to_regprocedure(fn || '(' || args || ')') IS NULL THEN
    RAISE EXCEPTION '% function %(%) does not exist', what, fn, args USING ERRCODE = 'undefined_function';
  END IF;
END $$;

CREATE FUNCTION google_ml._check_model(m google_ml.model_info_table) RETURNS void
  LANGUAGE plpgsql STABLE AS $$
BEGIN
  IF m.model_id IS NULL OR m.model_id = '' THEN
    RAISE EXCEPTION 'model_id is required' USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF m.model_provider NOT IN ('google', 'open_ai', 'hugging_face', 'anthropic', 'custom') THEN
    RAISE EXCEPTION 'model_provider must be one of google, open_ai, hugging_face, anthropic and custom, not "%"', m.model_provider
      USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF m.model_type NOT IN ('text_embedding', 'multimodal_embedding', 'reranking', 'generic', 'llm', 'ts_forecasting') THEN
    RAISE EXCEPTION 'model_type must be one of text_embedding, multimodal_embedding, reranking, generic, llm and ts_forecasting, not "%"', m.model_type
      USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF m.model_type = 'generic' AND coalesce(m.model_in_transform_fn, m.model_out_transform_fn,
      m.model_batch_in_transform_fn, m.model_batch_out_transform_fn) IS NOT NULL THEN
    RAISE EXCEPTION 'transform functions cannot be set for a generic model' USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF m.model_auth_type IS NOT NULL AND m.model_auth_type NOT IN ('alloydb_service_agent_iam', 'secret_manager') THEN
    RAISE EXCEPTION 'model_auth_type must be alloydb_service_agent_iam or secret_manager, not "%"', m.model_auth_type
      USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF m.model_auth_type = 'secret_manager' THEN
    IF m.model_auth_id IS NULL THEN
      RAISE EXCEPTION 'model_auth_id is required with secret_manager authentication' USING ERRCODE = 'invalid_parameter_value';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM google_ml.secret_info_table WHERE secret_id = m.model_auth_id) THEN
      RAISE EXCEPTION 'secret "%" does not exist: create it with google_ml.create_sm_secret', m.model_auth_id USING ERRCODE = 'undefined_object';
    END IF;
  END IF;
  IF m.model_request_url IS NULL THEN
    RAISE EXCEPTION 'model_request_url is required for model "%": it has no built-in support', m.model_id USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF m.model_request_url NOT LIKE 'https://%' THEN
    RAISE EXCEPTION 'model_request_url must be an https URL, not "%"', m.model_request_url USING ERRCODE = 'invalid_parameter_value';
  END IF;
  PERFORM google_ml._check_fn(m.generate_headers_fn, CASE WHEN m.model_type = 'generic' OR m.model_type = 'llm' THEN 'text, json' ELSE 'character varying, text' END, 'generate_headers_fn');
  IF m.model_type = 'reranking' THEN
    PERFORM google_ml._check_fn(m.model_in_transform_fn, 'character varying, text, text[], integer', 'model_in_transform_fn');
  ELSE
    PERFORM google_ml._check_fn(m.model_in_transform_fn, 'character varying, text', 'model_in_transform_fn');
  END IF;
  PERFORM google_ml._check_fn(m.model_out_transform_fn, 'character varying, json', 'model_out_transform_fn');
  PERFORM google_ml._check_fn(m.model_batch_in_transform_fn, 'character varying, text[]', 'model_batch_in_transform_fn');
  IF m.model_batch_out_transform_fn IS NOT NULL AND to_regprocedure(m.model_batch_out_transform_fn || '(character varying, jsonb)') IS NULL THEN
    PERFORM google_ml._check_fn(m.model_batch_out_transform_fn, 'character varying, json', 'model_batch_out_transform_fn');
  END IF;
END $$;

-- The model with its request URL inferred where it has built-in support.
CREATE FUNCTION google_ml._complete(m google_ml.model_info_table) RETURNS google_ml.model_info_table
  LANGUAGE plpgsql STABLE AS $$
BEGIN
  IF m.model_request_url IS NULL THEN
    m.model_request_url := google_ml.generate_model_request_url(m.model_provider, m.model_type, m.model_qualified_name);
  ELSIF m.model_request_url NOT LIKE '%://%' THEN
    m.model_request_url := google_ml._vertex_url(m.model_request_url, CASE WHEN m.model_type = 'llm' THEN 'generateContent' ELSE 'predict' END);
  END IF;
  IF m.model_provider = 'google' AND m.model_auth_type IS NULL THEN
    m.model_auth_type := 'alloydb_service_agent_iam';
  END IF;
  RETURN m;
END $$;

CREATE PROCEDURE google_ml.create_model(
    model_id varchar(100),
    model_request_url text DEFAULT NULL,
    model_provider text DEFAULT 'custom',
    model_type text DEFAULT 'generic',
    model_qualified_name text DEFAULT NULL,
    model_auth_type text DEFAULT NULL,
    model_auth_id varchar(100) DEFAULT NULL,
    generate_headers_fn text DEFAULT NULL,
    model_in_transform_fn text DEFAULT NULL,
    model_out_transform_fn text DEFAULT NULL,
    model_batch_in_transform_fn text DEFAULT NULL,
    model_batch_out_transform_fn text DEFAULT NULL)
  LANGUAGE plpgsql AS $$
DECLARE
  m google_ml.model_info_table;
BEGIN
  PERFORM google_ml._require('enable_model_support', true, 'model endpoint management');
  IF EXISTS (SELECT 1 FROM google_ml.model_info_table t WHERE t.model_id = create_model.model_id) THEN
    RAISE EXCEPTION 'model "%" already exists', model_id USING ERRCODE = 'duplicate_object';
  END IF;
  IF EXISTS (SELECT 1 FROM google_ml._preregistered() p WHERE p.model_id = create_model.model_id) THEN
    RAISE EXCEPTION 'model "%" is registered already: it is a pre-registered model', model_id USING ERRCODE = 'duplicate_object';
  END IF;
  m.model_id := model_id;
  m.model_request_url := model_request_url;
  m.model_provider := coalesce(model_provider, 'custom');
  m.model_type := coalesce(model_type, 'generic');
  m.model_qualified_name := model_qualified_name;
  m.model_auth_type := model_auth_type;
  m.model_auth_id := model_auth_id;
  m.generate_headers_fn := generate_headers_fn;
  m.model_in_transform_fn := model_in_transform_fn;
  m.model_out_transform_fn := model_out_transform_fn;
  m.model_batch_in_transform_fn := model_batch_in_transform_fn;
  m.model_batch_out_transform_fn := model_batch_out_transform_fn;
  IF m.model_type = 'text_embedding' AND m.model_provider IN ('google', 'open_ai') AND m.model_qualified_name IS NULL THEN
    RAISE EXCEPTION 'model_qualified_name is required for a % text_embedding model', m.model_provider USING ERRCODE = 'invalid_parameter_value';
  END IF;
  m := google_ml._complete(m);
  PERFORM google_ml._check_model(m);
  m.create_time := now();
  m.update_time := now();
  INSERT INTO google_ml.model_info_table SELECT (m).*;
  PERFORM google_ml._sync_models();
END $$;

CREATE PROCEDURE google_ml.alter_model(
    model_id varchar(100),
    model_request_url text,
    model_provider text,
    model_type text,
    model_qualified_name text,
    model_auth_type text,
    model_auth_id varchar(100),
    generate_headers_fn text,
    model_in_transform_fn text,
    model_out_transform_fn text,
    model_batch_in_transform_fn text,
    model_batch_out_transform_fn text)
  LANGUAGE plpgsql AS $$
DECLARE
  m google_ml.model_info_table;
BEGIN
  PERFORM google_ml._require('enable_model_support', true, 'model endpoint management');
  SELECT * INTO m FROM google_ml.model_info_table t WHERE t.model_id = alter_model.model_id FOR UPDATE;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'model "%" does not exist', model_id USING ERRCODE = 'undefined_object';
  END IF;
  m.model_request_url := coalesce(model_request_url, m.model_request_url);
  m.model_provider := coalesce(model_provider, m.model_provider);
  m.model_type := coalesce(model_type, m.model_type);
  m.model_qualified_name := coalesce(model_qualified_name, m.model_qualified_name);
  m.model_auth_type := coalesce(model_auth_type, m.model_auth_type);
  m.model_auth_id := coalesce(model_auth_id, m.model_auth_id);
  m.generate_headers_fn := coalesce(generate_headers_fn, m.generate_headers_fn);
  m.model_in_transform_fn := coalesce(model_in_transform_fn, m.model_in_transform_fn);
  m.model_out_transform_fn := coalesce(model_out_transform_fn, m.model_out_transform_fn);
  m.model_batch_in_transform_fn := coalesce(model_batch_in_transform_fn, m.model_batch_in_transform_fn);
  m.model_batch_out_transform_fn := coalesce(model_batch_out_transform_fn, m.model_batch_out_transform_fn);
  m := google_ml._complete(m);
  PERFORM google_ml._check_model(m);
  UPDATE google_ml.model_info_table t SET
    model_request_url = m.model_request_url, model_provider = m.model_provider, model_type = m.model_type,
    model_qualified_name = m.model_qualified_name, model_auth_type = m.model_auth_type, model_auth_id = m.model_auth_id,
    generate_headers_fn = m.generate_headers_fn, model_in_transform_fn = m.model_in_transform_fn,
    model_out_transform_fn = m.model_out_transform_fn, model_batch_in_transform_fn = m.model_batch_in_transform_fn,
    model_batch_out_transform_fn = m.model_batch_out_transform_fn, update_time = now()
   WHERE t.model_id = m.model_id;
  PERFORM google_ml._sync_models();
END $$;

CREATE PROCEDURE google_ml.drop_model(model_id varchar(100))
  LANGUAGE plpgsql AS $$
BEGIN
  PERFORM google_ml._require('enable_model_support', true, 'model endpoint management');
  IF EXISTS (SELECT 1 FROM google_ml._preregistered() p WHERE p.model_id = drop_model.model_id)
     AND NOT EXISTS (SELECT 1 FROM google_ml.model_info_table t WHERE t.model_id = drop_model.model_id) THEN
    RAISE EXCEPTION 'model "%" is a pre-registered model and cannot be dropped', model_id USING ERRCODE = 'insufficient_privilege';
  END IF;
  DELETE FROM google_ml.model_info_table t WHERE t.model_id = drop_model.model_id;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'model "%" does not exist', model_id USING ERRCODE = 'undefined_object';
  END IF;
  PERFORM google_ml._sync_models();
END $$;

CREATE FUNCTION google_ml.list_model(model_id varchar(100)) RETURNS google_ml.model_info_view
  LANGUAGE plpgsql STABLE AS $$
DECLARE
  m google_ml.model_info_view;
BEGIN
  PERFORM google_ml._require('enable_model_support', true, 'model endpoint management');
  SELECT * INTO m FROM google_ml.model_info_view v WHERE v.model_id = list_model.model_id;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'model "%" does not exist', model_id USING ERRCODE = 'undefined_object';
  END IF;
  RETURN m;
END $$;

CREATE PROCEDURE google_ml.create_sm_secret(secret_id varchar(100), secret_path text)
  LANGUAGE plpgsql AS $$
BEGIN
  PERFORM google_ml._require('enable_model_support', true, 'model endpoint management');
  IF secret_path IS NULL OR secret_path !~ '^projects/[^/]+/secrets/[^/]+/versions/[^/]+$' THEN
    RAISE EXCEPTION 'secret_path must be projects/PROJECT/secrets/SECRET/versions/VERSION, not "%"', secret_path
      USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF EXISTS (SELECT 1 FROM google_ml.secret_info_table s WHERE s.secret_id = create_sm_secret.secret_id) THEN
    RAISE EXCEPTION 'secret "%" already exists', secret_id USING ERRCODE = 'duplicate_object';
  END IF;
  INSERT INTO google_ml.secret_info_table (secret_id, secret_path) VALUES (secret_id, secret_path);
END $$;

CREATE PROCEDURE google_ml.alter_sm_secret(secret_id varchar(100), secret_path text)
  LANGUAGE plpgsql AS $$
BEGIN
  PERFORM google_ml._require('enable_model_support', true, 'model endpoint management');
  IF secret_path IS NULL OR secret_path !~ '^projects/[^/]+/secrets/[^/]+/versions/[^/]+$' THEN
    RAISE EXCEPTION 'secret_path must be projects/PROJECT/secrets/SECRET/versions/VERSION, not "%"', secret_path
      USING ERRCODE = 'invalid_parameter_value';
  END IF;
  UPDATE google_ml.secret_info_table s SET secret_path = alter_sm_secret.secret_path WHERE s.secret_id = alter_sm_secret.secret_id;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'secret "%" does not exist', secret_id USING ERRCODE = 'undefined_object';
  END IF;
END $$;

CREATE PROCEDURE google_ml.drop_sm_secret(secret_id varchar(100))
  LANGUAGE plpgsql AS $$
BEGIN
  PERFORM google_ml._require('enable_model_support', true, 'model endpoint management');
  IF EXISTS (SELECT 1 FROM google_ml.model_info_table t WHERE t.model_auth_id = drop_sm_secret.secret_id) THEN
    RAISE EXCEPTION 'secret "%" is used by model "%"', secret_id,
      (SELECT t.model_id FROM google_ml.model_info_table t WHERE t.model_auth_id = drop_sm_secret.secret_id LIMIT 1)
      USING ERRCODE = 'dependent_objects_still_exist';
  END IF;
  DELETE FROM google_ml.secret_info_table s WHERE s.secret_id = drop_sm_secret.secret_id;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'secret "%" does not exist', secret_id USING ERRCODE = 'undefined_object';
  END IF;
END $$;

-- One model call through the gateway: fn is the prediction function
-- (node/mlintegration/prediction_function_call_count's function_name),
-- counted is whether this call counts the function's call. The response
-- body, as JSON.
CREATE FUNCTION google_ml._call(fn text, counted boolean, m google_ml.model_info_view, body json, headers json) RETURNS json
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  gw text := google_ml._setting('cloudburrow.ml_gateway', '');
  secret text;
  r record;
  env json;
  started timestamptz := clock_timestamp();
BEGIN
  IF gw = '' THEN
    RAISE EXCEPTION 'model "%": this server has no model gateway', m.model_id USING ERRCODE = 'connection_exception';
  END IF;
  IF m.model_request_url IS NULL THEN
    RAISE EXCEPTION 'model "%" has no request URL', m.model_id USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF m.model_auth_type = 'secret_manager' THEN
    SELECT s.secret_path INTO secret FROM google_ml.secret_info_table s WHERE s.secret_id = m.model_auth_id;
    IF secret IS NULL THEN
      RAISE EXCEPTION 'secret "%" of model "%" does not exist', m.model_auth_id, m.model_id USING ERRCODE = 'undefined_object';
    END IF;
  END IF;
  SELECT * INTO r FROM google_ml.cloudburrow_post(gw || '/call', ARRAY['Content-Type: application/json'],
    json_build_object('server', google_ml._setting('cloudburrow.ml_server', ''), 'database', current_database(), 'user', current_user,
      'function', fn, 'count_function', counted, 'model_id', m.model_id, 'provider', m.model_provider, 'model_type', m.model_type,
      'model_qualified_name', coalesce(m.model_qualified_name, ''), 'url', m.model_request_url,
      'auth_type', coalesce(m.model_auth_type, ''), 'secret_path', coalesce(secret, ''),
      'headers', coalesce(headers, '{}'::json), 'body', body)::text,
    (google_ml._setting('cloudburrow.ml_timeout_ms', '600000'))::integer);
  IF r.status <> 200 THEN
    RAISE EXCEPTION 'model "%": the model gateway answered %: %', m.model_id, r.status, left(r.response, 2000)
      USING ERRCODE = 'connection_exception';
  END IF;
  env := r.response::json;
  IF coalesce(env->>'error', '') <> '' THEN
    RAISE EXCEPTION 'model "%": %', m.model_id, env->>'error' USING ERRCODE = 'external_routine_exception';
  END IF;
  IF (env->>'status')::integer NOT BETWEEN 200 AND 299 THEN
    RAISE EXCEPTION 'model "%" request failed with status %: %', m.model_id, env->>'status', left(env->>'body', 2000)
      USING ERRCODE = 'external_routine_exception';
  END IF;
  BEGIN
    RETURN (env->>'body')::json;
  EXCEPTION WHEN invalid_text_representation THEN
    RAISE EXCEPTION 'model "%" answered a response that is not JSON: %', m.model_id, left(env->>'body', 2000)
      USING ERRCODE = 'external_routine_exception';
  END;
END $$;

-- The headers generate_headers_fn makes for an input, as JSON.
CREATE FUNCTION google_ml._headers(m google_ml.model_info_view, input anyelement) RETURNS json
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  h json;
BEGIN
  IF m.generate_headers_fn IS NULL THEN
    RETURN '{}'::json;
  END IF;
  EXECUTE format('SELECT %s($1, $2)::json', m.generate_headers_fn) INTO h USING m.model_id, input;
  RETURN coalesce(h, '{}'::json);
END $$;

-- Vertex AI's text-embedding transforms (reference/model-endpoint).
CREATE FUNCTION google_ml.vertexai_text_embedding_input_transform(model_id varchar(100), input_text text) RETURNS json
  LANGUAGE sql IMMUTABLE AS $$ SELECT json_build_object('instances', json_build_array(json_build_object('content', input_text))) $$;
CREATE FUNCTION google_ml.vertexai_text_embedding_output_transform(model_id varchar(100), response_json json) RETURNS real[]
  LANGUAGE sql IMMUTABLE AS $$
    SELECT array_agg(v::real ORDER BY o) FROM json_array_elements_text(response_json->'predictions'->0->'embeddings'->'values') WITH ORDINALITY AS e(v, o)
  $$;

CREATE FUNCTION google_ml._embed(fn text, counted boolean, m google_ml.model_info_view, content text) RETURNS real[]
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  body json;
  resp json;
  out real[];
BEGIN
  IF content IS NULL THEN
    RETURN NULL;
  END IF;
  IF m.model_type NOT IN ('text_embedding', 'multimodal_embedding') AND m.model_in_transform_fn IS NULL THEN
    RAISE EXCEPTION 'model "%" is a % model, not a text_embedding model', m.model_id, m.model_type USING ERRCODE = 'wrong_object_type';
  END IF;
  IF m.model_in_transform_fn IS NOT NULL THEN
    EXECUTE format('SELECT %s($1, $2)::json', m.model_in_transform_fn) INTO body USING m.model_id, content;
  ELSIF m.model_provider = 'google' AND m.model_type = 'multimodal_embedding' THEN
    body := json_build_object('instances', json_build_array(json_build_object('text', content)));
  ELSIF m.model_provider = 'google' THEN
    body := google_ml.vertexai_text_embedding_input_transform(m.model_id, content);
  ELSIF m.model_provider = 'open_ai' THEN
    body := json_build_object('input', content, 'model', m.model_qualified_name);
  ELSE
    RAISE EXCEPTION 'model "%" needs model_in_transform_fn: % models have no built-in request format', m.model_id, m.model_provider
      USING ERRCODE = 'invalid_parameter_value';
  END IF;
  resp := google_ml._call(fn, counted, m, body, google_ml._headers(m, content));
  IF m.model_out_transform_fn IS NOT NULL THEN
    EXECUTE format('SELECT %s($1, $2)::real[]', m.model_out_transform_fn) INTO out USING m.model_id, resp;
  ELSIF m.model_provider = 'google' AND m.model_type = 'multimodal_embedding' THEN
    SELECT array_agg(v::real ORDER BY o) INTO out FROM json_array_elements_text(resp->'predictions'->0->'textEmbedding') WITH ORDINALITY AS e(v, o);
  ELSIF m.model_provider = 'google' THEN
    out := google_ml.vertexai_text_embedding_output_transform(m.model_id, resp);
  ELSIF m.model_provider = 'open_ai' THEN
    SELECT array_agg(v::real ORDER BY o) INTO out FROM json_array_elements_text(resp->'data'->0->'embedding') WITH ORDINALITY AS e(v, o);
  ELSE
    RAISE EXCEPTION 'model "%" needs model_out_transform_fn: % models have no built-in response format', m.model_id, m.model_provider
      USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF out IS NULL THEN
    RAISE EXCEPTION 'model "%" answered no embedding: %', m.model_id, left(resp::text, 2000) USING ERRCODE = 'external_routine_exception';
  END IF;
  RETURN out;
END $$;

CREATE FUNCTION google_ml.embedding(model_id varchar(100), content text) RETURNS real[]
  LANGUAGE plpgsql VOLATILE AS $$
BEGIN
  PERFORM google_ml._require('enable_model_support', true, 'google_ml.embedding');
  RETURN google_ml._embed('text_embedding', true, google_ml._model(model_id, NULL), content);
END $$;

-- public.embedding: Vertex AI's embedding models without registration.
CREATE FUNCTION public.embedding(model_id varchar(100), content text) RETURNS real[]
  LANGUAGE plpgsql VOLATILE AS $$
BEGIN
  RETURN google_ml._embed('text_embedding', true, google_ml._model(model_id, 'text_embedding'), content);
END $$;

CREATE FUNCTION google_ml._predict(fn text, m google_ml.model_info_view, request_body json) RETURNS json
  LANGUAGE plpgsql VOLATILE AS $$
BEGIN
  IF request_body IS NULL THEN
    RETURN NULL;
  END IF;
  RETURN google_ml._call(fn, true, m, request_body, google_ml._headers(m, request_body));
END $$;

CREATE FUNCTION google_ml.predict_row(model_id varchar(100), request_body json) RETURNS json
  LANGUAGE plpgsql VOLATILE AS $$
BEGIN
  PERFORM google_ml._require('enable_model_support', true, 'google_ml.predict_row');
  RETURN google_ml._predict('predict_row', google_ml._model(model_id, NULL), request_body);
END $$;

-- public.ml_predict_row: a Vertex AI model or endpoint by its path.
CREATE FUNCTION public.ml_predict_row(model_path text, request_body json) RETURNS json
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  m google_ml.model_info_view;
BEGIN
  IF model_path NOT LIKE 'projects/%' AND model_path NOT LIKE 'publishers/%' AND model_path NOT LIKE 'endpoints/%' THEN
    RAISE EXCEPTION 'ml_predict_row takes a Vertex AI model or endpoint path (projects/PROJECT/locations/REGION/publishers/google/models/MODEL or .../endpoints/ENDPOINT), not "%"', model_path
      USING ERRCODE = 'invalid_parameter_value';
  END IF;
  m := google_ml._model(model_path, CASE WHEN model_path LIKE '%:generateContent' OR model_path LIKE '%:streamGenerateContent' OR model_path ~ '/models/gemini' THEN 'llm' ELSE 'generic' END);
  RETURN google_ml._predict('predict_row', m, request_body);
END $$;

-- Multimodal embeddings (work-with-embeddings): an image or a video, a
-- gs:// URI or base64.
CREATE FUNCTION google_ml._media(v text, mimetype text) RETURNS json
  LANGUAGE sql IMMUTABLE AS $$
    SELECT CASE WHEN v LIKE 'gs://%' THEN json_strip_nulls(json_build_object('gcsUri', v, 'mimeType', mimetype))
                ELSE json_strip_nulls(json_build_object('bytesBase64Encoded', v, 'mimeType', mimetype)) END
  $$;

CREATE FUNCTION ai.image_embedding(model_id varchar(100), image text, mimetype text DEFAULT NULL) RETURNS real[]
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  m google_ml.model_info_view := google_ml._model(model_id, NULL);
  resp json;
  out real[];
BEGIN
  IF m.model_type <> 'multimodal_embedding' THEN
    RAISE EXCEPTION 'model "%" is a % model, not a multimodal_embedding model', model_id, m.model_type USING ERRCODE = 'wrong_object_type';
  END IF;
  IF image IS NULL THEN
    RETURN NULL;
  END IF;
  resp := google_ml._call('mm_image_embedding', true, m,
    json_build_object('instances', json_build_array(json_build_object('image', google_ml._media(image, mimetype)))), google_ml._headers(m, image));
  SELECT array_agg(v::real ORDER BY o) INTO out FROM json_array_elements_text(resp->'predictions'->0->'imageEmbedding') WITH ORDINALITY AS e(v, o);
  IF out IS NULL THEN
    RAISE EXCEPTION 'model "%" answered no image embedding: %', model_id, left(resp::text, 2000) USING ERRCODE = 'external_routine_exception';
  END IF;
  RETURN out;
END $$;

CREATE FUNCTION ai.video_embedding(model_id varchar(100), video text, start_offset_seconds integer DEFAULT NULL,
    end_offset_seconds integer DEFAULT NULL, interval_seconds integer DEFAULT NULL) RETURNS real[]
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  m google_ml.model_info_view := google_ml._model(model_id, NULL);
  resp json;
  seg json;
  rows text[] := '{}';
  out real[];
BEGIN
  IF m.model_type <> 'multimodal_embedding' THEN
    RAISE EXCEPTION 'model "%" is a % model, not a multimodal_embedding model', model_id, m.model_type USING ERRCODE = 'wrong_object_type';
  END IF;
  IF video IS NULL THEN
    RETURN NULL;
  END IF;
  resp := google_ml._call('mm_video_embedding', true, m, json_build_object('instances', json_build_array(json_build_object('video',
      (google_ml._media(video, NULL)::jsonb || jsonb_strip_nulls(jsonb_build_object('videoSegmentConfig', jsonb_strip_nulls(jsonb_build_object(
        'startOffsetSec', start_offset_seconds, 'endOffsetSec', end_offset_seconds, 'intervalSec', interval_seconds)))))::json))),
    google_ml._headers(m, video));
  FOR seg IN SELECT * FROM json_array_elements(resp->'predictions'->0->'videoEmbeddings') LOOP
    rows := rows || (SELECT '{' || string_agg(v, ',' ORDER BY o) || '}' FROM json_array_elements_text(seg->'embedding') WITH ORDINALITY AS e(v, o));
  END LOOP;
  IF array_length(rows, 1) IS NULL THEN
    RAISE EXCEPTION 'model "%" answered no video embedding: %', model_id, left(resp::text, 2000) USING ERRCODE = 'external_routine_exception';
  END IF;
  out := ('{' || array_to_string(rows, ',') || '}')::real[];
  RETURN out;
END $$;

CREATE FUNCTION ai.text_embedding(model_id varchar(100), content text) RETURNS real[]
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  m google_ml.model_info_view := google_ml._model(model_id, NULL);
BEGIN
  RETURN google_ml._embed(CASE WHEN m.model_type = 'multimodal_embedding' THEN 'mm_text_embedding' ELSE 'text_embedding' END, true, m, content);
END $$;

-- The AI query engine's functions (evaluate-semantic-queries-ai-operators):
-- each sends its prompt to a Gemini model, the default one
-- (google_ml_integration.default_llm_model, gemini-3.5-flash-lite) unless
-- model_id names another. The instructions each wraps the prompt in are
-- CloudBurrow's: Google documents none.
CREATE FUNCTION google_ml._llm(id text) RETURNS google_ml.model_info_view
  LANGUAGE plpgsql STABLE AS $$
DECLARE
  m google_ml.model_info_view := google_ml._model(coalesce(id, google_ml._setting('google_ml_integration.default_llm_model', 'gemini-3.5-flash-lite')), NULL);
BEGIN
  IF m.model_type NOT IN ('llm', 'generic') THEN
    RAISE EXCEPTION 'model "%" is a % model, not an llm model', m.model_id, m.model_type USING ERRCODE = 'wrong_object_type';
  END IF;
  RETURN m;
END $$;

CREATE FUNCTION google_ml._generate(fn text, counted boolean, m google_ml.model_info_view, prompt text) RETURNS text
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  resp json;
  out text;
BEGIN
  resp := google_ml._call(fn, counted, m, json_build_object('contents', json_build_array(json_build_object('role', 'user',
    'parts', json_build_array(json_build_object('text', prompt))))), google_ml._headers(m, json_build_object('prompt', prompt)));
  SELECT string_agg(p->>'text', '' ORDER BY o) INTO out FROM json_array_elements(resp->'candidates'->0->'content'->'parts') WITH ORDINALITY AS e(p, o);
  IF out IS NULL THEN
    RAISE EXCEPTION 'model "%" answered no text: %', m.model_id, left(resp::text, 2000) USING ERRCODE = 'external_routine_exception';
  END IF;
  RETURN out;
END $$;

CREATE FUNCTION google_ml._if_prompt(prompt text) RETURNS text LANGUAGE sql IMMUTABLE AS $$
  SELECT 'Decide whether the following is true. Answer with exactly one word, true or false.' || E'\n\n' || prompt $$;
CREATE FUNCTION google_ml._if_answer(answer text) RETURNS boolean LANGUAGE sql IMMUTABLE AS $$
  SELECT lower(answer) ~ '^[^a-z]*(true|yes)\M' $$;
CREATE FUNCTION google_ml._rank_prompt(prompt text) RETURNS text LANGUAGE sql IMMUTABLE AS $$
  SELECT 'Score the following on a scale from 0 to 10, where 10 fits best. Answer with the number alone.' || E'\n\n' || prompt $$;
CREATE FUNCTION google_ml._rank_answer(answer text) RETURNS real LANGUAGE sql IMMUTABLE AS $$
  SELECT (substring(answer FROM '-?[0-9]+(?:\.[0-9]+)?'))::real $$;

CREATE FUNCTION ai."if"(prompt text, model_id varchar(100) DEFAULT NULL) RETURNS boolean
  LANGUAGE plpgsql VOLATILE AS $$
BEGIN
  PERFORM google_ml._require('enable_ai_query_engine', true, 'ai.if');
  IF prompt IS NULL THEN
    RETURN NULL;
  END IF;
  RETURN google_ml._if_answer(google_ml._generate('llm_if', true, google_ml._llm(model_id), google_ml._if_prompt(prompt)));
END $$;

CREATE FUNCTION ai."if"(prompts text[], batch_size integer DEFAULT NULL, model_id varchar(100) DEFAULT NULL) RETURNS boolean[]
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  m google_ml.model_info_view;
  out boolean[] := '{}';
  i integer;
BEGIN
  PERFORM google_ml._require('enable_ai_query_engine', true, 'ai.if');
  IF batch_size IS NOT NULL AND batch_size < 1 THEN
    RAISE EXCEPTION 'batch_size must be positive, not %', batch_size USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF prompts IS NULL THEN
    RETURN NULL;
  END IF;
  m := google_ml._llm(model_id);
  FOR i IN 1 .. coalesce(array_length(prompts, 1), 0) LOOP
    out := out || CASE WHEN prompts[i] IS NULL THEN NULL::boolean
      ELSE google_ml._if_answer(google_ml._generate('llm_if', i = 1, m, google_ml._if_prompt(prompts[i]))) END;
  END LOOP;
  RETURN out;
END $$;

CREATE FUNCTION ai.rank(prompt text, model_id varchar(100) DEFAULT NULL) RETURNS real
  LANGUAGE plpgsql VOLATILE AS $$
BEGIN
  PERFORM google_ml._require('enable_ai_query_engine', true, 'ai.rank');
  IF prompt IS NULL THEN
    RETURN NULL;
  END IF;
  RETURN google_ml._rank_answer(google_ml._generate('llm_rank', true, google_ml._llm(model_id), google_ml._rank_prompt(prompt)));
END $$;

CREATE FUNCTION ai.rank(prompts text[], batch_size integer DEFAULT NULL, model_id varchar(100) DEFAULT NULL) RETURNS real[]
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  m google_ml.model_info_view;
  out real[] := '{}';
  i integer;
BEGIN
  PERFORM google_ml._require('enable_ai_query_engine', true, 'ai.rank');
  IF batch_size IS NOT NULL AND batch_size < 1 THEN
    RAISE EXCEPTION 'batch_size must be positive, not %', batch_size USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF prompts IS NULL THEN
    RETURN NULL;
  END IF;
  m := google_ml._llm(model_id);
  FOR i IN 1 .. coalesce(array_length(prompts, 1), 0) LOOP
    out := out || CASE WHEN prompts[i] IS NULL THEN NULL::real
      ELSE google_ml._rank_answer(google_ml._generate('llm_rank', i = 1, m, google_ml._rank_prompt(prompts[i]))) END;
  END LOOP;
  RETURN out;
END $$;

-- ai.rank with a ranking model (work-with-embeddings' reranking): the
-- documents' 1-based indexes and scores, best first.
CREATE FUNCTION ai.rank(model_id varchar(100), search_string text, documents text[], top_n integer DEFAULT NULL)
  RETURNS TABLE (index integer, score real)
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  m google_ml.model_info_view := google_ml._model(model_id, NULL);
  body json;
  resp json;
BEGIN
  IF m.model_type <> 'reranking' THEN
    RAISE EXCEPTION 'model "%" is a % model, not a reranking model', model_id, m.model_type USING ERRCODE = 'wrong_object_type';
  END IF;
  IF m.model_in_transform_fn IS NOT NULL THEN
    EXECUTE format('SELECT %s($1, $2, $3, $4)::json', m.model_in_transform_fn) INTO body USING m.model_id, search_string, documents, top_n;
  ELSIF m.model_provider = 'google' THEN
    body := json_strip_nulls(json_build_object('model', m.model_qualified_name, 'query', search_string, 'topN', top_n,
      'records', (SELECT json_agg(json_build_object('id', o::text, 'content', d) ORDER BY o) FROM unnest(documents) WITH ORDINALITY AS u(d, o))));
  ELSE
    RAISE EXCEPTION 'model "%" needs model_in_transform_fn: % models have no built-in request format', model_id, m.model_provider
      USING ERRCODE = 'invalid_parameter_value';
  END IF;
  resp := google_ml._call('sem_rank', true, m, body, google_ml._headers(m, search_string));
  IF m.model_out_transform_fn IS NOT NULL THEN
    RETURN QUERY EXECUTE format('SELECT t.index::integer, t.score::real FROM %s($1, $2) AS t', m.model_out_transform_fn) USING m.model_id, resp;
  ELSE
    RETURN QUERY SELECT (r->>'id')::integer, (r->>'score')::real FROM json_array_elements(resp->'records') r ORDER BY (r->>'score')::real DESC;
  END IF;
END $$;

CREATE FUNCTION ai.generate(prompt text, model_id varchar(100) DEFAULT NULL) RETURNS text
  LANGUAGE plpgsql VOLATILE AS $$
BEGIN
  PERFORM google_ml._require('enable_ai_query_engine', true, 'ai.generate');
  IF prompt IS NULL THEN
    RETURN NULL;
  END IF;
  RETURN google_ml._generate('llm_generate', true, google_ml._llm(model_id), prompt);
END $$;

CREATE FUNCTION ai.generate(prompts text[], batch_size integer DEFAULT NULL, model_id varchar(100) DEFAULT NULL) RETURNS text[]
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  m google_ml.model_info_view;
  out text[] := '{}';
  i integer;
BEGIN
  PERFORM google_ml._require('enable_ai_query_engine', true, 'ai.generate');
  IF batch_size IS NOT NULL AND batch_size < 1 THEN
    RAISE EXCEPTION 'batch_size must be positive, not %', batch_size USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF prompts IS NULL THEN
    RETURN NULL;
  END IF;
  m := google_ml._llm(model_id);
  FOR i IN 1 .. coalesce(array_length(prompts, 1), 0) LOOP
    out := out || CASE WHEN prompts[i] IS NULL THEN NULL::text ELSE google_ml._generate('llm_generate', i = 1, m, prompts[i]) END;
  END LOOP;
  RETURN out;
END $$;

-- ai.analyze_sentiment (analyze-sentiment): positive, negative or
-- neutral, NULL for any other answer.
CREATE FUNCTION google_ml._sentiment(fn text, counted boolean, m google_ml.model_info_view, input text) RETURNS text
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  a text;
BEGIN
  IF input IS NULL OR btrim(input) = '' THEN
    RAISE EXCEPTION 'Invalid input: input cannot be null or empty.' USING ERRCODE = 'invalid_parameter_value';
  END IF;
  a := lower(google_ml._generate(fn, counted, m, 'Classify the sentiment of the following text. Answer with exactly one word: positive, negative or neutral.' ||
    E'\n\n' || input));
  RETURN substring(a FROM '(positive|negative|neutral)');
END $$;

CREATE FUNCTION ai.analyze_sentiment(input text, model_id varchar(100) DEFAULT NULL) RETURNS text
  LANGUAGE plpgsql VOLATILE AS $$
BEGIN
  PERFORM google_ml._require('enable_ai_query_engine', true, 'ai.analyze_sentiment');
  RETURN google_ml._sentiment('llm_sentiment', true, google_ml._llm(model_id), input);
END $$;

CREATE FUNCTION ai.analyze_sentiment(inputs text[], batch_size integer DEFAULT 10, model_id varchar(100) DEFAULT NULL) RETURNS text[]
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  m google_ml.model_info_view;
  out text[] := '{}';
  i integer;
BEGIN
  PERFORM google_ml._require('enable_ai_query_engine', true, 'ai.analyze_sentiment');
  IF batch_size IS NOT NULL AND batch_size < 1 THEN
    RAISE EXCEPTION 'batch_size must be positive, not %', batch_size USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF inputs IS NULL THEN
    RETURN NULL;
  END IF;
  m := google_ml._llm(model_id);
  FOR i IN 1 .. coalesce(array_length(inputs, 1), 0) LOOP
    out := out || google_ml._sentiment('llm_sentiment', i = 1, m, inputs[i]);
  END LOOP;
  RETURN out;
END $$;

-- ai.summarize and ai.agg_summarize (summarize-content, Preview).
CREATE FUNCTION google_ml._summarize(fn text, counted boolean, m google_ml.model_info_view, input text, additional_instructions text) RETURNS text
  LANGUAGE plpgsql VOLATILE AS $$
BEGIN
  IF input IS NULL OR btrim(input) = '' THEN
    RAISE EXCEPTION 'Invalid input: input cannot be null or empty.' USING ERRCODE = 'invalid_parameter_value';
  END IF;
  RETURN google_ml._generate(fn, counted, m, 'Summarize the following text.' ||
    coalesce(' ' || nullif(btrim(additional_instructions), ''), '') || E'\n\n' || input);
END $$;

CREATE FUNCTION ai.summarize(input text, additional_instructions text DEFAULT NULL, model_id varchar(100) DEFAULT NULL) RETURNS text
  LANGUAGE plpgsql VOLATILE AS $$
BEGIN
  PERFORM google_ml._require('enable_preview_ai_functions', false, 'ai.summarize');
  RETURN google_ml._summarize('llm_summarize', true, google_ml._llm(model_id), input, additional_instructions);
END $$;

CREATE FUNCTION ai.summarize(inputs text[], additional_instructions text DEFAULT NULL, batch_size integer DEFAULT 10,
    model_id varchar(100) DEFAULT NULL) RETURNS text[]
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  m google_ml.model_info_view;
  out text[] := '{}';
  i integer;
BEGIN
  PERFORM google_ml._require('enable_preview_ai_functions', false, 'ai.summarize');
  IF inputs IS NULL THEN
    RETURN NULL;
  END IF;
  m := google_ml._llm(model_id);
  FOR i IN 1 .. coalesce(array_length(inputs, 1), 0) LOOP
    out := out || google_ml._summarize('llm_summarize', i = 1, m, inputs[i], additional_instructions);
  END LOOP;
  RETURN out;
END $$;

CREATE FUNCTION google_ml._agg_collect(state text[], v text) RETURNS text[] LANGUAGE sql IMMUTABLE AS $$
  SELECT CASE WHEN v IS NULL THEN state ELSE state || v END $$;
CREATE FUNCTION google_ml._agg_collect(state text[], v text, x text) RETURNS text[] LANGUAGE sql IMMUTABLE AS $$
  SELECT CASE WHEN v IS NULL THEN state ELSE state || v END || ARRAY['__cloudburrow_arg', x] $$;
CREATE FUNCTION google_ml._agg_collect(state text[], v text, x text, y varchar) RETURNS text[] LANGUAGE sql IMMUTABLE AS $$
  SELECT CASE WHEN v IS NULL THEN state ELSE state || v END || ARRAY['__cloudburrow_arg', x, '__cloudburrow_model', y::text] $$;
CREATE FUNCTION google_ml._agg_collect(state text[], v text, y varchar) RETURNS text[] LANGUAGE sql IMMUTABLE AS $$
  SELECT CASE WHEN v IS NULL THEN state ELSE state || v END || ARRAY['__cloudburrow_model', y::text] $$;

-- The aggregate's rows, its instructions and its model, from the state.
CREATE FUNCTION google_ml._agg_summarize(state text[]) RETURNS text
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  rows text[] := '{}';
  instr text;
  model text;
  i integer := 1;
  n integer := coalesce(array_length(state, 1), 0);
BEGIN
  PERFORM google_ml._require('enable_preview_ai_functions', false, 'ai.agg_summarize');
  WHILE i <= n LOOP
    IF state[i] = '__cloudburrow_arg' THEN
      instr := state[i + 1];
      i := i + 2;
    ELSIF state[i] = '__cloudburrow_model' THEN
      model := state[i + 1];
      i := i + 2;
    ELSE
      rows := rows || state[i];
      i := i + 1;
    END IF;
  END LOOP;
  IF array_length(rows, 1) IS NULL THEN
    RETURN NULL;
  END IF;
  RETURN google_ml._summarize('llm_agg_summarize', true, google_ml._llm(model), array_to_string(rows, E'\n'), instr);
END $$;

CREATE AGGREGATE ai.agg_summarize(text) (SFUNC = google_ml._agg_collect, STYPE = text[], INITCOND = '{}', FINALFUNC = google_ml._agg_summarize);
CREATE AGGREGATE ai.agg_summarize(text, text) (SFUNC = google_ml._agg_collect, STYPE = text[], INITCOND = '{}', FINALFUNC = google_ml._agg_summarize);
CREATE AGGREGATE ai.agg_summarize(text, text, varchar) (SFUNC = google_ml._agg_collect, STYPE = text[], INITCOND = '{}', FINALFUNC = google_ml._agg_summarize);
CREATE AGGREGATE ai.agg_summarize(text, varchar) (SFUNC = google_ml._agg_collect, STYPE = text[], INITCOND = '{}', FINALFUNC = google_ml._agg_summarize);

-- Anthropic's default header function (register-model-endpoint).
CREATE FUNCTION google_ml.anthropic_claude_header_gen_fn(model_id text, input json) RETURNS json
  LANGUAGE sql IMMUTABLE AS $$ SELECT json_build_object('anthropic-version', '2023-06-01') $$;

-- Every ai.X is google_ml.X too (reference/model-endpoint), and the
-- registry's calls are ai.* too.
CREATE FUNCTION ai.embedding(model_id varchar(100), content text) RETURNS real[]
  LANGUAGE sql VOLATILE AS $$ SELECT google_ml.embedding(model_id, content) $$;
CREATE FUNCTION ai.predict_row(model_id varchar(100), request_body json) RETURNS json
  LANGUAGE sql VOLATILE AS $$ SELECT google_ml.predict_row(model_id, request_body) $$;
CREATE FUNCTION google_ml."if"(prompt text, model_id varchar(100) DEFAULT NULL) RETURNS boolean
  LANGUAGE sql VOLATILE AS $$ SELECT ai."if"(prompt, model_id) $$;
CREATE FUNCTION google_ml."if"(prompts text[], batch_size integer DEFAULT NULL, model_id varchar(100) DEFAULT NULL) RETURNS boolean[]
  LANGUAGE sql VOLATILE AS $$ SELECT ai."if"(prompts, batch_size, model_id) $$;
CREATE FUNCTION google_ml.rank(prompt text, model_id varchar(100) DEFAULT NULL) RETURNS real
  LANGUAGE sql VOLATILE AS $$ SELECT ai.rank(prompt, model_id) $$;
CREATE FUNCTION google_ml.rank(prompts text[], batch_size integer DEFAULT NULL, model_id varchar(100) DEFAULT NULL) RETURNS real[]
  LANGUAGE sql VOLATILE AS $$ SELECT ai.rank(prompts, batch_size, model_id) $$;
CREATE FUNCTION google_ml.rank(model_id varchar(100), search_string text, documents text[], top_n integer DEFAULT NULL)
  RETURNS TABLE (index integer, score real)
  LANGUAGE sql VOLATILE AS $$ SELECT * FROM ai.rank(model_id, search_string, documents, top_n) $$;
CREATE FUNCTION google_ml.generate(prompt text, model_id varchar(100) DEFAULT NULL) RETURNS text
  LANGUAGE sql VOLATILE AS $$ SELECT ai.generate(prompt, model_id) $$;
CREATE FUNCTION google_ml.generate(prompts text[], batch_size integer DEFAULT NULL, model_id varchar(100) DEFAULT NULL) RETURNS text[]
  LANGUAGE sql VOLATILE AS $$ SELECT ai.generate(prompts, batch_size, model_id) $$;
CREATE FUNCTION google_ml.analyze_sentiment(input text, model_id varchar(100) DEFAULT NULL) RETURNS text
  LANGUAGE sql VOLATILE AS $$ SELECT ai.analyze_sentiment(input, model_id) $$;
CREATE FUNCTION google_ml.analyze_sentiment(inputs text[], batch_size integer DEFAULT 10, model_id varchar(100) DEFAULT NULL) RETURNS text[]
  LANGUAGE sql VOLATILE AS $$ SELECT ai.analyze_sentiment(inputs, batch_size, model_id) $$;
CREATE FUNCTION google_ml.summarize(input text, additional_instructions text DEFAULT NULL, model_id varchar(100) DEFAULT NULL) RETURNS text
  LANGUAGE sql VOLATILE AS $$ SELECT ai.summarize(input, additional_instructions, model_id) $$;
CREATE FUNCTION google_ml.summarize(inputs text[], additional_instructions text DEFAULT NULL, batch_size integer DEFAULT 10,
    model_id varchar(100) DEFAULT NULL) RETURNS text[]
  LANGUAGE sql VOLATILE AS $$ SELECT ai.summarize(inputs, additional_instructions, batch_size, model_id) $$;
CREATE FUNCTION google_ml.image_embedding(model_id varchar(100), image text, mimetype text DEFAULT NULL) RETURNS real[]
  LANGUAGE sql VOLATILE AS $$ SELECT ai.image_embedding(model_id, image, mimetype) $$;
CREATE FUNCTION google_ml.video_embedding(model_id varchar(100), video text, start_offset_seconds integer DEFAULT NULL,
    end_offset_seconds integer DEFAULT NULL, interval_seconds integer DEFAULT NULL) RETURNS real[]
  LANGUAGE sql VOLATILE AS $$ SELECT ai.video_embedding(model_id, video, start_offset_seconds, end_offset_seconds, interval_seconds) $$;
CREATE FUNCTION google_ml.text_embedding(model_id varchar(100), content text) RETURNS real[]
  LANGUAGE sql VOLATILE AS $$ SELECT ai.text_embedding(model_id, content) $$;
CREATE PROCEDURE ai.create_model(
    model_id varchar(100), model_request_url text DEFAULT NULL, model_provider text DEFAULT 'custom', model_type text DEFAULT 'generic',
    model_qualified_name text DEFAULT NULL, model_auth_type text DEFAULT NULL, model_auth_id varchar(100) DEFAULT NULL,
    generate_headers_fn text DEFAULT NULL, model_in_transform_fn text DEFAULT NULL, model_out_transform_fn text DEFAULT NULL,
    model_batch_in_transform_fn text DEFAULT NULL, model_batch_out_transform_fn text DEFAULT NULL)
  LANGUAGE plpgsql AS $$
BEGIN
  CALL google_ml.create_model(model_id, model_request_url, model_provider, model_type, model_qualified_name, model_auth_type,
    model_auth_id, generate_headers_fn, model_in_transform_fn, model_out_transform_fn, model_batch_in_transform_fn, model_batch_out_transform_fn);
END $$;
CREATE PROCEDURE ai.drop_model(model_id varchar(100)) LANGUAGE plpgsql AS $$ BEGIN CALL google_ml.drop_model(model_id); END $$;

-- Who may use it: the functions every user (GRANT EXECUTE narrows them
-- as Google's do), the registry its owner and alloydbsuperuser.
GRANT USAGE ON SCHEMA google_ml, ai TO PUBLIC;
GRANT SELECT ON google_ml.model_info_view, google_ml.model_info_table TO PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON google_ml.model_info_table, google_ml.secret_info_table TO @extowner@;
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'alloydbsuperuser') THEN
    GRANT SELECT, INSERT, UPDATE, DELETE ON google_ml.model_info_table, google_ml.secret_info_table TO alloydbsuperuser WITH GRANT OPTION;
    GRANT USAGE ON SCHEMA google_ml, ai TO alloydbsuperuser WITH GRANT OPTION;
  END IF;
END $$;
