CREATE FUNCTION IF NOT EXISTS cloudsql_ml_call RETURNS STRING SONAME 'cloudsql_ml.so';
DROP FUNCTION IF EXISTS mysql.ml_embedding;
CREATE DEFINER='mysql.sys'@'localhost' FUNCTION mysql.ml_embedding(model_id VARCHAR(512), content LONGTEXT) RETURNS VARBINARY(65532) NOT DETERMINISTIC NO SQL SQL SECURITY INVOKER COMMENT 'Cloud SQL for MySQL Vertex AI integration (CloudBurrow #2428)' RETURN cloudsql_ml_call('ml_embedding', model_id, content);
DROP FUNCTION IF EXISTS mysql.ml_predict_row;
CREATE DEFINER='mysql.sys'@'localhost' FUNCTION mysql.ml_predict_row(model_id VARCHAR(1024), request JSON) RETURNS JSON NOT DETERMINISTIC NO SQL SQL SECURITY INVOKER COMMENT 'Cloud SQL for MySQL Vertex AI integration (CloudBurrow #2428)' RETURN CAST(CONVERT(cloudsql_ml_call('ml_predict_row', model_id, request) USING utf8mb4) AS JSON);
