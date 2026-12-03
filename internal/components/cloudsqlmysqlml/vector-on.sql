CREATE FUNCTION IF NOT EXISTS string_to_vector RETURNS STRING SONAME 'cloudsql_vector.so';
CREATE FUNCTION IF NOT EXISTS vector_to_string RETURNS STRING SONAME 'cloudsql_vector.so';
CREATE FUNCTION IF NOT EXISTS vector_distance RETURNS REAL SONAME 'cloudsql_vector.so';
CREATE FUNCTION IF NOT EXISTS cosine_distance RETURNS REAL SONAME 'cloudsql_vector.so';
CREATE FUNCTION IF NOT EXISTS dot_product RETURNS REAL SONAME 'cloudsql_vector.so';
CREATE FUNCTION IF NOT EXISTS l2_squared_distance RETURNS REAL SONAME 'cloudsql_vector.so';
CREATE FUNCTION IF NOT EXISTS approx_distance RETURNS REAL SONAME 'cloudsql_vector.so';
CREATE TABLE IF NOT EXISTS mysql.cloudsql_vector_indexes (db VARCHAR(64) NOT NULL, tbl VARCHAR(64) NOT NULL, index_name VARCHAR(64) NOT NULL, column_name VARCHAR(64) NOT NULL, dimension INT NOT NULL, dist_measure VARCHAR(16) NOT NULL, num_leaves BIGINT NOT NULL, PRIMARY KEY (db, tbl)) ENGINE=InnoDB;
CREATE OR REPLACE DEFINER=`root`@`localhost` SQL SECURITY DEFINER VIEW mysql.cloudsql_innodb_all_vector_indexes AS SELECT v.index_name AS INDEX_NAME, CONCAT(v.db, '.', v.tbl) AS TABLE_NAME, 'TREE_SQ' AS INDEX_TYPE, v.dimension AS DIMENSION, v.dist_measure AS DIST_MEASURE, 'Ready' AS STATUS, 'INDEX_READY_TO_USE' AS STATE, v.num_leaves AS NUM_LEAVES, v.num_leaves AS NUM_LEAVES_TO_SEARCH, 0 AS QUERIES, 0 AS MUTATIONS, v.num_leaves * v.dimension * 8 AS TREE_MEMORY FROM mysql.cloudsql_vector_indexes v WHERE EXISTS (SELECT 1 FROM information_schema.STATISTICS s WHERE s.TABLE_SCHEMA = v.db AND s.TABLE_NAME = v.tbl AND s.INDEX_NAME = v.index_name);
CREATE OR REPLACE DEFINER=`root`@`localhost` SQL SECURITY DEFINER VIEW mysql.cloudsql_innodb_vector_indexes AS SELECT * FROM mysql.cloudsql_innodb_all_vector_indexes;
DROP PROCEDURE IF EXISTS mysql.cloudsql_vector_create_index;
DELIMITER $$
CREATE DEFINER=`root`@`localhost` PROCEDURE mysql.cloudsql_vector_create_index(IN cur_db VARCHAR(64), IN in_db VARCHAR(64), IN in_table VARCHAR(64), IN in_column VARCHAR(64), IN in_index VARCHAR(64), IN in_measure VARCHAR(16), IN in_leaves BIGINT) SQL SECURITY DEFINER
BEGIN
	DECLARE v_db VARCHAR(64) DEFAULT COALESCE(in_db, cur_db);
	DECLARE v_engine VARCHAR(64);
	DECLARE v_options VARCHAR(2048);
	DECLARE v_type VARCHAR(64);
	DECLARE v_len BIGINT;
	DECLARE v_extra VARCHAR(256);
	DECLARE v_n BIGINT;
	DECLARE v_msg VARCHAR(512);
	DECLARE v_q TEXT;
	IF v_db IS NULL THEN
		SIGNAL SQLSTATE '3D000' SET MYSQL_ERRNO = 1046, MESSAGE_TEXT = 'No database selected';
	END IF;
	SET v_engine = (SELECT ENGINE FROM information_schema.TABLES WHERE TABLE_SCHEMA = v_db AND TABLE_NAME = in_table AND TABLE_TYPE = 'BASE TABLE');
	SET v_options = (SELECT CREATE_OPTIONS FROM information_schema.TABLES WHERE TABLE_SCHEMA = v_db AND TABLE_NAME = in_table AND TABLE_TYPE = 'BASE TABLE');
	IF v_engine IS NULL THEN
		SET v_msg = CONCAT('Table ''', v_db, '.', in_table, ''' doesn''t exist');
		SIGNAL SQLSTATE '42S02' SET MYSQL_ERRNO = 1146, MESSAGE_TEXT = v_msg;
	END IF;
	IF v_engine <> 'InnoDB' THEN
		SIGNAL SQLSTATE '42000' SET MYSQL_ERRNO = 1235, MESSAGE_TEXT = 'This version of MySQL doesn''t yet support ''a vector index on a table that is not InnoDB''';
	END IF;
	IF v_options LIKE '%partitioned%' THEN
		SIGNAL SQLSTATE '42000' SET MYSQL_ERRNO = 1235, MESSAGE_TEXT = 'This version of MySQL doesn''t yet support ''a vector index on a partitioned table''';
	END IF;
	SET v_type = (SELECT DATA_TYPE FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = v_db AND TABLE_NAME = in_table AND COLUMN_NAME = in_column);
	SET v_len = (SELECT CHARACTER_OCTET_LENGTH FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = v_db AND TABLE_NAME = in_table AND COLUMN_NAME = in_column);
	SET v_extra = (SELECT EXTRA FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = v_db AND TABLE_NAME = in_table AND COLUMN_NAME = in_column);
	IF v_type IS NULL THEN
		SET v_msg = CONCAT('Key column ''', in_column, ''' doesn''t exist in table');
		SIGNAL SQLSTATE '42000' SET MYSQL_ERRNO = 1072, MESSAGE_TEXT = v_msg;
	END IF;
	IF v_type <> 'varbinary' OR v_extra LIKE '%GENERATED%' OR NOT EXISTS (SELECT 1 FROM information_schema.TABLE_CONSTRAINTS tc JOIN information_schema.CHECK_CONSTRAINTS cc ON cc.CONSTRAINT_SCHEMA = tc.CONSTRAINT_SCHEMA AND cc.CONSTRAINT_NAME = tc.CONSTRAINT_NAME WHERE tc.TABLE_SCHEMA = v_db AND tc.TABLE_NAME = in_table AND tc.CONSTRAINT_TYPE = 'CHECK' AND cc.CHECK_CLAUSE = CONCAT('(octet_length(`', REPLACE(in_column, '`', '``'), '`) = ', v_len, ')')) THEN
		SET v_msg = CONCAT('Column ''', in_column, ''' is not a vector embedding column: a vector index needs a VECTOR(n) USING VARBINARY column');
		SIGNAL SQLSTATE 'HY000' SET MYSQL_ERRNO = 1105, MESSAGE_TEXT = v_msg;
	END IF;
	IF NOT EXISTS (SELECT 1 FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = v_db AND TABLE_NAME = in_table AND INDEX_NAME = 'PRIMARY') THEN
		SIGNAL SQLSTATE '42000' SET MYSQL_ERRNO = 1173, MESSAGE_TEXT = 'This table type requires a primary key: a vector index needs the table''s primary key';
	END IF;
	IF EXISTS (SELECT 1 FROM information_schema.STATISTICS s JOIN information_schema.COLUMNS c ON c.TABLE_SCHEMA = s.TABLE_SCHEMA AND c.TABLE_NAME = s.TABLE_NAME AND c.COLUMN_NAME = s.COLUMN_NAME WHERE s.TABLE_SCHEMA = v_db AND s.TABLE_NAME = in_table AND s.INDEX_NAME = 'PRIMARY' AND c.DATA_TYPE IN ('bit', 'binary', 'varbinary', 'json', 'tinyblob', 'blob', 'mediumblob', 'longblob', 'tinytext', 'text', 'mediumtext', 'longtext', 'geometry', 'point', 'linestring', 'polygon', 'multipoint', 'multilinestring', 'multipolygon', 'geomcollection', 'geometrycollection')) THEN
		SIGNAL SQLSTATE '42000' SET MYSQL_ERRNO = 1235, MESSAGE_TEXT = 'This version of MySQL doesn''t yet support ''a vector index on a table whose primary key uses the BIT, BINARY, VARBINARY, JSON, BLOB, TEXT or a spatial data type''';
	END IF;
	IF EXISTS (SELECT 1 FROM mysql.cloudsql_innodb_all_vector_indexes WHERE TABLE_NAME = CONCAT(v_db, '.', in_table)) THEN
		SIGNAL SQLSTATE '42000' SET MYSQL_ERRNO = 1235, MESSAGE_TEXT = 'This version of MySQL doesn''t yet support ''more than one vector index per table''';
	END IF;
	SET @cloudsql_vector_rows = NULL;
	SET @cloudsql_vector_q = CONCAT('SELECT COUNT(*) INTO @cloudsql_vector_rows FROM `', REPLACE(v_db, '`', '``'), '`.`', REPLACE(in_table, '`', '``'), '` WHERE `', REPLACE(in_column, '`', '``'), '` IS NOT NULL');
	PREPARE cloudsql_vector_stmt FROM @cloudsql_vector_q;
	EXECUTE cloudsql_vector_stmt;
	DEALLOCATE PREPARE cloudsql_vector_stmt;
	SET v_n = @cloudsql_vector_rows;
	SET @cloudsql_vector_rows = NULL;
	IF v_n < 1000 THEN
		SET v_msg = CONCAT('Vector index creation needs at least 1000 rows with non-NULL embeddings in the base table; ', v_db, '.', in_table, ' has ', v_n);
		SIGNAL SQLSTATE 'HY000' SET MYSQL_ERRNO = 1105, MESSAGE_TEXT = v_msg;
	END IF;
	IF in_leaves IS NULL THEN
		SET in_leaves = GREATEST(1, ROUND(SQRT(v_n)));
	END IF;
	IF in_leaves > v_n THEN
		SET v_msg = CONCAT('NUM_LEAVES ', in_leaves, ' can''t be larger than the number of embeddings in the base table, ', v_n);
		SIGNAL SQLSTATE 'HY000' SET MYSQL_ERRNO = 1105, MESSAGE_TEXT = v_msg;
	END IF;
	SET @cloudsql_vector_q = CONCAT('ALTER TABLE `', REPLACE(v_db, '`', '``'), '`.`', REPLACE(in_table, '`', '``'), '` ADD INDEX `', REPLACE(in_index, '`', '``'), '` (`', REPLACE(in_column, '`', '``'), '`(4)) COMMENT ''cloudsql_vector SCANN ', in_measure, ''', LOCK=SHARED');
	PREPARE cloudsql_vector_stmt FROM @cloudsql_vector_q;
	EXECUTE cloudsql_vector_stmt;
	DEALLOCATE PREPARE cloudsql_vector_stmt;
	SET @cloudsql_vector_q = NULL;
	REPLACE INTO mysql.cloudsql_vector_indexes VALUES (v_db, in_table, in_index, in_column, v_len DIV 4, in_measure, in_leaves);
END$$
DELIMITER ;
