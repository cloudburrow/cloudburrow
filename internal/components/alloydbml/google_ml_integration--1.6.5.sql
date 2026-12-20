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
        'model_qualified_name', coalesce(model_qualified_name, ''))) FROM google_ml.model_info_table), '[]'::json))::text, 60000);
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

-- The generationConfig a prediction function's generateContent request
-- carries, NULL for none (the model's own defaults). ai.if (llm_if) asks
-- for greedy decoding, temperature 0, so the same statement gets the same
-- answer, as BigQuery's AI.IF does (internal/bigqueryfront
-- aiGenerationConfig). #3265: without it the local endpoint sampled at its
-- default temperature 1.0 with a fresh random seed per call (#2107, the
-- Agent Platform default), and ai.if answered 'The Moon is larger than the
-- Earth.' true on one main run and false on the others.
-- UNVERIFIED (re-read 2026-12-20, docs.cloud.google.com/alloydb/docs/ai/
-- evaluate-semantic-queries-ai-operators): Google names no generation
-- setting for ai.if, only that it "returns false if the output isn't
-- clearly detected".
CREATE FUNCTION google_ml._generation_config(fn text) RETURNS json LANGUAGE sql IMMUTABLE AS $$
  SELECT CASE fn WHEN 'llm_if' THEN json_build_object('temperature', 0) END $$;

CREATE FUNCTION google_ml._generate(fn text, counted boolean, m google_ml.model_info_view, prompt text) RETURNS text
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  body jsonb;
  cfg json := google_ml._generation_config(fn);
  resp json;
  out text;
BEGIN
  body := jsonb_build_object('contents', jsonb_build_array(jsonb_build_object('role', 'user',
    'parts', jsonb_build_array(jsonb_build_object('text', prompt)))));
  IF cfg IS NOT NULL THEN
    body := body || jsonb_build_object('generationConfig', cfg);
  END IF;
  resp := google_ml._call(fn, counted, m, body::json, google_ml._headers(m, json_build_object('prompt', prompt)));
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

-- ---------------------------------------------------------------------
-- #2286: the cursor forms, ai.extract and ai.classify (PostgreSQL 18),
-- ai.forecast, auto embeddings and optimized AI functions
-- (reference/model-endpoint, ai/evaluate-semantic-queries-ai-operators,
-- ai/extract-structured-data, ai/classify-text, ai/perform-time-series-
-- forecasting, ai/generate-manage-auto-embeddings-for-tables,
-- ai/accelerate-queries-optimized-functions, read 2026-11-29).
-- ---------------------------------------------------------------------

-- The next n rows of a cursor: each row's first column, as text.
CREATE FUNCTION google_ml._fetch(c refcursor, n integer) RETURNS text[]
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  v text;
  out text[] := '{}';
BEGIN
  FOR i IN 1 .. n LOOP
    FETCH c INTO v;
    EXIT WHEN NOT FOUND;
    out := out || v;
  END LOOP;
  RETURN out;
END $$;

CREATE FUNCTION google_ml._batch(batch_size integer) RETURNS integer
  LANGUAGE plpgsql IMMUTABLE AS $$
BEGIN
  IF batch_size IS NOT NULL AND batch_size < 1 THEN
    RAISE EXCEPTION 'batch_size must be positive, not %', batch_size USING ERRCODE = 'invalid_parameter_value';
  END IF;
  -- "if you don't specify a batch size, the default batch size is 10"
  RETURN coalesce(batch_size, 10);
END $$;

CREATE FUNCTION google_ml._cursor_required(c refcursor) RETURNS void
  LANGUAGE plpgsql IMMUTABLE AS $$
BEGIN
  IF c IS NULL THEN
    RAISE EXCEPTION 'input_cursor must be an open cursor, not NULL' USING ERRCODE = 'null_value_not_allowed';
  END IF;
END $$;

-- A cursor form's prompt for one record: the context prompt, then the
-- record (the examples' 'Is the given statement true? ' || record).
CREATE FUNCTION google_ml._with_prompt(prompt text, input text) RETURNS text
  LANGUAGE sql IMMUTABLE AS $$
    SELECT CASE WHEN input IS NULL THEN NULL
                WHEN coalesce(prompt, '') = '' THEN input
                WHEN prompt ~ '\s$' THEN prompt || input
                ELSE prompt || ' ' || input END
  $$;

-- The cursor forms: each reads its input cursor a batch at a time and
-- returns a cursor of (input, output) rows (evaluate-semantic-queries-ai-
-- operators' FETCH result_cursor INTO rec; rec.input, rec.output).
CREATE FUNCTION ai."if"(prompt text, input_cursor refcursor, batch_size integer DEFAULT NULL, model_id varchar(100) DEFAULT NULL)
  RETURNS refcursor LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  m google_ml.model_info_view;
  n integer := google_ml._batch(batch_size);
  b text[];
  ins text[] := '{}';
  outs boolean[] := '{}';
  first boolean := true;
  p text;
  result refcursor;
BEGIN
  PERFORM google_ml._require('enable_ai_query_engine', true, 'ai.if');
  PERFORM google_ml._cursor_required(input_cursor);
  m := google_ml._llm(model_id);
  LOOP
    b := google_ml._fetch(input_cursor, n);
    EXIT WHEN cardinality(b) = 0;
    FOR i IN 1 .. cardinality(b) LOOP
      p := google_ml._with_prompt(prompt, b[i]);
      ins := ins || b[i];
      outs := outs || CASE WHEN p IS NULL THEN NULL::boolean
        ELSE google_ml._if_answer(google_ml._generate('llm_if', first, m, google_ml._if_prompt(p))) END;
      first := false;
    END LOOP;
  END LOOP;
  OPEN result FOR SELECT u.input, u.output FROM unnest(ins, outs) AS u(input, output);
  RETURN result;
END $$;

CREATE FUNCTION ai.rank(prompt text, input_cursor refcursor, batch_size integer DEFAULT NULL, model_id varchar(100) DEFAULT NULL)
  RETURNS refcursor LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  m google_ml.model_info_view;
  n integer := google_ml._batch(batch_size);
  b text[];
  ins text[] := '{}';
  outs real[] := '{}';
  first boolean := true;
  p text;
  result refcursor;
BEGIN
  PERFORM google_ml._require('enable_ai_query_engine', true, 'ai.rank');
  PERFORM google_ml._cursor_required(input_cursor);
  m := google_ml._llm(model_id);
  LOOP
    b := google_ml._fetch(input_cursor, n);
    EXIT WHEN cardinality(b) = 0;
    FOR i IN 1 .. cardinality(b) LOOP
      p := google_ml._with_prompt(prompt, b[i]);
      ins := ins || b[i];
      outs := outs || CASE WHEN p IS NULL THEN NULL::real
        ELSE google_ml._rank_answer(google_ml._generate('llm_rank', first, m, google_ml._rank_prompt(p))) END;
      first := false;
    END LOOP;
  END LOOP;
  OPEN result FOR SELECT u.input, u.output FROM unnest(ins, outs) AS u(input, output);
  RETURN result;
END $$;

CREATE FUNCTION ai.generate(prompt text, input_cursor refcursor, batch_size integer DEFAULT NULL, model_id varchar(100) DEFAULT NULL)
  RETURNS refcursor LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  m google_ml.model_info_view;
  n integer := google_ml._batch(batch_size);
  b text[];
  ins text[] := '{}';
  outs text[] := '{}';
  first boolean := true;
  p text;
  result refcursor;
BEGIN
  PERFORM google_ml._require('enable_ai_query_engine', true, 'ai.generate');
  PERFORM google_ml._cursor_required(input_cursor);
  m := google_ml._llm(model_id);
  LOOP
    b := google_ml._fetch(input_cursor, n);
    EXIT WHEN cardinality(b) = 0;
    FOR i IN 1 .. cardinality(b) LOOP
      p := google_ml._with_prompt(prompt, b[i]);
      ins := ins || b[i];
      outs := outs || CASE WHEN p IS NULL THEN NULL::text ELSE google_ml._generate('llm_generate', first, m, p) END;
      first := false;
    END LOOP;
  END LOOP;
  OPEN result FOR SELECT u.input, u.output FROM unnest(ins, outs) AS u(input, output);
  RETURN result;
END $$;

CREATE FUNCTION ai.analyze_sentiment(input_cursor refcursor, batch_size integer DEFAULT NULL, model_id varchar(100) DEFAULT NULL)
  RETURNS refcursor LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  m google_ml.model_info_view;
  n integer := google_ml._batch(batch_size);
  b text[];
  ins text[] := '{}';
  outs text[] := '{}';
  first boolean := true;
  result refcursor;
BEGIN
  PERFORM google_ml._require('enable_ai_query_engine', true, 'ai.analyze_sentiment');
  PERFORM google_ml._cursor_required(input_cursor);
  m := google_ml._llm(model_id);
  LOOP
    b := google_ml._fetch(input_cursor, n);
    EXIT WHEN cardinality(b) = 0;
    FOR i IN 1 .. cardinality(b) LOOP
      ins := ins || b[i];
      outs := outs || google_ml._sentiment('llm_sentiment', first, m, b[i]);
      first := false;
    END LOOP;
  END LOOP;
  OPEN result FOR SELECT u.input, u.output FROM unnest(ins, outs) AS u(input, output);
  RETURN result;
END $$;

CREATE FUNCTION ai.summarize(input_cursor refcursor, additional_instructions text DEFAULT NULL, batch_size integer DEFAULT NULL,
    model_id varchar(100) DEFAULT NULL)
  RETURNS refcursor LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  m google_ml.model_info_view;
  n integer := google_ml._batch(batch_size);
  b text[];
  ins text[] := '{}';
  outs text[] := '{}';
  first boolean := true;
  result refcursor;
BEGIN
  PERFORM google_ml._require('enable_preview_ai_functions', false, 'ai.summarize');
  PERFORM google_ml._cursor_required(input_cursor);
  m := google_ml._llm(model_id);
  LOOP
    b := google_ml._fetch(input_cursor, n);
    EXIT WHEN cardinality(b) = 0;
    FOR i IN 1 .. cardinality(b) LOOP
      ins := ins || b[i];
      outs := outs || google_ml._summarize('llm_summarize', first, m, b[i], additional_instructions);
      first := false;
    END LOOP;
  END LOOP;
  OPEN result FOR SELECT u.input, u.output FROM unnest(ins, outs) AS u(input, output);
  RETURN result;
END $$;

-- ai.extract and ai.classify: Preview, PostgreSQL 18 and later.
CREATE FUNCTION google_ml._pg18(what text) RETURNS void
  LANGUAGE plpgsql STABLE AS $$
BEGIN
  IF current_setting('server_version_num')::integer < 180000 THEN
    RAISE EXCEPTION 'The % function is supported on PostgreSQL version 18 and later', what USING ERRCODE = 'feature_not_supported';
  END IF;
  PERFORM google_ml._require('enable_ai_query_engine', true, what);
  PERFORM google_ml._require('enable_preview_ai_functions', false, what);
END $$;

-- A model's answer without the Markdown code fence an LLM may put round it.
CREATE FUNCTION google_ml._unfence(answer text) RETURNS text
  LANGUAGE sql IMMUTABLE AS $$
    SELECT btrim(regexp_replace(regexp_replace(btrim(answer), '^```[A-Za-z]*[ \t]*\n?', ''), '\n?```$', ''))
  $$;

CREATE FUNCTION google_ml._extract(counted boolean, m google_ml.model_info_view, input text, output_schema text) RETURNS text
  LANGUAGE plpgsql VOLATILE AS $$
BEGIN
  IF input IS NULL THEN
    RETURN NULL;
  END IF;
  IF output_schema IS NULL OR btrim(output_schema) = '' THEN
    RAISE EXCEPTION 'Invalid input: output_schema cannot be null or empty.' USING ERRCODE = 'invalid_parameter_value';
  END IF;
  RETURN google_ml._unfence(google_ml._generate('llm_extract', counted, m,
    'Extract structured data from the following text as this specification describes. When the specification is a JSON schema, ' ||
    'answer with one JSON object with exactly its fields; otherwise answer in the form it asks for. Answer with the extracted data alone.' ||
    E'\n\nSpecification:\n' || output_schema || E'\n\nText:\n' || input));
END $$;

CREATE FUNCTION ai.extract(input text, output_schema text, model_id varchar(100) DEFAULT NULL) RETURNS text
  LANGUAGE plpgsql VOLATILE AS $$
BEGIN
  PERFORM google_ml._pg18('ai.extract');
  RETURN google_ml._extract(true, google_ml._llm(model_id), input, output_schema);
END $$;

CREATE FUNCTION ai.extract(inputs text[], output_schema text, batch_size integer DEFAULT 10, model_id varchar(100) DEFAULT NULL) RETURNS text[]
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  m google_ml.model_info_view;
  out text[] := '{}';
BEGIN
  PERFORM google_ml._pg18('ai.extract');
  PERFORM google_ml._batch(batch_size);
  IF inputs IS NULL THEN
    RETURN NULL;
  END IF;
  m := google_ml._llm(model_id);
  FOR i IN 1 .. coalesce(array_length(inputs, 1), 0) LOOP
    out := out || google_ml._extract(i = 1, m, inputs[i], output_schema);
  END LOOP;
  RETURN out;
END $$;

CREATE FUNCTION ai.extract(input_cursor refcursor, output_schema text, batch_size integer DEFAULT NULL, model_id varchar(100) DEFAULT NULL)
  RETURNS refcursor LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  m google_ml.model_info_view;
  n integer := google_ml._batch(batch_size);
  b text[];
  ins text[] := '{}';
  outs text[] := '{}';
  first boolean := true;
  result refcursor;
BEGIN
  PERFORM google_ml._pg18('ai.extract');
  PERFORM google_ml._cursor_required(input_cursor);
  m := google_ml._llm(model_id);
  LOOP
    b := google_ml._fetch(input_cursor, n);
    EXIT WHEN cardinality(b) = 0;
    FOR i IN 1 .. cardinality(b) LOOP
      ins := ins || b[i];
      outs := outs || google_ml._extract(first, m, b[i], output_schema);
      first := false;
    END LOOP;
  END LOOP;
  OPEN result FOR SELECT u.input, u.output FROM unnest(ins, outs) AS u(input, output);
  RETURN result;
END $$;

-- ai.classify's categories: a label each, or label and description pairs
-- (TEXT[][]).
CREATE FUNCTION google_ml._labels(categories text[]) RETURNS TABLE (label text, description text)
  LANGUAGE plpgsql IMMUTABLE AS $$
BEGIN
  IF categories IS NULL OR cardinality(categories) = 0 THEN
    RAISE EXCEPTION 'Invalid input: categories cannot be null or empty.' USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF array_ndims(categories) = 1 THEN
    RETURN QUERY SELECT btrim(c), NULL::text FROM unnest(categories) WITH ORDINALITY AS u(c, o) ORDER BY o;
  ELSIF array_ndims(categories) = 2 THEN
    RETURN QUERY SELECT btrim(categories[i][1]), CASE WHEN array_length(categories, 2) >= 2 THEN categories[i][2] END
      FROM generate_series(array_lower(categories, 1), array_upper(categories, 1)) AS i ORDER BY i;
  ELSE
    RAISE EXCEPTION 'categories must be a one- or two-dimensional text array' USING ERRCODE = 'invalid_parameter_value';
  END IF;
END $$;

CREATE FUNCTION google_ml._classify(counted boolean, m google_ml.model_info_view, input text, categories text[], examples text, output_mode text)
  RETURNS text LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  mode text := lower(coalesce(output_mode, 'single'));
  list text;
  answer text;
  picked text;
BEGIN
  IF mode NOT IN ('single', 'multi') THEN
    RAISE EXCEPTION 'output_mode must be single or multi, not "%"', output_mode USING ERRCODE = 'invalid_parameter_value';
  END IF;
  SELECT string_agg('- ' || l.label || coalesce(': ' || nullif(btrim(l.description), ''), ''), E'\n') INTO list FROM google_ml._labels(categories) l;
  IF input IS NULL THEN
    RETURN NULL;
  END IF;
  answer := google_ml._generate('llm_classify', counted, m,
    CASE WHEN mode = 'single' THEN 'Classify the following text into exactly one of these categories. Answer with that category''s label alone.'
         ELSE 'Classify the following text into every one of these categories that applies. Answer with their labels alone, separated by commas.' END ||
    E'\n\nCategories:\n' || list ||
    coalesce(E'\n\nExamples:\n' || nullif(btrim(examples), ''), '') || E'\n\nText:\n' || input);
  -- The labels the answer names, in the categories' order.
  SELECT string_agg(l.label, ',' ORDER BY l.pos) INTO picked FROM (
    SELECT g.label, row_number() OVER () AS pos FROM google_ml._labels(categories) g) l
   WHERE lower(google_ml._unfence(answer)) ~ ('(^|[^a-z0-9_-])' || regexp_replace(lower(l.label), '([.^$*+?()\[\]{}|\\-])', '\\\1', 'g') || '($|[^a-z0-9_-])');
  IF picked IS NULL THEN
    RETURN NULL;
  END IF;
  IF mode = 'single' THEN
    RETURN split_part(picked, ',', 1);
  END IF;
  RETURN picked;
END $$;

CREATE FUNCTION ai.classify(input text, categories text[], examples text DEFAULT NULL, output_mode varchar DEFAULT 'single',
    model_id varchar(100) DEFAULT NULL) RETURNS text
  LANGUAGE plpgsql VOLATILE AS $$
BEGIN
  PERFORM google_ml._pg18('ai.classify');
  RETURN google_ml._classify(true, google_ml._llm(model_id), input, categories, examples, output_mode);
END $$;

CREATE FUNCTION ai.classify(inputs text[], categories text[], examples text DEFAULT NULL, output_mode varchar DEFAULT 'single',
    batch_size integer DEFAULT 10, model_id varchar(100) DEFAULT NULL) RETURNS text[]
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  m google_ml.model_info_view;
  out text[] := '{}';
BEGIN
  PERFORM google_ml._pg18('ai.classify');
  PERFORM google_ml._batch(batch_size);
  IF inputs IS NULL THEN
    RETURN NULL;
  END IF;
  m := google_ml._llm(model_id);
  FOR i IN 1 .. coalesce(array_length(inputs, 1), 0) LOOP
    out := out || google_ml._classify(i = 1, m, inputs[i], categories, examples, output_mode);
  END LOOP;
  RETURN out;
END $$;

CREATE FUNCTION ai.classify(input_cursor refcursor, categories text[], examples text DEFAULT NULL, output_mode varchar DEFAULT NULL,
    batch_size integer DEFAULT NULL, model_id varchar(100) DEFAULT NULL) RETURNS refcursor
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  m google_ml.model_info_view;
  n integer := google_ml._batch(batch_size);
  b text[];
  ins text[] := '{}';
  outs text[] := '{}';
  first boolean := true;
  result refcursor;
BEGIN
  PERFORM google_ml._pg18('ai.classify');
  PERFORM google_ml._cursor_required(input_cursor);
  m := google_ml._llm(model_id);
  LOOP
    b := google_ml._fetch(input_cursor, n);
    EXIT WHEN cardinality(b) = 0;
    FOR i IN 1 .. cardinality(b) LOOP
      ins := ins || b[i];
      outs := outs || google_ml._classify(first, m, b[i], categories, examples, output_mode);
      first := false;
    END LOOP;
  END LOOP;
  OPEN result FOR SELECT u.input, u.output FROM unnest(ins, outs) AS u(input, output);
  RETURN result;
END $$;

-- ai.forecast (perform-time-series-forecasting, Preview): a registered
-- ts_forecasting model's forecast of a series. Google documents its
-- arguments and their ranges, not its output columns (these are
-- BigQuery's AI.FORECAST's, UNVERIFIED, re-read 2026-11-29) nor what a
-- ts_forecasting model is sent. The model is TimesFM deployed from Model
-- Garden to a Vertex AI endpoint, which the local Agent Platform endpoint
-- serves (#2288); its request and answer are Model Garden's TimesFM
-- serving container's (Google's TimesFM deployment notebook): an
-- {"input", "horizon"} instance of the series' values in timestamp order,
-- and a prediction of point_forecast (the median) and the deciles p10 to
-- p90 of each step. The prediction interval of conf_level is the
-- (1 - conf_level) / 2 and (1 + conf_level) / 2 quantiles, interpolated
-- between the deciles and, past p10 and p90, extended by the normal
-- distribution's quantiles; forecast_timestamp steps on from the last
-- timestamp by the series' median interval. Both are
-- UNVERIFIED, re-read 2026-11-29: perform-time-series-forecasting and
-- Google's model_garden_timesfm_2_0_deployment_on_vertex notebook.

-- The standard normal distribution's quantile (Acklam's approximation,
-- relative error under 1.2e-9).
CREATE FUNCTION google_ml._norm_ppf(p double precision) RETURNS double precision
  LANGUAGE plpgsql IMMUTABLE STRICT AS $$
DECLARE
  a double precision[] := ARRAY[-3.969683028665376e+01, 2.209460984245205e+02, -2.759285104469687e+02, 1.383577518672690e+02,
    -3.066479806614716e+01, 2.506628277459239e+00];
  b double precision[] := ARRAY[-5.447609879822406e+01, 1.615858368580409e+02, -1.556989798598866e+02, 6.680131188771972e+01,
    -1.328068155288572e+01];
  c double precision[] := ARRAY[-7.784894002430293e-03, -3.223964580411365e-01, -2.400758277161838e+00, -2.549732539343734e+00,
    4.374664141464968e+00, 2.938163982698783e+00];
  d double precision[] := ARRAY[7.784695709041462e-03, 3.224671290700398e-01, 2.445134137142996e+00, 3.754408661907416e+00];
  q double precision;
  r double precision;
BEGIN
  IF p <= 0 OR p >= 1 THEN
    RAISE EXCEPTION 'a probability must be between 0 and 1, not %', p USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF p < 0.02425 THEN
    q := sqrt(-2 * ln(p));
    RETURN (((((c[1]*q + c[2])*q + c[3])*q + c[4])*q + c[5])*q + c[6]) / ((((d[1]*q + d[2])*q + d[3])*q + d[4])*q + 1);
  ELSIF p > 1 - 0.02425 THEN
    RETURN -google_ml._norm_ppf(1 - p);
  END IF;
  q := p - 0.5;
  r := q * q;
  RETURN (((((a[1]*r + a[2])*r + a[3])*r + a[4])*r + a[5])*r + a[6])*q / (((((b[1]*r + b[2])*r + b[3])*r + b[4])*r + b[5])*r + 1);
END $$;

-- The level-p quantile of one step, from its deciles deciles[1..9] (0.1 to
-- 0.9): interpolated between them, and past them the normal
-- distribution's spread of the outer decile from the median.
CREATE FUNCTION google_ml._forecast_quantile(deciles double precision[], p double precision) RETURNS double precision
  LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE
  i integer;
  f double precision;
BEGIN
  IF deciles IS NULL OR cardinality(deciles) <> 9 OR array_position(deciles, NULL) IS NOT NULL THEN
    RETURN NULL;
  END IF;
  IF p < 0.1 THEN
    RETURN deciles[5] - (deciles[5] - deciles[1]) * google_ml._norm_ppf(1 - p) / google_ml._norm_ppf(0.9);
  ELSIF p > 0.9 THEN
    RETURN deciles[5] + (deciles[9] - deciles[5]) * google_ml._norm_ppf(p) / google_ml._norm_ppf(0.9);
  END IF;
  f := p * 10;
  i := least(floor(f)::integer, 8);
  RETURN deciles[i] + (deciles[i + 1] - deciles[i]) * (f - i);
END $$;

CREATE FUNCTION ai.forecast(model_id varchar(100), source_table text DEFAULT NULL, source_query text DEFAULT NULL,
    data_col text DEFAULT NULL, timestamp_col text DEFAULT NULL, horizon integer DEFAULT NULL, conf_level double precision DEFAULT NULL)
  RETURNS TABLE (forecast_timestamp timestamptz, forecast_value double precision, confidence_level double precision,
    prediction_interval_lower_bound double precision, prediction_interval_upper_bound double precision)
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  m google_ml.model_info_view;
  src text;
  vals double precision[];
  stamps timestamptz[];
  step interval;
  resp json;
  pred json;
  points double precision[];
  deciles double precision[];
  k integer;
  j integer;
BEGIN
  PERFORM google_ml._require('enable_forecasting', false, 'ai.forecast');
  m := google_ml._model(model_id, NULL);
  IF m.model_type <> 'ts_forecasting' THEN
    RAISE EXCEPTION 'model "%" is a % model, not a ts_forecasting model', model_id, m.model_type USING ERRCODE = 'wrong_object_type';
  END IF;
  IF (source_table IS NULL) = (source_query IS NULL) THEN
    RAISE EXCEPTION 'ai.forecast takes either source_table or source_query' USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF data_col IS NULL OR timestamp_col IS NULL THEN
    RAISE EXCEPTION 'ai.forecast needs data_col and timestamp_col' USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF horizon IS NULL OR horizon < 1 OR horizon > 128 THEN
    RAISE EXCEPTION 'horizon must be from 1 to 128, not %', coalesce(horizon::text, 'NULL') USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF conf_level IS NULL OR conf_level <= 0 OR conf_level >= 1 THEN
    RAISE EXCEPTION 'conf_level must be greater than 0 and less than 1, not %', coalesce(conf_level::text, 'NULL') USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF source_table IS NOT NULL THEN
    src := source_table::regclass::text;
  ELSIF btrim(source_query) LIKE '(%' THEN
    src := source_query;
  ELSE
    src := '(' || source_query || ') AS ai_forecast_source';
  END IF;
  BEGIN
    EXECUTE format('SELECT array_agg(%1$I::double precision ORDER BY %2$I), array_agg(%2$I::timestamptz ORDER BY %2$I) '
      'FROM %3$s WHERE %1$I IS NOT NULL AND %2$I IS NOT NULL', data_col, timestamp_col, src) INTO vals, stamps;
  EXCEPTION WHEN cannot_coerce OR datatype_mismatch THEN
    RAISE EXCEPTION 'timestamp_col "%" must be a date or timestamp column, and data_col "%" a numeric one', timestamp_col, data_col
      USING ERRCODE = 'datatype_mismatch';
  END;
  IF coalesce(cardinality(vals), 0) < 2 THEN
    RAISE EXCEPTION 'data_col "%" must contain more than one value', data_col USING ERRCODE = 'invalid_parameter_value';
  END IF;
  SELECT percentile_disc(0.5) WITHIN GROUP (ORDER BY d) INTO step
    FROM (SELECT s - lag(s) OVER (ORDER BY o) AS d FROM unnest(stamps) WITH ORDINALITY AS u(s, o)) x WHERE d IS NOT NULL;
  IF step IS NULL OR step <= interval '0' THEN
    RAISE EXCEPTION 'timestamp_col "%" must hold more than one distinct timestamp', timestamp_col USING ERRCODE = 'invalid_parameter_value';
  END IF;
  resp := google_ml._call('ts_forecast', true, m, json_build_object('instances', json_build_array(json_build_object('input', vals, 'horizon', horizon))),
    google_ml._headers(m, vals::text));
  pred := resp->'predictions'->0;
  IF json_typeof(pred->'point_forecast') IS DISTINCT FROM 'array' OR json_array_length(pred->'point_forecast') < horizon THEN
    RAISE EXCEPTION 'model "%" answered no forecast of % steps: %', model_id, horizon, left(resp::text, 2000)
      USING ERRCODE = 'external_routine_exception';
  END IF;
  SELECT array_agg(v::double precision ORDER BY o) INTO points FROM json_array_elements_text(pred->'point_forecast') WITH ORDINALITY AS e(v, o);
  FOR k IN 1 .. horizon LOOP
    deciles := NULL;
    IF json_typeof(pred->'p10') = 'array' THEN
      deciles := '{}';
      FOR j IN 1 .. 9 LOOP
        deciles := deciles || (pred->('p' || (j * 10))->>(k - 1))::double precision;
      END LOOP;
    END IF;
    forecast_timestamp := stamps[cardinality(stamps)] + step * k;
    forecast_value := points[k];
    confidence_level := conf_level;
    prediction_interval_lower_bound := google_ml._forecast_quantile(deciles, (1 - conf_level) / 2);
    prediction_interval_upper_bound := google_ml._forecast_quantile(deciles, (1 + conf_level) / 2);
    RETURN NEXT;
  END LOOP;
END $$;

CREATE FUNCTION google_ml.forecast(model_id varchar(100), source_table text DEFAULT NULL, source_query text DEFAULT NULL,
    data_col text DEFAULT NULL, timestamp_col text DEFAULT NULL, horizon integer DEFAULT NULL, conf_level double precision DEFAULT NULL)
  RETURNS TABLE (forecast_timestamp timestamptz, forecast_value double precision, confidence_level double precision,
    prediction_interval_lower_bound double precision, prediction_interval_upper_bound double precision)
  LANGUAGE sql VOLATILE AS $$ SELECT * FROM ai.forecast(model_id, source_table, source_query, data_col, timestamp_col, horizon, conf_level) $$;

CREATE FUNCTION google_ml."if"(prompt text, input_cursor refcursor, batch_size integer DEFAULT NULL, model_id varchar(100) DEFAULT NULL)
  RETURNS refcursor LANGUAGE sql VOLATILE AS $$ SELECT ai."if"(prompt, input_cursor, batch_size, model_id) $$;
CREATE FUNCTION google_ml.rank(prompt text, input_cursor refcursor, batch_size integer DEFAULT NULL, model_id varchar(100) DEFAULT NULL)
  RETURNS refcursor LANGUAGE sql VOLATILE AS $$ SELECT ai.rank(prompt, input_cursor, batch_size, model_id) $$;
CREATE FUNCTION google_ml.generate(prompt text, input_cursor refcursor, batch_size integer DEFAULT NULL, model_id varchar(100) DEFAULT NULL)
  RETURNS refcursor LANGUAGE sql VOLATILE AS $$ SELECT ai.generate(prompt, input_cursor, batch_size, model_id) $$;
CREATE FUNCTION google_ml.analyze_sentiment(input_cursor refcursor, batch_size integer DEFAULT NULL, model_id varchar(100) DEFAULT NULL)
  RETURNS refcursor LANGUAGE sql VOLATILE AS $$ SELECT ai.analyze_sentiment(input_cursor, batch_size, model_id) $$;
CREATE FUNCTION google_ml.summarize(input_cursor refcursor, additional_instructions text DEFAULT NULL, batch_size integer DEFAULT NULL,
    model_id varchar(100) DEFAULT NULL)
  RETURNS refcursor LANGUAGE sql VOLATILE AS $$ SELECT ai.summarize(input_cursor, additional_instructions, batch_size, model_id) $$;
CREATE FUNCTION google_ml.extract(input text, output_schema text, model_id varchar(100) DEFAULT NULL) RETURNS text
  LANGUAGE sql VOLATILE AS $$ SELECT ai.extract(input, output_schema, model_id) $$;
CREATE FUNCTION google_ml.extract(inputs text[], output_schema text, batch_size integer DEFAULT 10, model_id varchar(100) DEFAULT NULL) RETURNS text[]
  LANGUAGE sql VOLATILE AS $$ SELECT ai.extract(inputs, output_schema, batch_size, model_id) $$;
CREATE FUNCTION google_ml.extract(input_cursor refcursor, output_schema text, batch_size integer DEFAULT NULL, model_id varchar(100) DEFAULT NULL)
  RETURNS refcursor LANGUAGE sql VOLATILE AS $$ SELECT ai.extract(input_cursor, output_schema, batch_size, model_id) $$;
CREATE FUNCTION google_ml.classify(input text, categories text[], examples text DEFAULT NULL, output_mode varchar DEFAULT 'single',
    model_id varchar(100) DEFAULT NULL) RETURNS text
  LANGUAGE sql VOLATILE AS $$ SELECT ai.classify(input, categories, examples, output_mode, model_id) $$;
CREATE FUNCTION google_ml.classify(inputs text[], categories text[], examples text DEFAULT NULL, output_mode varchar DEFAULT 'single',
    batch_size integer DEFAULT 10, model_id varchar(100) DEFAULT NULL) RETURNS text[]
  LANGUAGE sql VOLATILE AS $$ SELECT ai.classify(inputs, categories, examples, output_mode, batch_size, model_id) $$;
CREATE FUNCTION google_ml.classify(input_cursor refcursor, categories text[], examples text DEFAULT NULL, output_mode varchar DEFAULT NULL,
    batch_size integer DEFAULT NULL, model_id varchar(100) DEFAULT NULL) RETURNS refcursor
  LANGUAGE sql VOLATILE AS $$ SELECT ai.classify(input_cursor, categories, examples, output_mode, batch_size, model_id) $$;

-- Tells the gateway of an event node/mlintegration/* counts. Never fails.
CREATE FUNCTION google_ml._event(kind text, status text) RETURNS void
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  gw text := google_ml._setting('cloudburrow.ml_gateway', '');
  r record;
BEGIN
  IF gw = '' THEN
    RETURN;
  END IF;
  SELECT * INTO r FROM google_ml.cloudburrow_post(gw || '/event', ARRAY['Content-Type: application/json'],
    json_build_object('server', google_ml._setting('cloudburrow.ml_server', ''), 'kind', kind, 'status', status)::text, 60000);
  IF r.status <> 200 THEN
    RAISE LOG 'google_ml_integration: the model gateway refused the % event: % %', kind, r.status, left(r.response, 500);
  END IF;
EXCEPTION WHEN OTHERS THEN
  -- A metric's count, never the caller's failure: the server's log says so.
  RAISE LOG 'google_ml_integration: the model gateway was not told of %: %', kind, SQLERRM;
END $$;

-- Auto embeddings (generate-manage-auto-embeddings-for-tables): a table's
-- embedding columns' settings and their generation's progress, which
-- every user may read and a user granted INSERT, UPDATE and DELETE on both
-- may manage.
CREATE TABLE google_ml.embed_gen_settings (
  table_oid oid NOT NULL,
  table_name text NOT NULL,
  content_column text NOT NULL,
  embedding_column text NOT NULL,
  model_id varchar(100) NOT NULL,
  batch_size integer NOT NULL,
  incremental_refresh_mode text NOT NULL,
  tracking_column text,
  create_time timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (table_oid, embedding_column)
);
CREATE TABLE google_ml.embed_gen_progress (
  table_oid oid NOT NULL,
  table_name text NOT NULL,
  content_column text NOT NULL,
  embedding_column text NOT NULL,
  model_id varchar(100) NOT NULL,
  operation text NOT NULL,
  status text NOT NULL,
  start_time timestamptz NOT NULL,
  end_time timestamptz,
  rows_processed bigint NOT NULL DEFAULT 0,
  total_rows bigint NOT NULL DEFAULT 0,
  partition_root text,
  error_message text,
  PRIMARY KEY (table_oid, embedding_column)
);

CREATE VIEW google_ml.embedding_progress_view AS
  SELECT table_name, content_column, embedding_column, model_id,
         round(CASE WHEN total_rows > 0 THEN least(100.0, 100.0 * rows_processed / total_rows) ELSE 100 END, 2) AS percent_progress,
         status, coalesce(end_time, clock_timestamp()) - start_time AS elapsed_time, rows_processed, partition_root
    FROM google_ml.embed_gen_progress;
CREATE VIEW ai.embedding_progress_view AS SELECT * FROM google_ml.embedding_progress_view;

-- The tracking column manual refresh adds (its name is CloudBurrow's:
-- Google documents only "a new boolean tracking column").
CREATE FUNCTION google_ml._tracking_column(embedding_column text) RETURNS text
  LANGUAGE sql IMMUTABLE AS $$ SELECT left(embedding_column || '_ai_stale', 63) $$;

-- The trigger that keeps a column's embeddings: in manual mode it marks a
-- row whose content is new or changed stale; in transactional mode it
-- embeds the content in the same transaction. Its arguments: the content,
-- embedding and tracking columns, the model, the mode.
CREATE FUNCTION google_ml._embedding_trigger() RETURNS trigger
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  content_col text := TG_ARGV[0];
  embedding_col text := TG_ARGV[1];
  tracking_col text := TG_ARGV[2];
  model text := TG_ARGV[3];
  mode text := TG_ARGV[4];
  content text := to_jsonb(NEW)->>content_col;
  vec real[];
BEGIN
  IF TG_OP = 'UPDATE' AND (to_jsonb(OLD)->content_col) IS NOT DISTINCT FROM (to_jsonb(NEW)->content_col) THEN
    RETURN NEW;
  END IF;
  IF mode = 'transactional' THEN
    IF content IS NOT NULL THEN
      vec := google_ml._embed('text_embedding', true, google_ml._model(model, NULL), content);
    END IF;
    NEW := jsonb_populate_record(NEW, jsonb_build_object(embedding_col, to_jsonb(vec)));
  ELSE
    NEW := jsonb_populate_record(NEW, jsonb_build_object(tracking_col, content IS NOT NULL));
  END IF;
  RETURN NEW;
END $$;

-- One batch request's body for texts, by the model's batch format.
CREATE FUNCTION google_ml._batch_body(m google_ml.model_info_view, texts text[]) RETURNS json
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  body json;
BEGIN
  IF m.model_batch_in_transform_fn IS NOT NULL THEN
    EXECUTE format('SELECT %s($1, $2)::json', m.model_batch_in_transform_fn) INTO body USING m.model_id, texts;
  ELSIF m.model_provider = 'google' AND m.model_type = 'multimodal_embedding' THEN
    body := json_build_object('instances', (SELECT json_agg(json_build_object('text', t) ORDER BY o) FROM unnest(texts) WITH ORDINALITY u(t, o)));
  ELSIF m.model_provider = 'google' THEN
    body := json_build_object('instances', (SELECT json_agg(json_build_object('content', t) ORDER BY o) FROM unnest(texts) WITH ORDINALITY u(t, o)));
  ELSIF m.model_provider = 'open_ai' THEN
    body := json_build_object('input', to_json(texts), 'model', m.model_qualified_name);
  ELSE
    RAISE EXCEPTION 'model "%" needs model_batch_in_transform_fn and model_batch_out_transform_fn for auto embeddings: % models have no built-in batch format',
      m.model_id, m.model_provider USING ERRCODE = 'invalid_parameter_value';
  END IF;
  RETURN body;
END $$;

-- The i-th embedding of a batch response.
CREATE FUNCTION google_ml._batch_vectors(m google_ml.model_info_view, resp json, n integer) RETURNS real[][]
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  out real[][];
  fn text := m.model_batch_out_transform_fn;
BEGIN
  IF fn IS NOT NULL THEN
    -- The JSONB variant of the function when there is one.
    IF to_regprocedure(fn || '(character varying, jsonb)') IS NOT NULL THEN
      EXECUTE format('SELECT %s($1, $2::jsonb)::real[][]', fn) INTO out USING m.model_id, resp;
    ELSE
      EXECUTE format('SELECT %s($1, $2)::real[][]', fn) INTO out USING m.model_id, resp;
    END IF;
  ELSIF m.model_provider = 'google' AND m.model_type = 'multimodal_embedding' THEN
    SELECT array_agg(ARRAY(SELECT v::real FROM json_array_elements_text(p->'textEmbedding') v) ORDER BY o) INTO out
      FROM json_array_elements(resp->'predictions') WITH ORDINALITY e(p, o);
  ELSIF m.model_provider = 'google' THEN
    SELECT array_agg(ARRAY(SELECT v::real FROM json_array_elements_text(p->'embeddings'->'values') v) ORDER BY o) INTO out
      FROM json_array_elements(resp->'predictions') WITH ORDINALITY e(p, o);
  ELSE
    SELECT array_agg(ARRAY(SELECT v::real FROM json_array_elements_text(d->'embedding') v) ORDER BY coalesce((d->>'index')::integer, o::integer)) INTO out
      FROM json_array_elements(resp->'data') WITH ORDINALITY e(d, o);
  END IF;
  IF out IS NULL OR array_length(out, 1) IS DISTINCT FROM n THEN
    RAISE EXCEPTION 'AutoEmbeddingGeneration: model "%" answered % embeddings for % inputs', m.model_id, coalesce(array_length(out, 1), 0), n
      USING ERRCODE = 'external_routine_exception';
  END IF;
  RETURN out;
END $$;

-- One batch of a table's rows to embed: those stale (manual mode) or with
-- no embedding (transactional), locked as they are embedded. The rows
-- embedded.
CREATE FUNCTION google_ml._embed_batch(rel regclass, s google_ml.embed_gen_settings, m google_ml.model_info_view, n integer)
  RETURNS integer LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  todo text := CASE WHEN s.tracking_column IS NOT NULL THEN format('%I', s.tracking_column) ELSE format('%I IS NULL', s.embedding_column) END;
  oids oid[];
  tids tid[];
  texts text[];
  body json;
  resp json;
  vecs real[][];
  coltype text;
  attempt integer := 0;
BEGIN
  -- One pass, so the three arrays are in the same order.
  EXECUTE format('SELECT array_agg(tableoid), array_agg(ctid), array_agg(c) FROM ('
    'SELECT tableoid, ctid, %1$I::text AS c FROM %2$s WHERE %3$s AND %1$I IS NOT NULL LIMIT %4$s FOR UPDATE SKIP LOCKED) s',
    s.content_column, rel, todo, n) INTO oids, tids, texts;
  IF texts IS NULL THEN
    RETURN 0;
  END IF;
  body := google_ml._batch_body(m, texts);
  IF octet_length(body::text) > 4 * 1024 * 1024 THEN
    RAISE EXCEPTION 'AutoEmbeddingGeneration: Request size is greater than 4MB' USING ERRCODE = 'program_limit_exceeded';
  END IF;
  -- Transient failures (quota, a provider's 5xx, the connection) are
  -- retried before the call fails.
  LOOP
    attempt := attempt + 1;
    BEGIN
      resp := google_ml._call('', false, m, body, google_ml._headers(m, texts[1]));
      EXIT;
    EXCEPTION WHEN external_routine_exception OR connection_exception THEN
      IF attempt >= 3 OR SQLERRM !~ '(status (429|5[0-9][0-9])|could not be reached|failed:)' THEN
        RAISE;
      END IF;
      PERFORM pg_sleep(attempt);
    END;
  END LOOP;
  vecs := google_ml._batch_vectors(m, resp, cardinality(texts));
  SELECT format_type(a.atttypid, a.atttypmod) INTO coltype FROM pg_attribute a WHERE a.attrelid = rel AND a.attname = s.embedding_column;
  FOR i IN 1 .. cardinality(texts) LOOP
    EXECUTE format('UPDATE %s SET %I = $1::%s%s WHERE tableoid = $2 AND ctid = $3', rel, s.embedding_column, coltype,
      CASE WHEN s.tracking_column IS NOT NULL THEN format(', %I = false', s.tracking_column) ELSE '' END)
      USING ARRAY(SELECT unnest(vecs[i:i][:])), oids[i], tids[i];
  END LOOP;
  RETURN cardinality(texts);
END $$;

-- Embeds rel's rows to embed, a batch a transaction, recording progress
-- (ai.embedding_progress_view) and the call's node/mlintegration/* count.
CREATE PROCEDURE google_ml._generate_embeddings(rel regclass, root regclass, embedding_column text, operation text, batch_size integer)
  LANGUAGE plpgsql AS $$
#variable_conflict use_column
DECLARE
  s google_ml.embed_gen_settings;
  m google_ml.model_info_view;
  todo text;
  total bigint;
  done bigint := 0;
  got integer;
  err text;
  kind text := CASE WHEN _generate_embeddings.operation = 'refresh' THEN 'refresh_bulk' ELSE 'incremental_bulk' END;
BEGIN
  SELECT * INTO s FROM google_ml.embed_gen_settings g WHERE g.table_oid = _generate_embeddings.root AND g.embedding_column = _generate_embeddings.embedding_column;
  m := google_ml._model(s.model_id, NULL);
  todo := CASE WHEN s.tracking_column IS NOT NULL THEN format('%I', s.tracking_column) ELSE format('%I IS NULL', s.embedding_column) END;
  EXECUTE format('SELECT count(*) FROM %s WHERE %s AND %I IS NOT NULL', _generate_embeddings.rel, todo, s.content_column) INTO total;
  INSERT INTO google_ml.embed_gen_progress AS p (table_oid, table_name, content_column, embedding_column, model_id, operation, status, start_time,
      rows_processed, total_rows, partition_root)
    VALUES (_generate_embeddings.rel, _generate_embeddings.rel::text, s.content_column, s.embedding_column, s.model_id, _generate_embeddings.operation,
      'running', clock_timestamp(), 0, total,
      CASE WHEN _generate_embeddings.rel <> _generate_embeddings.root OR (SELECT relkind FROM pg_class WHERE oid = _generate_embeddings.root) = 'p'
           THEN _generate_embeddings.root::text END)
  ON CONFLICT (table_oid, embedding_column) DO UPDATE SET model_id = EXCLUDED.model_id, operation = EXCLUDED.operation, status = 'running',
    start_time = EXCLUDED.start_time, end_time = NULL, rows_processed = 0, total_rows = EXCLUDED.total_rows,
    partition_root = EXCLUDED.partition_root, error_message = NULL;
  IF kind = 'refresh_bulk' THEN
    PERFORM google_ml._event(kind, 'total');
  END IF;
  COMMIT;
  LOOP
    err := NULL;
    BEGIN
      got := google_ml._embed_batch(_generate_embeddings.rel, s, m, coalesce(_generate_embeddings.batch_size, s.batch_size));
    EXCEPTION WHEN OTHERS THEN
      err := SQLERRM;
    END;
    IF err IS NOT NULL THEN
      UPDATE google_ml.embed_gen_progress p SET status = 'failed', end_time = clock_timestamp(), error_message = err
       WHERE p.table_oid = _generate_embeddings.rel AND p.embedding_column = s.embedding_column;
      PERFORM google_ml._event(kind, 'failure');
      COMMIT;
      RAISE EXCEPTION 'AutoEmbeddingGeneration: %', err USING ERRCODE = 'external_routine_exception';
    END IF;
    EXIT WHEN got = 0;
    done := done + got;
    UPDATE google_ml.embed_gen_progress p SET rows_processed = done, total_rows = greatest(p.total_rows, done)
     WHERE p.table_oid = _generate_embeddings.rel AND p.embedding_column = s.embedding_column;
    COMMIT;
  END LOOP;
  UPDATE google_ml.embed_gen_progress p SET status = 'success', end_time = clock_timestamp(), total_rows = greatest(p.total_rows, done)
   WHERE p.table_oid = _generate_embeddings.rel AND p.embedding_column = s.embedding_column;
  PERFORM google_ml._event(kind, 'success');
  COMMIT;
END $$;

CREATE FUNCTION google_ml._embedding_table(table_name text) RETURNS regclass
  LANGUAGE plpgsql STABLE AS $$
DECLARE
  rel regclass := to_regclass(table_name);
BEGIN
  IF rel IS NULL THEN
    RAISE EXCEPTION 'relation "%" does not exist', table_name USING ERRCODE = 'undefined_table';
  END IF;
  RETURN rel;
END $$;

CREATE PROCEDURE google_ml.initialize_embeddings(model_id varchar(100), table_name text, content_column text, embedding_column text,
    batch_size integer DEFAULT NULL, incremental_refresh_mode text DEFAULT 'manual')
  LANGUAGE plpgsql AS $$
#variable_conflict use_column
DECLARE
  rel regclass;
  c pg_class;
  m google_ml.model_info_view;
  ctype oid;
  etype text;
  mode text := lower(coalesce(initialize_embeddings.incremental_refresh_mode, 'manual'));
  n integer;
  tracking text;
BEGIN
  PERFORM google_ml._require('enable_model_support', true, 'ai.initialize_embeddings');
  PERFORM google_ml._require('enable_faster_embedding_generation', false, 'ai.initialize_embeddings');
  rel := google_ml._embedding_table(initialize_embeddings.table_name);
  SELECT * INTO c FROM pg_class WHERE oid = rel;
  IF c.relkind NOT IN ('r', 'p') OR c.relpersistence <> 'p' THEN
    RAISE EXCEPTION 'auto vector embeddings support only regular and partitioned tables: "%" is not one', rel USING ERRCODE = 'wrong_object_type';
  END IF;
  IF c.relispartition THEN
    RAISE EXCEPTION 'initialize embeddings on the root partitioned table of "%", %', rel, pg_partition_root(rel) USING ERRCODE = 'wrong_object_type';
  END IF;
  SELECT a.atttypid INTO ctype FROM pg_attribute a WHERE a.attrelid = rel AND a.attname = initialize_embeddings.content_column AND NOT a.attisdropped AND a.attnum > 0;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'column "%" of relation "%" does not exist', initialize_embeddings.content_column, rel USING ERRCODE = 'undefined_column';
  END IF;
  IF ctype NOT IN ('text'::regtype, 'varchar'::regtype, 'bpchar'::regtype) THEN
    RAISE EXCEPTION 'content_column "%" must be text, varchar or char, not %', initialize_embeddings.content_column, format_type(ctype, NULL)
      USING ERRCODE = 'datatype_mismatch';
  END IF;
  SELECT t.typname INTO etype FROM pg_attribute a JOIN pg_type t ON t.oid = a.atttypid
   WHERE a.attrelid = rel AND a.attname = initialize_embeddings.embedding_column AND NOT a.attisdropped AND a.attnum > 0;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'column "%" of relation "%" does not exist', initialize_embeddings.embedding_column, rel USING ERRCODE = 'undefined_column';
  END IF;
  IF etype NOT IN ('vector', '_float4', '_float8') THEN
    RAISE EXCEPTION 'embedding_column "%" must be vector, real[] or double precision[]', initialize_embeddings.embedding_column
      USING ERRCODE = 'datatype_mismatch';
  END IF;
  n := coalesce(initialize_embeddings.batch_size, nullif(google_ml._setting('google_ml_integration.default_batch_size', ''), '')::integer, 50);
  IF n < 1 OR n > 2048 THEN
    RAISE EXCEPTION 'batch_size must be between 1 and 2048, not %', n USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF mode NOT IN ('manual', 'transactional') THEN
    RAISE EXCEPTION 'incremental_refresh_mode must be manual or transactional, not "%"', initialize_embeddings.incremental_refresh_mode
      USING ERRCODE = 'invalid_parameter_value';
  END IF;
  m := google_ml._model(initialize_embeddings.model_id, NULL);
  IF m.model_type NOT IN ('text_embedding', 'multimodal_embedding') THEN
    RAISE EXCEPTION 'model "%" is a % model, not a text_embedding model', m.model_id, m.model_type USING ERRCODE = 'wrong_object_type';
  END IF;
  IF m.model_provider NOT IN ('google', 'open_ai') AND (m.model_batch_in_transform_fn IS NULL OR m.model_batch_out_transform_fn IS NULL) THEN
    RAISE EXCEPTION 'model "%" needs model_batch_in_transform_fn and model_batch_out_transform_fn for auto embeddings', m.model_id
      USING ERRCODE = 'invalid_parameter_value';
  END IF;
  IF mode = 'transactional' THEN
    IF NOT pg_has_role(current_user, c.relowner, 'MEMBER') THEN
      RAISE EXCEPTION 'must be owner of table % to use the transactional incremental refresh mode', c.relname USING ERRCODE = 'insufficient_privilege';
    END IF;
    IF m.model_provider NOT IN ('google', 'open_ai') AND (m.model_in_transform_fn IS NULL OR m.model_out_transform_fn IS NULL) THEN
      RAISE EXCEPTION 'model "%" needs model_in_transform_fn and model_out_transform_fn for the transactional incremental refresh mode', m.model_id
        USING ERRCODE = 'invalid_parameter_value';
    END IF;
  END IF;
  IF EXISTS (SELECT 1 FROM google_ml.embed_gen_settings g WHERE g.table_oid = rel AND g.embedding_column = initialize_embeddings.embedding_column) THEN
    RAISE EXCEPTION 'auto embeddings of column "%" of "%" are configured already: call ai.drop_embedding_config first', initialize_embeddings.embedding_column, rel
      USING ERRCODE = 'duplicate_object';
  END IF;
  IF mode = 'manual' THEN
    tracking := google_ml._tracking_column(initialize_embeddings.embedding_column);
    -- Every row with content is to embed.
    EXECUTE format('ALTER TABLE %s ADD COLUMN IF NOT EXISTS %I boolean DEFAULT true', rel, tracking);
    EXECUTE format('UPDATE %s SET %I = false WHERE %I IS NULL AND %I', rel, tracking, initialize_embeddings.content_column, tracking);
  END IF;
  EXECUTE format('CREATE TRIGGER %I BEFORE INSERT OR UPDATE OF %I ON %s FOR EACH ROW EXECUTE FUNCTION google_ml._embedding_trigger(%L, %L, %L, %L, %L)',
    left(initialize_embeddings.embedding_column || '_ai_embedding', 63), initialize_embeddings.content_column, rel, initialize_embeddings.content_column,
    initialize_embeddings.embedding_column, coalesce(tracking, ''), m.model_id, mode);
  INSERT INTO google_ml.embed_gen_settings (table_oid, table_name, content_column, embedding_column, model_id, batch_size, incremental_refresh_mode, tracking_column)
    VALUES (rel, rel::text, initialize_embeddings.content_column, initialize_embeddings.embedding_column, m.model_id, n, mode, tracking);
  COMMIT;
  CALL google_ml._generate_embeddings(rel, rel, initialize_embeddings.embedding_column, 'initialize', n);
END $$;

-- The settings of rel's (or its partition root's) embedding column.
CREATE FUNCTION google_ml._embedding_settings(rel regclass, embedding_column text) RETURNS google_ml.embed_gen_settings
  LANGUAGE plpgsql STABLE AS $$
#variable_conflict use_column
DECLARE
  s google_ml.embed_gen_settings;
BEGIN
  SELECT * INTO s FROM google_ml.embed_gen_settings g
   WHERE g.table_oid IN (rel, coalesce(pg_partition_root(rel), rel)) AND g.embedding_column = _embedding_settings.embedding_column
   ORDER BY g.table_oid = rel DESC LIMIT 1;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'auto embeddings are not configured for column "%" of "%": call ai.initialize_embeddings first', _embedding_settings.embedding_column, rel
      USING ERRCODE = 'undefined_object';
  END IF;
  RETURN s;
END $$;

CREATE PROCEDURE google_ml.refresh_embeddings(table_name text, embedding_column text, batch_size integer DEFAULT NULL)
  LANGUAGE plpgsql AS $$
#variable_conflict use_column
DECLARE
  rel regclass;
  s google_ml.embed_gen_settings;
BEGIN
  PERFORM google_ml._require('enable_model_support', true, 'ai.refresh_embeddings');
  PERFORM google_ml._require('enable_faster_embedding_generation', false, 'ai.refresh_embeddings');
  rel := google_ml._embedding_table(refresh_embeddings.table_name);
  s := google_ml._embedding_settings(rel, refresh_embeddings.embedding_column);
  IF s.incremental_refresh_mode = 'transactional' THEN
    RAISE EXCEPTION 'ai.refresh_embeddings is disabled for column "%" of "%": its incremental_refresh_mode is transactional, which keeps its embeddings in sync',
      refresh_embeddings.embedding_column, rel USING ERRCODE = 'object_not_in_prerequisite_state';
  END IF;
  IF refresh_embeddings.batch_size IS NOT NULL AND (refresh_embeddings.batch_size < 1 OR refresh_embeddings.batch_size > 2048) THEN
    RAISE EXCEPTION 'batch_size must be between 1 and 2048, not %', refresh_embeddings.batch_size USING ERRCODE = 'invalid_parameter_value';
  END IF;
  CALL google_ml._generate_embeddings(rel, s.table_oid::regclass, s.embedding_column, 'refresh', refresh_embeddings.batch_size);
END $$;

-- Removes a table's auto embeddings settings: one embedding column's, or
-- every one's (Google's CALL ai.drop_embedding_config(table_name =>
-- 'my_table')). The embeddings stay.
CREATE PROCEDURE google_ml.drop_embedding_config(table_name text, embedding_column text DEFAULT NULL)
  LANGUAGE plpgsql AS $$
#variable_conflict use_column
DECLARE
  rel regclass;
  s google_ml.embed_gen_settings;
  found boolean := false;
BEGIN
  rel := google_ml._embedding_table(drop_embedding_config.table_name);
  FOR s IN SELECT * FROM google_ml.embed_gen_settings g WHERE g.table_oid = coalesce(pg_partition_root(rel), rel)
      AND (drop_embedding_config.embedding_column IS NULL OR g.embedding_column = drop_embedding_config.embedding_column) LOOP
    found := true;
    EXECUTE format('DROP TRIGGER IF EXISTS %I ON %s', left(s.embedding_column || '_ai_embedding', 63), s.table_oid::regclass);
    IF s.tracking_column IS NOT NULL THEN
      EXECUTE format('ALTER TABLE %s DROP COLUMN IF EXISTS %I', s.table_oid::regclass, s.tracking_column);
    END IF;
    -- The table's progress, or its partitions' (pg_partition_tree lists
    -- nothing for a table that is not partitioned).
    DELETE FROM google_ml.embed_gen_progress p WHERE p.embedding_column = s.embedding_column
       AND (p.table_oid = s.table_oid OR p.table_oid IN (SELECT t.relid FROM pg_partition_tree(s.table_oid::regclass) t));
    DELETE FROM google_ml.embed_gen_settings g WHERE g.table_oid = s.table_oid AND g.embedding_column = s.embedding_column;
  END LOOP;
  IF NOT found THEN
    RAISE EXCEPTION 'auto embeddings are not configured for %', CASE WHEN drop_embedding_config.embedding_column IS NULL THEN format('"%s"', rel)
      ELSE format('column "%s" of "%s"', drop_embedding_config.embedding_column, rel) END USING ERRCODE = 'undefined_object';
  END IF;
END $$;

-- Makes a table attachable as a partition of parent_table: the embedding
-- and tracking columns its auto embeddings need.
CREATE PROCEDURE google_ml.embedding_prepare_partition(parent_table text, child_table text)
  LANGUAGE plpgsql AS $$
DECLARE
  parent regclass := google_ml._embedding_table(parent_table);
  child regclass := google_ml._embedding_table(child_table);
  s google_ml.embed_gen_settings;
  etype text;
BEGIN
  FOR s IN SELECT * FROM google_ml.embed_gen_settings g WHERE g.table_oid = coalesce(pg_partition_root(parent), parent) LOOP
    SELECT format_type(a.atttypid, a.atttypmod) INTO etype FROM pg_attribute a WHERE a.attrelid = parent AND a.attname = s.embedding_column;
    EXECUTE format('ALTER TABLE %s ADD COLUMN IF NOT EXISTS %I %s DEFAULT NULL', child, s.embedding_column, etype);
    IF s.tracking_column IS NOT NULL THEN
      EXECUTE format('ALTER TABLE %s ADD COLUMN IF NOT EXISTS %I boolean DEFAULT true', child, s.tracking_column);
      EXECUTE format('UPDATE %s SET %I = (%I IS NOT NULL)', child, s.tracking_column, s.content_column);
    END IF;
  END LOOP;
END $$;

CREATE PROCEDURE ai.initialize_embeddings(model_id varchar(100), table_name text, content_column text, embedding_column text,
    batch_size integer DEFAULT NULL, incremental_refresh_mode text DEFAULT 'manual')
  LANGUAGE plpgsql AS $$
BEGIN
  CALL google_ml.initialize_embeddings(model_id, table_name, content_column, embedding_column, batch_size, incremental_refresh_mode);
END $$;
CREATE PROCEDURE ai.refresh_embeddings(table_name text, embedding_column text, batch_size integer DEFAULT NULL)
  LANGUAGE plpgsql AS $$ BEGIN CALL google_ml.refresh_embeddings(table_name, embedding_column, batch_size); END $$;
CREATE PROCEDURE ai.drop_embedding_config(table_name text, embedding_column text DEFAULT NULL)
  LANGUAGE plpgsql AS $$ BEGIN CALL google_ml.drop_embedding_config(table_name, embedding_column); END $$;
CREATE PROCEDURE ai.embedding_prepare_partition(parent_table text, child_table text)
  LANGUAGE plpgsql AS $$ BEGIN CALL google_ml.embedding_prepare_partition(parent_table, child_table); END $$;

-- Optimized AI functions (accelerate-queries-optimized-functions): proxy
-- models, logistic regressions over a table's embeddings trained on its
-- baseline LLM's answers for a sample of its rows, which answer ai.if for
-- that table, content expression and embedding column with no model call.
-- google_ml_proxy.c rewrites each ai.if(prompt, embedding, llm_model_id)
-- of a query into google_ml._if_optimized with the table, the content
-- expression and the embedding column, and trains in a background worker.
CREATE TABLE google_ml.proxy_models_expr_mapping (
  model_id text PRIMARY KEY,
  func_type text NOT NULL,
  table_oid oid NOT NULL,
  content_expr text NOT NULL,
  embedding_column varchar(64) NOT NULL,
  llm_model_id varchar(100),
  user_name text NOT NULL DEFAULT current_user,
  model_type varchar(64) NOT NULL DEFAULT 'logistic_regression',
  status text NOT NULL DEFAULT 'UNTRAINED',
  weights real[],
  bias double precision,
  dimensions integer,
  sampling_percentage real NOT NULL,
  max_sampling_count integer NOT NULL,
  last_trained_at timestamptz,
  training_duration interval,
  times_trained integer NOT NULL DEFAULT 0,
  last_training_time_start timestamptz,
  last_error text,
  UNIQUE (func_type, table_oid, content_expr, embedding_column, llm_model_id)
);

CREATE VIEW google_ml.optimized_functions_view AS
  SELECT user_name, table_oid::regclass::text AS table_name, content_expr, embedding_column, llm_model_id, model_type,
         last_trained_at, training_duration, times_trained, last_training_time_start, status
    FROM google_ml.proxy_models_expr_mapping;
CREATE VIEW ai.optimized_functions_view AS SELECT * FROM google_ml.optimized_functions_view;
CREATE VIEW google_ml.proxy_training_jobs AS
  SELECT pid, query_start, state, query FROM pg_stat_activity WHERE application_name = 'Cost Optimized AI Function Worker';

-- Starts a training worker with a training request
-- (google_ml._train_proxy_request's).
CREATE FUNCTION google_ml._schedule_training(request text) RETURNS boolean
  AS 'MODULE_PATHNAME', 'google_ml_schedule_training' LANGUAGE C VOLATILE STRICT;
CREATE FUNCTION google_ml._proxy_tally(rows bigint, tokens double precision) RETURNS void
  AS 'MODULE_PATHNAME', 'google_ml_proxy_tally' LANGUAGE C VOLATILE;

-- Tells the gateway the database's proxy models, for the
-- node/mlintegration/optimized_models gauge. Never fails.
CREATE FUNCTION google_ml._sync_proxies() RETURNS void
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  gw text := google_ml._setting('cloudburrow.ml_gateway', '');
  r record;
BEGIN
  IF gw = '' THEN
    RETURN;
  END IF;
  SELECT * INTO r FROM google_ml.cloudburrow_post(gw || '/proxy/models', ARRAY['Content-Type: application/json'],
    json_build_object('server', google_ml._setting('cloudburrow.ml_server', ''), 'database', current_database(),
      'function_types', coalesce((SELECT json_agg(func_type) FROM google_ml.proxy_models_expr_mapping), '[]'::json))::text, 60000);
EXCEPTION WHEN OTHERS THEN
  RAISE LOG 'google_ml_integration: the model gateway was not told of the proxy models: %', SQLERRM;
END $$;

CREATE FUNCTION google_ml._proxy_sample_size(table_oid oid, pct real, cap integer) RETURNS integer
  LANGUAGE plpgsql STABLE AS $$
DECLARE
  n bigint;
BEGIN
  EXECUTE format('SELECT count(*) FROM %s', table_oid::regclass) INTO n;
  RETURN least(cap, greatest(1, ceil(n * pct / 100.0)))::integer;
END $$;

-- A sample of the model's table: each row's content and embedding.
CREATE FUNCTION google_ml._proxy_sample(p google_ml.proxy_models_expr_mapping, OUT contents text[], OUT embeddings real[][])
  LANGUAGE plpgsql VOLATILE AS $$
BEGIN
  EXECUTE format('SELECT array_agg(c), array_agg(e) FROM (SELECT (%s)::text AS c, %I::real[] AS e FROM %s WHERE %I IS NOT NULL ORDER BY random() LIMIT %s) s',
    p.content_expr, p.embedding_column, p.table_oid::regclass, p.embedding_column,
    google_ml._proxy_sample_size(p.table_oid, p.sampling_percentage, p.max_sampling_count)) INTO contents, embeddings;
END $$;

-- The baseline LLM's answer for one row (google_ml._if_answer of llm_if).
CREATE FUNCTION google_ml._proxy_label(p google_ml.proxy_models_expr_mapping, content text) RETURNS boolean
  LANGUAGE sql VOLATILE AS $$
    SELECT google_ml._if_answer(google_ml._generate('llm_if', false, google_ml._llm(p.llm_model_id), google_ml._if_prompt(content)))
  $$;

-- The proxy model's answer for an embedding.
CREATE FUNCTION google_ml._proxy_predict(p google_ml.proxy_models_expr_mapping, embedding real[]) RETURNS boolean
  LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE
  z double precision;
BEGIN
  IF cardinality(embedding) <> p.dimensions THEN
    RAISE EXCEPTION 'Optimized AI Function: the embedding has % dimensions, and the proxy model % was trained on %', cardinality(embedding), p.model_id, p.dimensions
      USING ERRCODE = 'data_exception';
  END IF;
  SELECT p.bias + sum(w::double precision * e::double precision) INTO z FROM unnest(p.weights, embedding) AS u(w, e);
  RETURN z >= 0;
END $$;

-- Trains (or retrains) a proxy model: the baseline LLM answers a sample
-- of the table, and the gateway fits a logistic regression to the
-- sample's embeddings and answers. 'waiting' when the model's row is not
-- committed yet (the worker waits), 'trained' or 'failed: ...'.
CREATE FUNCTION google_ml._train_proxy(model_id text, deadline timestamptz DEFAULT NULL) RETURNS text
  LANGUAGE plpgsql VOLATILE AS $$
#variable_conflict use_column
DECLARE
  p google_ml.proxy_models_expr_mapping;
  started timestamptz := clock_timestamp();
  smp record;
  labels boolean[] := '{}';
  gw text := google_ml._setting('cloudburrow.ml_gateway', '');
  r record;
  fit json;
BEGIN
  SELECT * INTO p FROM google_ml.proxy_models_expr_mapping m WHERE m.model_id = _train_proxy.model_id FOR UPDATE;
  IF NOT FOUND THEN
    RETURN 'waiting';
  END IF;
  UPDATE google_ml.proxy_models_expr_mapping m SET last_training_time_start = started,
    status = CASE WHEN m.weights IS NULL THEN 'UNTRAINED' ELSE 'RETRAINING_IN_PROGRESS' END WHERE m.model_id = p.model_id;
  BEGIN
    IF (SELECT relrowsecurity FROM pg_class WHERE oid = p.table_oid) THEN
      RAISE EXCEPTION 'training proxy models on tables with row-level security policies is disabled';
    END IF;
    SELECT * INTO smp FROM google_ml._proxy_sample(p);
    IF smp.contents IS NULL THEN
      RAISE EXCEPTION 'the table has no rows with an embedding to train on';
    END IF;
    FOR i IN 1 .. cardinality(smp.contents) LOOP
      IF deadline IS NOT NULL AND clock_timestamp() > deadline THEN
        RAISE EXCEPTION 'training did not finish within google_ml_integration.proxy_models_training_wait_timeout';
      END IF;
      labels := labels || coalesce(google_ml._proxy_label(p, smp.contents[i]), false);
    END LOOP;
    IF gw = '' THEN
      RAISE EXCEPTION 'this server has no model gateway';
    END IF;
    SELECT * INTO r FROM google_ml.cloudburrow_post(gw || '/proxy/train', ARRAY['Content-Type: application/json'],
      json_build_object('server', google_ml._setting('cloudburrow.ml_server', ''), 'embeddings', to_json(smp.embeddings),
        'labels', to_json(labels))::text, 600000);
    IF r.status <> 200 THEN
      RAISE EXCEPTION 'the model gateway answered %: %', r.status, left(r.response, 2000);
    END IF;
    fit := r.response::json;
    IF coalesce(fit->>'error', '') <> '' THEN
      RAISE EXCEPTION '%', fit->>'error';
    END IF;
    UPDATE google_ml.proxy_models_expr_mapping m SET
      weights = ARRAY(SELECT v::real FROM json_array_elements_text(fit->'weights') v), bias = (fit->>'bias')::double precision,
      dimensions = json_array_length(fit->'weights'), status = 'READY', last_trained_at = clock_timestamp(),
      training_duration = clock_timestamp() - started, times_trained = m.times_trained + 1, last_error = NULL
     WHERE m.model_id = p.model_id;
  EXCEPTION WHEN OTHERS THEN
    UPDATE google_ml.proxy_models_expr_mapping m SET status = CASE WHEN m.weights IS NULL THEN 'UNTRAINED' ELSE 'RETRAINING_FAILED' END,
      last_error = SQLERRM WHERE m.model_id = p.model_id;
    PERFORM google_ml._sync_proxies();
    RETURN 'failed: ' || SQLERRM;
  END;
  PERFORM google_ml._sync_proxies();
  RETURN 'trained';
END $$;

-- The training worker's request: it registers the model (waiting for the
-- scheduling query's registration to commit or roll back) and trains it.
CREATE FUNCTION google_ml._train_proxy_request(req json) RETURNS text
  LANGUAGE plpgsql VOLATILE AS $$
BEGIN
  INSERT INTO google_ml.proxy_models_expr_mapping (model_id, func_type, table_oid, content_expr, embedding_column, llm_model_id,
      user_name, sampling_percentage, max_sampling_count)
    VALUES (req->>'model_id', 'IF', (req->>'table_oid')::oid, req->>'content_expr', req->>'embedding_column', req->>'llm_model_id',
      req->>'user_name', (req->>'sampling_percentage')::real, (req->>'max_sampling_count')::integer)
    ON CONFLICT DO NOTHING;
  RETURN google_ml._train_proxy(req->>'model_id');
END $$;

-- Whether this statement's rows may use the proxy model: once a
-- statement, when proxy_models_enable_accuracy_check is on, the baseline
-- LLM answers a sample of the table, and an F1 score below
-- proxy_models_f1_score_threshold sends the statement to the LLM
-- (node/mlintegration/queries_redirected_to_llm_count).
CREATE FUNCTION google_ml._proxy_accurate(p google_ml.proxy_models_expr_mapping) RETURNS boolean
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  key text := 'cloudburrow.proxy_check_' || p.model_id;
  stmt text := statement_timestamp()::text || '/' || pg_backend_pid();
  seen text := current_setting(key, true);
  smp record;
  llm boolean;
  proxy boolean;
  tp integer := 0;
  fp integer := 0;
  fn integer := 0;
  f1 double precision;
  ok boolean;
BEGIN
  IF NOT google_ml._on('proxy_models_enable_accuracy_check', false) THEN
    RETURN true;
  END IF;
  IF seen LIKE stmt || '=%' THEN
    RETURN split_part(seen, '=', 2) = 'pass';
  END IF;
  SELECT * INTO smp FROM google_ml._proxy_sample(p);
  FOR i IN 1 .. coalesce(cardinality(smp.contents), 0) LOOP
    llm := coalesce(google_ml._proxy_label(p, smp.contents[i]), false);
    proxy := google_ml._proxy_predict(p, ARRAY(SELECT unnest(smp.embeddings[i:i][:])));
    tp := tp + (llm AND proxy)::integer;
    fp := fp + (NOT llm AND proxy)::integer;
    fn := fn + (llm AND NOT proxy)::integer;
  END LOOP;
  f1 := CASE WHEN 2 * tp + fp + fn = 0 THEN 1 ELSE 2.0 * tp / (2 * tp + fp + fn) END;
  ok := f1 >= coalesce(nullif(google_ml._setting('google_ml_integration.proxy_models_f1_score_threshold', ''), '')::double precision, 0.95);
  PERFORM set_config(key, stmt || '=' || CASE WHEN ok THEN 'pass' ELSE 'fail' END, true);
  IF NOT ok THEN
    PERFORM google_ml._event('redirected_to_llm', '');
  END IF;
  RETURN ok;
END $$;

-- The remote LLM's answer when the proxy model cannot answer: Google's
-- warning once a statement, or its error when fallback is off.
CREATE FUNCTION google_ml._proxy_fallback(prompt text, llm_model_id varchar(100)) RETURNS boolean
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  stmt text := statement_timestamp()::text || '/' || pg_backend_pid();
BEGIN
  IF NOT google_ml._on('proxy_models_enable_llm_fallback', true) THEN
    RAISE EXCEPTION 'Optimized AI Function: Optimized model fallback to LLM prevented by GUC google_ml_integration.proxy_models_enable_llm_fallback'
      USING ERRCODE = 'object_not_in_prerequisite_state';
  END IF;
  IF current_setting('cloudburrow.proxy_warned', true) IS DISTINCT FROM stmt THEN
    RAISE WARNING 'Optimized AI Function is unavailable. Expect reduced performance.';
    PERFORM set_config('cloudburrow.proxy_warned', stmt, true);
  END IF;
  RETURN ai."if"(prompt, llm_model_id);
END $$;

CREATE FUNCTION google_ml._if_optimized(prompt text, embedding real[], llm_model_id varchar(100), table_oid oid, content_expr text, embedding_column text)
  RETURNS boolean LANGUAGE plpgsql VOLATILE AS $$
#variable_conflict use_variable
DECLARE
  p google_ml.proxy_models_expr_mapping;
  id text;
  req json;
  online boolean;
  wait integer;
  outcome text;
BEGIN
  PERFORM google_ml._require('enable_ai_query_engine', true, 'ai.if');
  IF prompt IS NULL THEN
    RETURN NULL;
  END IF;
  IF NOT (google_ml._on('enable_cost_optimized_ai_functions', false) AND google_ml._on('enable_ai_function_acceleration', false)) THEN
    RETURN ai."if"(prompt, llm_model_id);
  END IF;
  -- "The ai.if() output evaluates to NULL if the embedding column
  -- contains NULL values."
  IF embedding IS NULL THEN
    RETURN NULL;
  END IF;
  IF (SELECT relrowsecurity FROM pg_class WHERE oid = table_oid) THEN
    RETURN google_ml._proxy_fallback(prompt, llm_model_id);
  END IF;
  SELECT * INTO p FROM google_ml.proxy_models_expr_mapping m
   WHERE m.func_type = 'IF' AND m.table_oid = _if_optimized.table_oid AND m.content_expr = _if_optimized.content_expr
     AND m.embedding_column = _if_optimized.embedding_column AND m.llm_model_id IS NOT DISTINCT FROM _if_optimized.llm_model_id;
  IF NOT FOUND THEN
    -- The first query: register the model and schedule its training.
    req := json_build_object('model_id', 'com_if_' || table_oid || '_' ||
        abs(hashtext(content_expr || E'\x01' || embedding_column || E'\x01' || coalesce(llm_model_id, ''))),
      'table_oid', table_oid, 'content_expr', content_expr, 'embedding_column', embedding_column, 'llm_model_id', llm_model_id,
      'user_name', current_user,
      'sampling_percentage', coalesce(nullif(google_ml._setting('google_ml_integration.proxy_models_sampling_percentage', ''), '')::real, 5.0),
      'max_sampling_count', coalesce(nullif(google_ml._setting('google_ml_integration.proxy_models_max_sampling_count', ''), '')::integer, 1000));
    id := req->>'model_id';
    INSERT INTO google_ml.proxy_models_expr_mapping (model_id, func_type, table_oid, content_expr, embedding_column, llm_model_id,
        sampling_percentage, max_sampling_count)
      VALUES (id, 'IF', table_oid, content_expr, embedding_column, llm_model_id, (req->>'sampling_percentage')::real,
        (req->>'max_sampling_count')::integer)
      ON CONFLICT DO NOTHING;
    SELECT * INTO p FROM google_ml.proxy_models_expr_mapping m WHERE m.model_id = id;
    PERFORM google_ml._sync_proxies();
    online := google_ml._on('proxy_models_enable_online_training', false);
    IF online THEN
      -- Online training: this query waits for it, at most
      -- proxy_models_training_wait_timeout seconds.
      wait := coalesce(nullif(google_ml._setting('google_ml_integration.proxy_models_training_wait_timeout', ''), '')::integer, 60);
      outcome := google_ml._train_proxy(id, clock_timestamp() + make_interval(secs => wait));
      SELECT * INTO p FROM google_ml.proxy_models_expr_mapping m WHERE m.model_id = id;
    ELSE
      PERFORM google_ml._schedule_training(req::text);
    END IF;
  END IF;
  IF p.weights IS NOT NULL AND p.status IN ('READY', 'RETRAINING_IN_PROGRESS', 'RETRAINING_FAILED') AND google_ml._proxy_accurate(p) THEN
    -- Answered here: the rows and the tokens the LLM would have read
    -- (about four characters a token, CloudBurrow's estimate).
    PERFORM google_ml._proxy_tally(1, ceil(length(google_ml._if_prompt(prompt)) / 4.0));
    RETURN google_ml._proxy_predict(p, embedding);
  END IF;
  RETURN google_ml._proxy_fallback(prompt, llm_model_id);
END $$;

-- ai.if(prompt, embedding, llm_model_id) where the rewrite does not apply
-- (its arguments are not one table's columns, or it is in a subquery):
-- the remote LLM.
CREATE FUNCTION ai."if"(prompt text, embedding real[], llm_model_id varchar(100) DEFAULT NULL) RETURNS boolean
  LANGUAGE plpgsql VOLATILE AS $$
BEGIN
  PERFORM google_ml._require('enable_ai_query_engine', true, 'ai.if');
  IF prompt IS NULL THEN
    RETURN NULL;
  END IF;
  IF google_ml._on('enable_cost_optimized_ai_functions', false) AND google_ml._on('enable_ai_function_acceleration', false) THEN
    RETURN google_ml._proxy_fallback(prompt, llm_model_id);
  END IF;
  RETURN ai."if"(prompt, llm_model_id);
END $$;
CREATE FUNCTION google_ml."if"(prompt text, embedding real[], llm_model_id varchar(100) DEFAULT NULL) RETURNS boolean
  LANGUAGE sql VOLATILE AS $$ SELECT ai."if"(prompt, embedding, llm_model_id) $$;

-- Manual retraining and deletion (reference/model-endpoint's Optimized AI
-- functions). Google documents no return value: these return none.
CREATE FUNCTION google_ml._retrain(ids text[]) RETURNS void
  LANGUAGE plpgsql VOLATILE AS $$
DECLARE
  outcome text;
BEGIN
  FOR i IN 1 .. coalesce(cardinality(ids), 0) LOOP
    outcome := google_ml._train_proxy(ids[i]);
    IF outcome <> 'trained' THEN
      RAISE WARNING 'Optimized AI Function: retraining proxy model % failed: %', ids[i], substr(outcome, 9);
    END IF;
  END LOOP;
END $$;

CREATE FUNCTION google_ml.retrain_optimized_model(table_name text, embedding_column text, content_expr text, llm_model_id varchar(100) DEFAULT NULL)
  RETURNS void LANGUAGE plpgsql VOLATILE AS $$
#variable_conflict use_variable
DECLARE
  ids text[];
BEGIN
  SELECT array_agg(m.model_id) INTO ids FROM google_ml.proxy_models_expr_mapping m
   WHERE m.table_oid = google_ml._embedding_table(table_name) AND m.embedding_column = embedding_column AND m.content_expr = content_expr
     AND (llm_model_id IS NULL OR m.llm_model_id = llm_model_id);
  IF ids IS NULL THEN
    RAISE EXCEPTION 'no proxy model of table "%", embedding column "%" and content expression %', table_name, embedding_column, content_expr
      USING ERRCODE = 'undefined_object';
  END IF;
  PERFORM google_ml._retrain(ids);
END $$;

CREATE FUNCTION google_ml.retrain_optimized_model(model_id text) RETURNS void
  LANGUAGE plpgsql VOLATILE AS $$
#variable_conflict use_variable
BEGIN
  IF NOT EXISTS (SELECT 1 FROM google_ml.proxy_models_expr_mapping m WHERE m.model_id = model_id) THEN
    RAISE EXCEPTION 'proxy model "%" does not exist', model_id USING ERRCODE = 'undefined_object';
  END IF;
  PERFORM google_ml._retrain(ARRAY[model_id]);
END $$;

CREATE FUNCTION google_ml.retrain_optimized_models(table_name text, embedding_column text DEFAULT NULL, content_expr text DEFAULT NULL,
    llm_model_id varchar(100) DEFAULT NULL) RETURNS void
  LANGUAGE plpgsql VOLATILE AS $$
#variable_conflict use_variable
DECLARE
  ids text[];
BEGIN
  SELECT array_agg(m.model_id ORDER BY m.model_id) INTO ids FROM google_ml.proxy_models_expr_mapping m
   WHERE m.table_oid = google_ml._embedding_table(table_name) AND (embedding_column IS NULL OR m.embedding_column = embedding_column)
     AND (content_expr IS NULL OR m.content_expr = content_expr) AND (llm_model_id IS NULL OR m.llm_model_id = llm_model_id);
  PERFORM google_ml._retrain(ids);
END $$;

CREATE FUNCTION google_ml.delete_optimized_model(model_id text) RETURNS void
  LANGUAGE plpgsql VOLATILE AS $$
#variable_conflict use_variable
BEGIN
  DELETE FROM google_ml.proxy_models_expr_mapping m WHERE m.model_id = model_id;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'proxy model "%" does not exist', model_id USING ERRCODE = 'undefined_object';
  END IF;
  PERFORM google_ml._sync_proxies();
END $$;

-- With no models, the periodic retraining job (below) has none to retrain.
CREATE PROCEDURE google_ml.delete_all_optimized_models()
  LANGUAGE plpgsql AS $$
BEGIN
  DELETE FROM google_ml.proxy_models_expr_mapping;
  PERFORM google_ml._sync_proxies();
END $$;

-- Periodic retraining (#2289; google_ml_proxy.c's launcher, on an
-- instance of 32 or more vCPUs, every proxy_models_retraining_interval_minutes):
-- the database's models least recently trained, at most budget of them;
-- each is marked RETRAINING_IN_PROGRESS, committed, then retrained as the
-- user whose query trained it, so the training sees no row that user
-- could not (Google: models "trained under an initiating user's
-- permissions"). A failed retraining leaves the model
-- RETRAINING_FAILED with its weights (UNTRAINED with none), as
-- _train_proxy does.
CREATE FUNCTION google_ml._retrain_due(budget integer) RETURNS SETOF text
  LANGUAGE sql STABLE AS $$
    SELECT m.model_id FROM google_ml.proxy_models_expr_mapping m
     ORDER BY m.last_training_time_start NULLS FIRST, m.model_id LIMIT greatest(budget, 0)
  $$;

CREATE FUNCTION google_ml._retrain_mark(model_id text) RETURNS void
  LANGUAGE sql VOLATILE AS $$
    UPDATE google_ml.proxy_models_expr_mapping m SET status = 'RETRAINING_IN_PROGRESS'
     WHERE m.model_id = _retrain_mark.model_id AND m.weights IS NOT NULL
  $$;

CREATE FUNCTION google_ml._retrain_periodic(model_id text) RETURNS text
  LANGUAGE plpgsql VOLATILE AS $$
#variable_conflict use_variable
DECLARE
  who text;
  outcome text;
BEGIN
  SELECT m.user_name INTO who FROM google_ml.proxy_models_expr_mapping m WHERE m.model_id = model_id;
  IF NOT FOUND THEN
    RETURN 'deleted';
  END IF;
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = who) THEN
    UPDATE google_ml.proxy_models_expr_mapping m SET status = CASE WHEN m.weights IS NULL THEN 'UNTRAINED' ELSE 'RETRAINING_FAILED' END,
      last_error = format('role "%s" does not exist', who) WHERE m.model_id = model_id;
    RETURN 'failed: role does not exist';
  END IF;
  PERFORM set_config('role', who, true);
  outcome := google_ml._train_proxy(model_id);
  PERFORM set_config('role', 'none', true);
  IF outcome <> 'trained' THEN
    RAISE LOG 'Optimized AI Function: periodic retraining of proxy model % failed: %', model_id, substr(outcome, 9);
  END IF;
  RETURN outcome;
END $$;
-- Only the retraining worker (a superuser) marks and retrains this way.
REVOKE EXECUTE ON FUNCTION google_ml._retrain_mark(text), google_ml._retrain_periodic(text) FROM PUBLIC;

CREATE FUNCTION ai.retrain_optimized_model(table_name text, embedding_column text, content_expr text, llm_model_id varchar(100) DEFAULT NULL)
  RETURNS void LANGUAGE sql VOLATILE AS $$ SELECT google_ml.retrain_optimized_model(table_name, embedding_column, content_expr, llm_model_id) $$;
CREATE FUNCTION ai.retrain_optimized_model(model_id text) RETURNS void
  LANGUAGE sql VOLATILE AS $$ SELECT google_ml.retrain_optimized_model(model_id) $$;
CREATE FUNCTION ai.retrain_optimized_models(table_name text, embedding_column text DEFAULT NULL, content_expr text DEFAULT NULL,
    llm_model_id varchar(100) DEFAULT NULL) RETURNS void
  LANGUAGE sql VOLATILE AS $$ SELECT google_ml.retrain_optimized_models(table_name, embedding_column, content_expr, llm_model_id) $$;
CREATE FUNCTION ai.delete_optimized_model(model_id text) RETURNS void
  LANGUAGE sql VOLATILE AS $$ SELECT google_ml.delete_optimized_model(model_id) $$;
CREATE PROCEDURE ai.delete_all_optimized_models()
  LANGUAGE plpgsql AS $$ BEGIN CALL google_ml.delete_all_optimized_models(); END $$;

-- #2286's grants: auto embeddings' tables readable by every user, managed
-- by those granted INSERT, UPDATE and DELETE; proxy models trained by
-- every user who queries, deleted by alloydbsuperuser.
GRANT SELECT ON google_ml.embed_gen_settings, google_ml.embed_gen_progress, google_ml.embedding_progress_view, ai.embedding_progress_view,
  google_ml.optimized_functions_view, ai.optimized_functions_view, google_ml.proxy_training_jobs TO PUBLIC;
GRANT SELECT, INSERT, UPDATE ON google_ml.proxy_models_expr_mapping TO PUBLIC;
GRANT ALL ON google_ml.embed_gen_settings, google_ml.embed_gen_progress, google_ml.proxy_models_expr_mapping TO @extowner@;
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'alloydbsuperuser') THEN
    GRANT ALL ON google_ml.embed_gen_settings, google_ml.embed_gen_progress, google_ml.proxy_models_expr_mapping TO alloydbsuperuser WITH GRANT OPTION;
  END IF;
END $$;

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
