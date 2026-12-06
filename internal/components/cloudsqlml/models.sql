-- Cloud SQL's model endpoint management procedures (#2429), as
-- docs.cloud.google.com/sql/docs/postgres/model-endpoint-management-reference
-- gives them (read 2026-12-05): ten parameters, no batch transforms (an
-- AlloyDB addition), model_type text_embedding or generic. They take the
-- place of AlloyDB's in the 1.4.x script CloudSQLMLScript makes.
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
    model_out_transform_fn text DEFAULT NULL)
  LANGUAGE plpgsql AS $$
DECLARE
  m google_ml.model_info_table;
BEGIN
  PERFORM google_ml._require('enable_model_support', false, 'model endpoint management');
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
    model_request_url text DEFAULT NULL,
    model_provider text DEFAULT NULL,
    model_type text DEFAULT NULL,
    model_qualified_name text DEFAULT NULL,
    model_auth_type text DEFAULT NULL,
    model_auth_id varchar(100) DEFAULT NULL,
    generate_headers_fn text DEFAULT NULL,
    model_in_transform_fn text DEFAULT NULL,
    model_out_transform_fn text DEFAULT NULL)
  LANGUAGE plpgsql AS $$
DECLARE
  m google_ml.model_info_table;
BEGIN
  PERFORM google_ml._require('enable_model_support', false, 'model endpoint management');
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
  m := google_ml._complete(m);
  PERFORM google_ml._check_model(m);
  UPDATE google_ml.model_info_table t SET
    model_request_url = m.model_request_url, model_provider = m.model_provider, model_type = m.model_type,
    model_qualified_name = m.model_qualified_name, model_auth_type = m.model_auth_type, model_auth_id = m.model_auth_id,
    generate_headers_fn = m.generate_headers_fn, model_in_transform_fn = m.model_in_transform_fn,
    model_out_transform_fn = m.model_out_transform_fn, update_time = now()
   WHERE t.model_id = m.model_id;
  PERFORM google_ml._sync_models();
END $$;

