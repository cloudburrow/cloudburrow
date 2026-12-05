-- Cloud SQL's google_ml_integration 1.4.3 (#2420): appended to the
-- AlloyDB script (alloydbml/, CloudSQLMLDockerfile renames its
-- google_ml._call to google_ml._cloudsql_call). Every model call needs the
-- database flag cloudsql.enable_google_ml_integration on, as Cloud SQL's
-- integrate-cloud-sql-with-vertex-ai page gives it: "Cannot invoke
-- ml_predict_row if 'cloudsql.enable_google_ml_integration' is off."
-- CloudBurrow's own code (Apache-2.0).

CREATE FUNCTION google_ml._call(fn text, counted boolean, m google_ml.model_info_view, body json, headers json) RETURNS json
  LANGUAGE plpgsql VOLATILE AS $$
BEGIN
  IF lower(coalesce(nullif(current_setting('cloudsql.enable_google_ml_integration', true), ''), 'off')) NOT IN ('on', 'true', 'yes', '1') THEN
    RAISE EXCEPTION 'Cannot invoke % if ''cloudsql.enable_google_ml_integration'' is off.',
      CASE fn WHEN 'predict_row' THEN 'ml_predict_row' WHEN 'text_embedding' THEN 'embedding' ELSE fn END
      USING ERRCODE = 'object_not_in_prerequisite_state';
  END IF;
  RETURN google_ml._cloudsql_call(fn, counted, m, body, headers);
END $$;
