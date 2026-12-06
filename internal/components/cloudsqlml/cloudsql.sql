-- Cloud SQL's google_ml_integration 1.4.x (#2420, #2429): appended to the
-- core of the AlloyDB script that CloudSQLMLScript cuts down to Cloud SQL's
-- documented surface (its google_ml._call is renamed
-- google_ml._cloudsql_call). CloudBurrow's own code (Apache-2.0).

-- google_ml.embedding, as model-endpoint-management-reference names its
-- arguments (read 2026-12-05): model_id and contents. It needs
-- google_ml_integration.enable_model_support on (model endpoint
-- management); the legacy public.embedding does not.
CREATE FUNCTION google_ml.embedding(model_id varchar(100), contents text) RETURNS real[]
  LANGUAGE plpgsql VOLATILE AS $$
BEGIN
  PERFORM google_ml._require('enable_model_support', false, 'google_ml.embedding');
  RETURN google_ml._embed('text_embedding', true, google_ml._model(model_id, NULL), contents);
END $$;

-- Every model call needs the database flag cloudsql.enable_google_ml_integration
-- on, as integrate-cloud-sql-with-vertex-ai's troubleshooting table gives
-- it: "Cannot invoke ml_predict_row if 'cloudsql.enable_google_ml_integration'
-- is off." The other functions' wording and the SQLSTATE are not
-- documented (UNVERIFIED, re-read 2026-12-05). A server without
-- settings.enableGoogleMlIntegration still has the extension, and its
-- calls fail as that table gives it: "Failed to connect to remote host:
-- Connection refused." (here: no model gateway is set).
CREATE FUNCTION google_ml._call(fn text, counted boolean, m google_ml.model_info_view, body json, headers json) RETURNS json
  LANGUAGE plpgsql VOLATILE AS $$
BEGIN
  IF lower(coalesce(nullif(current_setting('cloudsql.enable_google_ml_integration', true), ''), 'off')) NOT IN ('on', 'true', 'yes', '1') THEN
    RAISE EXCEPTION 'Cannot invoke % if ''cloudsql.enable_google_ml_integration'' is off.',
      CASE fn WHEN 'predict_row' THEN 'ml_predict_row' WHEN 'text_embedding' THEN 'embedding' ELSE fn END
      USING ERRCODE = 'object_not_in_prerequisite_state';
  END IF;
  IF google_ml._setting('cloudburrow.ml_gateway', '') = '' THEN
    RAISE EXCEPTION 'Failed to connect to remote host: Connection refused.' USING ERRCODE = 'connection_exception';
  END IF;
  RETURN google_ml._cloudsql_call(fn, counted, m, body, headers);
END $$;

-- Who may use it: the functions every user (GRANT EXECUTE narrows them),
-- the registry its owner and cloudsqlsuperuser (register-model's "GRANT
-- SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA google_ml TO
-- NON_SUPER_USER" widens it).
GRANT USAGE ON SCHEMA google_ml TO PUBLIC;
GRANT SELECT ON google_ml.model_info_view, google_ml.model_info_table TO PUBLIC;
GRANT SELECT, INSERT, UPDATE, DELETE ON google_ml.model_info_table, google_ml.secret_info_table TO @extowner@;
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'cloudsqlsuperuser') THEN
    GRANT SELECT, INSERT, UPDATE, DELETE ON google_ml.model_info_table, google_ml.secret_info_table TO cloudsqlsuperuser WITH GRANT OPTION;
    GRANT USAGE ON SCHEMA google_ml TO cloudsqlsuperuser WITH GRANT OPTION;
  END IF;
END $$;
