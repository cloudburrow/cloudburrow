CREATE FUNCTION IF NOT EXISTS string_to_vector RETURNS STRING SONAME 'cloudsql_vector.so';
CREATE FUNCTION IF NOT EXISTS vector_to_string RETURNS STRING SONAME 'cloudsql_vector.so';
CREATE FUNCTION IF NOT EXISTS vector_distance RETURNS REAL SONAME 'cloudsql_vector.so';
CREATE FUNCTION IF NOT EXISTS cosine_distance RETURNS REAL SONAME 'cloudsql_vector.so';
CREATE FUNCTION IF NOT EXISTS dot_product RETURNS REAL SONAME 'cloudsql_vector.so';
CREATE FUNCTION IF NOT EXISTS l2_squared_distance RETURNS REAL SONAME 'cloudsql_vector.so';
CREATE FUNCTION IF NOT EXISTS approx_distance RETURNS REAL SONAME 'cloudsql_vector.so';
CREATE FUNCTION IF NOT EXISTS cloudsql_vector_counter RETURNS INTEGER SONAME 'cloudsql_vector.so';
CREATE FUNCTION IF NOT EXISTS cloudsql_vector_note RETURNS INTEGER SONAME 'cloudsql_vector.so';
CREATE FUNCTION IF NOT EXISTS cloudsql_vector_first RETURNS INTEGER SONAME 'cloudsql_vector.so';
CREATE TABLE IF NOT EXISTS mysql.cloudsql_vector_indexes (db VARCHAR(64) NOT NULL, tbl VARCHAR(64) NOT NULL, index_name VARCHAR(64) NOT NULL, column_name VARCHAR(64) NOT NULL, dimension INT NOT NULL, dist_measure VARCHAR(16) NOT NULL, num_leaves BIGINT NOT NULL, PRIMARY KEY (db, tbl)) ENGINE=InnoDB;
CREATE TABLE IF NOT EXISTS mysql.cloudsql_vector_index_configs (db VARCHAR(64) NOT NULL, tbl VARCHAR(64) NOT NULL, config JSON NOT NULL, PRIMARY KEY (db, tbl)) ENGINE=InnoDB;
CREATE OR REPLACE DEFINER=`root`@`localhost` SQL SECURITY DEFINER VIEW mysql.cloudsql_vector_index_list AS SELECT v.index_name AS INDEX_NAME, CONCAT(v.db, '.', v.tbl) AS TABLE_NAME, COALESCE(JSON_UNQUOTE(JSON_EXTRACT(c.config, '$.INDEX_TYPE.value')), 'TREE_SQ') AS INDEX_TYPE, v.dimension AS DIMENSION, v.dist_measure AS DIST_MEASURE, 'Ready' AS STATUS, 'INDEX_READY_TO_USE' AS STATE, v.num_leaves AS NUM_LEAVES, v.num_leaves AS NUM_LEAVES_TO_SEARCH, cloudsql_vector_counter('q', CONCAT(v.db, '.', v.tbl), 0) AS QUERIES, cloudsql_vector_counter('m', CONCAT(v.db, '.', v.tbl), 0) AS MUTATIONS, COALESCE(CAST(JSON_EXTRACT(c.config, '$.cloudsql_preview.index_memory') AS UNSIGNED), v.num_leaves * v.dimension * 8) AS TREE_MEMORY FROM mysql.cloudsql_vector_indexes v LEFT JOIN mysql.cloudsql_vector_index_configs c ON c.db = v.db AND c.tbl = v.tbl WHERE EXISTS (SELECT 1 FROM information_schema.STATISTICS s WHERE s.TABLE_SCHEMA = v.db AND s.TABLE_NAME = v.tbl AND s.INDEX_NAME = v.index_name);
CREATE OR REPLACE DEFINER=`root`@`localhost` SQL SECURITY DEFINER VIEW mysql.cloudsql_innodb_vector_indexes AS SELECT * FROM mysql.cloudsql_vector_index_list WHERE cloudsql_vector_counter('l', TABLE_NAME, 0) = 1;
DO cloudsql_vector_counter('x', '', @@CLOUDSQL_VECTOR_MAX_MEM_SIZE@@);
CREATE OR REPLACE DEFINER=`root`@`localhost` SQL SECURITY DEFINER VIEW mysql.cloudsql_innodb_all_vector_indexes AS SELECT ii.INDEX_ID AS id, it.TABLE_ID AS table_id, CAST(0 AS UNSIGNED) AS sub_table_id, 'INDEX_READY_TO_USE' AS state, 0 AS corrupted, COALESCE(JSON_REMOVE(c.config, '$.cloudsql_preview'), JSON_OBJECT('INDEX_TYPE', JSON_OBJECT('value', 'TREE_SQ', 'source', 'D'), 'QUANTIZER', JSON_OBJECT('value', 'SQ8', 'source', 'D'), 'DISTANCE_MEASURE', JSON_OBJECT('value', v.dist_measure, 'source', 'C'), 'NUM_LEAVES', JSON_OBJECT('value', v.num_leaves, 'source', 'G'), 'NUM_LEAVES_TO_SEARCH', JSON_OBJECT('value', v.num_leaves, 'source', 'G'), 'DIMENSION', JSON_OBJECT('value', v.dimension, 'source', 'G'))) AS config FROM mysql.cloudsql_vector_indexes v JOIN information_schema.INNODB_TABLES it ON it.NAME = CONCAT(v.db, '/', v.tbl) JOIN information_schema.INNODB_INDEXES ii ON ii.TABLE_ID = it.TABLE_ID AND ii.NAME = v.index_name LEFT JOIN mysql.cloudsql_vector_index_configs c ON c.db = v.db AND c.tbl = v.tbl;
CREATE OR REPLACE DEFINER=`root`@`localhost` SQL SECURITY DEFINER VIEW mysql.cloudsql_innodb_vector_indexes_memory AS SELECT 'ENABLED' AS STATE, CAST(@@CLOUDSQL_VECTOR_MAX_MEM_SIZE@@ AS UNSIGNED) AS TOTAL_MEMORY, CAST(COALESCE(SUM(TREE_MEMORY), 0) AS UNSIGNED) AS INDEX_MEMORY, CAST(0 AS UNSIGNED) AS TRAINING_MEMORY, COUNT(*) AS LOADED_INDEX FROM mysql.cloudsql_innodb_vector_indexes;
CREATE OR REPLACE DEFINER=`root`@`localhost` SQL SECURITY DEFINER VIEW mysql.vector_indexes AS SELECT CONCAT(v.db, '.', v.index_name) AS index_name, CONCAT(v.db, '.', v.tbl) AS table_name, v.column_name AS column_name, COALESCE(JSON_UNQUOTE(JSON_EXTRACT(c.config, '$.cloudsql_preview.options')), CONCAT('distance_measure=', v.dist_measure)) AS index_options, 'ACTIVE' AS status, CAST(JSON_UNQUOTE(JSON_EXTRACT(c.config, '$.cloudsql_preview.create_time')) AS DATETIME) AS create_time, CAST(JSON_UNQUOTE(JSON_EXTRACT(c.config, '$.cloudsql_preview.update_time')) AS DATETIME) AS update_time FROM mysql.cloudsql_vector_indexes v LEFT JOIN mysql.cloudsql_vector_index_configs c ON c.db = v.db AND c.tbl = v.tbl WHERE EXISTS (SELECT 1 FROM information_schema.STATISTICS s WHERE s.TABLE_SCHEMA = v.db AND s.TABLE_NAME = v.tbl AND s.INDEX_NAME = v.index_name);
DROP PROCEDURE IF EXISTS mysql.create_vector_index;
DROP PROCEDURE IF EXISTS mysql.alter_vector_index;
DROP PROCEDURE IF EXISTS mysql.drop_vector_index;
DROP PROCEDURE IF EXISTS mysql.cloudsql_vector_preview_options;
DROP PROCEDURE IF EXISTS mysql.cloudsql_vector_index_table;
DELIMITER $$
CREATE DEFINER=`root`@`localhost` PROCEDURE mysql.cloudsql_vector_index_table(IN v_db VARCHAR(64), IN in_table VARCHAR(64), IN in_column VARCHAR(64), OUT o_len BIGINT, OUT o_n BIGINT) SQL SECURITY DEFINER
BEGIN
	DECLARE v_engine VARCHAR(64);
	DECLARE v_options VARCHAR(2048);
	DECLARE v_type VARCHAR(64);
	DECLARE v_len BIGINT;
	DECLARE v_extra VARCHAR(256);
	DECLARE v_n BIGINT;
	DECLARE v_msg VARCHAR(512);
	SET v_engine = (SELECT ENGINE FROM information_schema.TABLES WHERE TABLE_SCHEMA = v_db AND TABLE_NAME = in_table AND TABLE_TYPE = 'BASE TABLE');
	SET v_options = (SELECT CREATE_OPTIONS FROM information_schema.TABLES WHERE TABLE_SCHEMA = v_db AND TABLE_NAME = in_table AND TABLE_TYPE = 'BASE TABLE');
	IF v_engine IS NULL THEN
		SET v_msg = LEFT(CONCAT('Table ''', v_db, '.', in_table, ''' doesn''t exist'), 128);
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
		SET v_msg = LEFT(CONCAT('Key column ''', in_column, ''' doesn''t exist in table'), 128);
		SIGNAL SQLSTATE '42000' SET MYSQL_ERRNO = 1072, MESSAGE_TEXT = v_msg;
	END IF;
	IF v_type <> 'varbinary' OR v_extra LIKE '%GENERATED%' OR NOT EXISTS (SELECT 1 FROM information_schema.TABLE_CONSTRAINTS tc JOIN information_schema.CHECK_CONSTRAINTS cc ON cc.CONSTRAINT_SCHEMA = tc.CONSTRAINT_SCHEMA AND cc.CONSTRAINT_NAME = tc.CONSTRAINT_NAME WHERE tc.TABLE_SCHEMA = v_db AND tc.TABLE_NAME = in_table AND tc.CONSTRAINT_TYPE = 'CHECK' AND REPLACE(cc.CHECK_CLAUSE, ' ', '') LIKE CONCAT('%length(`', REPLACE(in_column, '`', '``'), '`)=', v_len, ')%')) THEN
		SET v_msg = LEFT(CONCAT('Column ''', in_column, ''' is not a vector embedding column'), 128);
		SIGNAL SQLSTATE 'HY000' SET MYSQL_ERRNO = 1105, MESSAGE_TEXT = v_msg;
	END IF;
	IF NOT EXISTS (SELECT 1 FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = v_db AND TABLE_NAME = in_table AND INDEX_NAME = 'PRIMARY') THEN
		SIGNAL SQLSTATE '42000' SET MYSQL_ERRNO = 1173, MESSAGE_TEXT = 'This table type requires a primary key';
	END IF;
	IF EXISTS (SELECT 1 FROM information_schema.STATISTICS s JOIN information_schema.COLUMNS c ON c.TABLE_SCHEMA = s.TABLE_SCHEMA AND c.TABLE_NAME = s.TABLE_NAME AND c.COLUMN_NAME = s.COLUMN_NAME WHERE s.TABLE_SCHEMA = v_db AND s.TABLE_NAME = in_table AND s.INDEX_NAME = 'PRIMARY' AND c.DATA_TYPE IN ('bit', 'binary', 'varbinary', 'json', 'tinyblob', 'blob', 'mediumblob', 'longblob', 'tinytext', 'text', 'mediumtext', 'longtext', 'geometry', 'point', 'linestring', 'polygon', 'multipoint', 'multilinestring', 'multipolygon', 'geomcollection', 'geometrycollection')) THEN
		SIGNAL SQLSTATE '42000' SET MYSQL_ERRNO = 1235, MESSAGE_TEXT = 'A vector index can''t use a primary key of type BIT, BINARY, VARBINARY, JSON, BLOB, TEXT or spatial data';
	END IF;
	IF EXISTS (SELECT 1 FROM mysql.cloudsql_vector_index_list WHERE TABLE_NAME = CONCAT(v_db, '.', in_table)) THEN
		SIGNAL SQLSTATE '42000' SET MYSQL_ERRNO = 1235, MESSAGE_TEXT = 'This version of MySQL doesn''t yet support ''more than one vector index per table''';
	END IF;
	SET @cloudsql_vector_rows = NULL;
	SET @cloudsql_vector_q = CONCAT('SELECT COUNT(*) INTO @cloudsql_vector_rows FROM `', REPLACE(v_db, '`', '``'), '`.`', REPLACE(in_table, '`', '``'), '` WHERE `', REPLACE(in_column, '`', '``'), '` IS NOT NULL');
	PREPARE cloudsql_vector_stmt FROM @cloudsql_vector_q;
	EXECUTE cloudsql_vector_stmt;
	DEALLOCATE PREPARE cloudsql_vector_stmt;
	SET v_n = @cloudsql_vector_rows;
	SET @cloudsql_vector_rows = NULL;
	SET o_len = v_len, o_n = v_n;
END$$
DROP PROCEDURE IF EXISTS mysql.cloudsql_vector_create_index$$
CREATE DEFINER=`root`@`localhost` PROCEDURE mysql.cloudsql_vector_create_index(IN cur_db VARCHAR(64), IN in_db VARCHAR(64), IN in_table VARCHAR(64), IN in_column VARCHAR(64), IN in_index VARCHAR(64), IN in_measure VARCHAR(16), IN in_leaves BIGINT) SQL SECURITY DEFINER
BEGIN
	DECLARE v_db VARCHAR(64) DEFAULT COALESCE(in_db, cur_db);
	DECLARE v_len BIGINT;
	DECLARE v_n BIGINT;
	DECLARE v_msg VARCHAR(512);
	DECLARE v_q TEXT;
	DECLARE v_leaves_src CHAR(1) DEFAULT IF(in_leaves IS NULL, 'G', 'C');
	IF v_db IS NULL THEN
		SIGNAL SQLSTATE '3D000' SET MYSQL_ERRNO = 1046, MESSAGE_TEXT = 'No database selected';
	END IF;
	CALL mysql.cloudsql_vector_index_table(v_db, in_table, in_column, v_len, v_n);
	IF v_n < 1000 THEN
		SET v_msg = CONCAT('Vector index creation needs at least 1000 rows with non-NULL embeddings; the table has ', v_n);
		SIGNAL SQLSTATE 'HY000' SET MYSQL_ERRNO = 1105, MESSAGE_TEXT = v_msg;
	END IF;
	IF in_leaves IS NULL THEN
		SET in_leaves = GREATEST(1, ROUND(SQRT(v_n)));
	END IF;
	IF in_leaves > v_n THEN
		SET v_msg = CONCAT('NUM_LEAVES ', in_leaves, ' can''t be larger than the number of embeddings in the base table (', v_n, ')');
		SIGNAL SQLSTATE 'HY000' SET MYSQL_ERRNO = 1105, MESSAGE_TEXT = v_msg;
	END IF;
	SET @cloudsql_vector_q = CONCAT('ALTER TABLE `', REPLACE(v_db, '`', '``'), '`.`', REPLACE(in_table, '`', '``'), '` ADD INDEX `', REPLACE(in_index, '`', '``'), '` (`', REPLACE(in_column, '`', '``'), '`(4)) COMMENT ''cloudsql_vector SCANN ', in_measure, ''', LOCK=SHARED');
	PREPARE cloudsql_vector_stmt FROM @cloudsql_vector_q;
	EXECUTE cloudsql_vector_stmt;
	DEALLOCATE PREPARE cloudsql_vector_stmt;
	SET @cloudsql_vector_q = NULL;
	REPLACE INTO mysql.cloudsql_vector_indexes VALUES (v_db, in_table, in_index, in_column, v_len DIV 4, in_measure, in_leaves);
	REPLACE INTO mysql.cloudsql_vector_index_configs VALUES (v_db, in_table, JSON_OBJECT('INDEX_TYPE', JSON_OBJECT('value', 'TREE_SQ', 'source', 'D'), 'QUANTIZER', JSON_OBJECT('value', 'SQ8', 'source', 'D'), 'DISTANCE_MEASURE', JSON_OBJECT('value', in_measure, 'source', 'C'), 'NUM_LEAVES', JSON_OBJECT('value', in_leaves, 'source', v_leaves_src), 'NUM_LEAVES_TO_SEARCH', JSON_OBJECT('value', in_leaves, 'source', 'G'), 'DIMENSION', JSON_OBJECT('value', v_len DIV 4, 'source', 'G')));
	DO cloudsql_vector_counter('r', CONCAT(v_db, '.', in_table), 0);
	DO cloudsql_vector_counter('l', CONCAT(v_db, '.', in_table), in_leaves * (v_len DIV 4) * 8);
	SET @cloudsql_vector_q = CONCAT('SELECT COUNT(*) INTO @cloudsql_vector_rows FROM `', REPLACE(v_db, '`', '``'), '`.`', REPLACE(in_table, '`', '``'), '`');
	PREPARE cloudsql_vector_stmt FROM @cloudsql_vector_q;
	EXECUTE cloudsql_vector_stmt;
	DEALLOCATE PREPARE cloudsql_vector_stmt;
	SET @cloudsql_vector_q = NULL;
	UPDATE mysql.innodb_table_stats SET n_rows = @cloudsql_vector_rows, last_update = NOW() WHERE database_name = v_db AND table_name = in_table;
	SET @cloudsql_vector_rows = NULL;
END$$
DROP FUNCTION IF EXISTS mysql.cloudsql_vector_search$$
CREATE DEFINER=`root`@`localhost` FUNCTION mysql.cloudsql_vector_search(cur_db VARCHAR(64), in_db VARCHAR(64), in_table VARCHAR(64), in_opts VARCHAR(1024), in_limit BIGINT, in_calls INT) RETURNS VARCHAR(256) NOT DETERMINISTIC READS SQL DATA SQL SECURITY DEFINER
BEGIN
	DECLARE v_db VARCHAR(64) DEFAULT COALESCE(in_db, cur_db);
	DECLARE v_measure VARCHAR(16);
	DECLARE v_want VARCHAR(64);
	DECLARE v_why VARCHAR(200);
	DECLARE v_index VARCHAR(64);
	DECLARE v_mem BIGINT;
	DECLARE v_rows BIGINT;
	DECLARE v_late TEXT;
	DECLARE v_late_n INT DEFAULT 0;
	SET v_measure = (SELECT DIST_MEASURE FROM mysql.cloudsql_vector_index_list WHERE TABLE_NAME = CONCAT(v_db, '.', in_table) LIMIT 1);
	SET v_index = (SELECT INDEX_NAME FROM mysql.cloudsql_vector_index_list WHERE TABLE_NAME = CONCAT(v_db, '.', in_table) LIMIT 1);
	SET v_mem = (SELECT TREE_MEMORY FROM mysql.cloudsql_vector_index_list WHERE TABLE_NAME = CONCAT(v_db, '.', in_table) LIMIT 1);
	SET v_rows = (SELECT n_rows FROM mysql.innodb_table_stats WHERE database_name = v_db AND table_name = in_table);
	SET v_want = UPPER(REGEXP_REPLACE(REGEXP_SUBSTR(LOWER(in_opts), 'distance_measure[[:space:]]*=[[:space:]]*[a-z0-9_]+'), '^distance_measure[[:space:]]*=[[:space:]]*', ''));
	IF v_measure IS NULL THEN
		SET v_late = (SELECT GROUP_CONCAT(ii.NAME) FROM information_schema.INNODB_TABLES it JOIN information_schema.INNODB_INDEXES ii ON ii.TABLE_ID = it.TABLE_ID WHERE it.NAME = CONCAT(v_db, '/', in_table) AND NOT EXISTS (SELECT 1 FROM information_schema.STATISTICS s WHERE s.TABLE_SCHEMA = v_db AND s.TABLE_NAME = in_table AND s.INDEX_NAME = ii.NAME));
		IF v_late IS NOT NULL THEN
			BEGIN
				DECLARE CONTINUE HANDLER FOR SQLEXCEPTION SET v_late_n = 0;
				SELECT COUNT(*) INTO v_late_n FROM mysql.cloudsql_vector_indexes WHERE db = v_db AND tbl = in_table AND FIND_IN_SET(index_name, v_late) > 0 FOR SHARE;
			END;
		END IF;
	END IF;
	IF v_measure IS NULL AND v_late_n > 0 THEN
		SET v_why = 'the vector index is invisible to the current transaction';
	ELSEIF v_measure IS NULL THEN
		SET v_why = 'there is no vector index on the base table';
	ELSEIF v_want IS NOT NULL AND v_want <> v_measure THEN
		SET v_why = 'the vector index uses a different distance measure';
	ELSEIF in_limit IS NULL THEN
		SET v_why = 'no LIMIT is specified';
	ELSEIF in_limit > 10000 THEN
		SET v_why = 'the LIMIT is greater than 10000';
	ELSEIF in_calls > 1 THEN
		SET v_why = 'more than one approx_distance call on the same base table';
	ELSEIF EXISTS (SELECT 1 FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = v_db AND TABLE_NAME = in_table AND INDEX_NAME = v_index AND IS_VISIBLE = 'NO') THEN
		SET v_why = 'the vector index is invisible';
	ELSEIF v_rows IS NOT NULL AND v_rows <= in_limit THEN
		SET v_why = CONCAT('the optimizer calculated that KNN is more efficient: the table has about ', v_rows, ' rows and the LIMIT is ', in_limit);
	END IF;
	IF v_why IS NULL THEN
		DO cloudsql_vector_counter('l', CONCAT(v_db, '.', in_table), v_mem);
		RETURN CONCAT('q', v_db, '.', in_table);
	END IF;
	RETURN CONCAT('f', v_why);
END$$
DROP FUNCTION IF EXISTS mysql.cloudsql_vector_resolve$$
CREATE DEFINER=`root`@`localhost` FUNCTION mysql.cloudsql_vector_resolve(cur_db VARCHAR(64), in_target JSON) RETURNS VARCHAR(300) NOT DETERMINISTIC READS SQL DATA SQL SECURITY DEFINER
BEGIN
	DECLARE v_col VARCHAR(64) DEFAULT JSON_UNQUOTE(JSON_EXTRACT(in_target, '$.c'));
	DECLARE v_scopes INT DEFAULT COALESCE(JSON_LENGTH(in_target, '$.s'), 0);
	DECLARE v_s INT DEFAULT 0;
	DECLARE v_k INT;
	DECLARE v_n INT;
	DECLARE v_hits INT;
	DECLARE v_db VARCHAR(64);
	DECLARE v_table VARCHAR(64);
	DECLARE v_found VARCHAR(300);
	IF v_col IS NULL THEN
		SET v_table = JSON_UNQUOTE(JSON_EXTRACT(in_target, '$.t'));
		IF v_table IS NULL THEN
			RETURN 'none';
		END IF;
		RETURN JSON_ARRAY(COALESCE(JSON_UNQUOTE(JSON_EXTRACT(in_target, '$.d')), cur_db), v_table);
	END IF;
	WHILE v_s < v_scopes DO
		SET v_n = COALESCE(JSON_LENGTH(in_target, CONCAT('$.s[', v_s, '].b')), 0);
		SET v_k = 0;
		SET v_hits = 0;
		SET v_found = NULL;
		WHILE v_k < v_n DO
			SET v_db = COALESCE(JSON_UNQUOTE(JSON_EXTRACT(in_target, CONCAT('$.s[', v_s, '].b[', v_k, '].d'))), cur_db);
			SET v_table = JSON_UNQUOTE(JSON_EXTRACT(in_target, CONCAT('$.s[', v_s, '].b[', v_k, '].t')));
			IF EXISTS (SELECT 1 FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = v_db AND TABLE_NAME = v_table AND COLUMN_NAME = v_col) THEN
				SET v_hits = v_hits + 1;
				SET v_found = JSON_ARRAY(v_db, v_table);
			END IF;
			SET v_k = v_k + 1;
		END WHILE;
		IF v_hits = 1 THEN
			RETURN v_found;
		END IF;
		IF v_hits > 1 OR JSON_EXTRACT(in_target, CONCAT('$.s[', v_s, '].x')) IS NOT NULL THEN
			RETURN 'none';
		END IF;
		SET v_s = v_s + 1;
	END WHILE;
	RETURN 'none';
END$$
DROP FUNCTION IF EXISTS mysql.cloudsql_vector_search_in$$
CREATE DEFINER=`root`@`localhost` FUNCTION mysql.cloudsql_vector_search_in(cur_db VARCHAR(64), in_calls JSON, in_call INT, in_opts VARCHAR(1024), in_limit BIGINT) RETURNS VARCHAR(256) NOT DETERMINISTIC READS SQL DATA SQL SECURITY DEFINER
BEGIN
	DECLARE v_n INT DEFAULT JSON_LENGTH(in_calls);
	DECLARE v_i INT DEFAULT 0;
	DECLARE v_count INT DEFAULT 0;
	DECLARE v_mine VARCHAR(300) DEFAULT mysql.cloudsql_vector_resolve(cur_db, JSON_EXTRACT(in_calls, CONCAT('$[', in_call, ']')));
	WHILE v_i < v_n DO
		IF mysql.cloudsql_vector_resolve(cur_db, JSON_EXTRACT(in_calls, CONCAT('$[', v_i, ']'))) = v_mine THEN
			IF v_i < in_call THEN
				RETURN 's';
			END IF;
			SET v_count = v_count + 1;
		END IF;
		SET v_i = v_i + 1;
	END WHILE;
	IF v_mine = 'none' THEN
		RETURN mysql.cloudsql_vector_search(cur_db, NULL, NULL, in_opts, in_limit, v_count);
	END IF;
	RETURN mysql.cloudsql_vector_search(cur_db, JSON_UNQUOTE(JSON_EXTRACT(v_mine, '$[0]')), JSON_UNQUOTE(JSON_EXTRACT(v_mine, '$[1]')), in_opts, in_limit, v_count);
END$$
DROP PROCEDURE IF EXISTS mysql.cloudsql_vector_ddl_check$$
CREATE DEFINER=`root`@`localhost` PROCEDURE mysql.cloudsql_vector_ddl_check(IN cur_db VARCHAR(64), IN in_db VARCHAR(64), IN in_table VARCHAR(64), IN in_head LONGTEXT, IN in_tail LONGTEXT, IN in_instant VARCHAR(32)) SQL SECURITY DEFINER
cloudsql_vector_ddl_check_body: BEGIN
	DECLARE v_db VARCHAR(64) DEFAULT COALESCE(in_db, cur_db);
	DECLARE v_shadow VARCHAR(64) DEFAULT CONCAT('cloudsql_vector_ddl_', CONNECTION_ID());
	DECLARE v_qs VARCHAR(200);
	DECLARE v_id0 BIGINT UNSIGNED;
	DECLARE v_id1 BIGINT UNSIGNED;
	DECLARE v_pk0 TEXT;
	DECLARE v_pk1 TEXT;
	DECLARE v_c0 BIGINT;
	DECLARE v_c1 BIGINT;
	DECLARE v_space VARCHAR(16);
	DECLARE v_failed INT DEFAULT 0;
	DECLARE v_inst INT DEFAULT 0;
	DECLARE v_reason VARCHAR(160) DEFAULT NULL;
	DECLARE v_refuse VARCHAR(160) DEFAULT NULL;
	DECLARE v_indexed INT DEFAULT 0;
	DECLARE v_vec INT DEFAULT 0;
	IF v_db IS NULL THEN
		LEAVE cloudsql_vector_ddl_check_body;
	END IF;
	SET v_indexed = EXISTS (SELECT 1 FROM mysql.cloudsql_vector_indexes v JOIN information_schema.STATISTICS s ON s.TABLE_SCHEMA = v.db AND s.TABLE_NAME = v.tbl AND s.INDEX_NAME = v.index_name WHERE v.db = v_db AND v.tbl = in_table);
	SET v_vec = EXISTS (SELECT 1 FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = v_db AND TABLE_NAME = in_table AND COLUMN_COMMENT LIKE 'cloudsql\_vector VECTOR(%');
	IF v_indexed = 0 AND v_vec = 0 THEN
		LEAVE cloudsql_vector_ddl_check_body;
	END IF;
	IF v_indexed = 0 THEN
		SET in_instant = '';
	END IF;
	SET v_qs = CONCAT('`', REPLACE(v_db, '`', '``'), '`.`', v_shadow, '`');
	BEGIN
		DECLARE CONTINUE HANDLER FOR SQLEXCEPTION SET v_failed = 1;
		SET @cloudsql_vector_q = CONCAT('DROP TABLE IF EXISTS ', v_qs);
		PREPARE cloudsql_vector_stmt FROM @cloudsql_vector_q;
		EXECUTE cloudsql_vector_stmt;
		SET @cloudsql_vector_q = CONCAT('CREATE TABLE ', v_qs, ' LIKE `', REPLACE(v_db, '`', '``'), '`.`', REPLACE(in_table, '`', '``'), '`');
		PREPARE cloudsql_vector_stmt FROM @cloudsql_vector_q;
		EXECUTE cloudsql_vector_stmt;
	END;
	IF v_failed = 0 THEN
		SET v_id0 = (SELECT TABLE_ID FROM information_schema.INNODB_TABLES WHERE NAME = CONCAT(v_db, '/', v_shadow));
		SET v_pk0 = (SELECT GROUP_CONCAT(COLUMN_NAME, ':', COALESCE(SUB_PART, '') ORDER BY SEQ_IN_INDEX) FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = v_db AND TABLE_NAME = v_shadow AND INDEX_NAME = 'PRIMARY');
		SET v_c0 = (SELECT COUNT(*) FROM information_schema.TABLE_CONSTRAINTS tc LEFT JOIN information_schema.CHECK_CONSTRAINTS cc ON cc.CONSTRAINT_SCHEMA = tc.CONSTRAINT_SCHEMA AND cc.CONSTRAINT_NAME = tc.CONSTRAINT_NAME WHERE tc.TABLE_SCHEMA = v_db AND tc.TABLE_NAME = v_shadow AND tc.CONSTRAINT_TYPE IN ('CHECK', 'FOREIGN KEY') AND EXISTS (SELECT 1 FROM information_schema.STATISTICS s WHERE s.TABLE_SCHEMA = v_db AND s.TABLE_NAME = v_shadow AND s.INDEX_NAME = 'PRIMARY' AND ((tc.CONSTRAINT_TYPE = 'CHECK' AND LOCATE(CONCAT('`', s.COLUMN_NAME, '`'), cc.CHECK_CLAUSE) > 0) OR EXISTS (SELECT 1 FROM information_schema.KEY_COLUMN_USAGE k WHERE k.CONSTRAINT_SCHEMA = tc.CONSTRAINT_SCHEMA AND k.CONSTRAINT_NAME = tc.CONSTRAINT_NAME AND k.TABLE_NAME = v_shadow AND k.COLUMN_NAME = s.COLUMN_NAME))));
		IF in_instant <> '' THEN
			BEGIN
				DECLARE CONTINUE HANDLER FOR SQLEXCEPTION SET v_inst = -1;
				SET @cloudsql_vector_q = CONCAT(in_head, v_qs, in_tail, in_instant);
				PREPARE cloudsql_vector_stmt FROM @cloudsql_vector_q;
				EXECUTE cloudsql_vector_stmt;
			END;
			SET v_inst = IF(v_inst = 0, 1, 0);
		END IF;
		IF v_inst = 0 THEN
			BEGIN
				DECLARE CONTINUE HANDLER FOR SQLEXCEPTION SET v_failed = 1;
				SET @cloudsql_vector_q = CONCAT(in_head, v_qs, in_tail);
				PREPARE cloudsql_vector_stmt FROM @cloudsql_vector_q;
				EXECUTE cloudsql_vector_stmt;
			END;
		END IF;
		IF v_failed = 0 THEN
			SET v_id1 = (SELECT TABLE_ID FROM information_schema.INNODB_TABLES WHERE NAME = CONCAT(v_db, '/', v_shadow));
			SET v_space = (SELECT SPACE_TYPE FROM information_schema.INNODB_TABLES WHERE NAME = CONCAT(v_db, '/', v_shadow));
			SET v_pk1 = (SELECT GROUP_CONCAT(COLUMN_NAME, ':', COALESCE(SUB_PART, '') ORDER BY SEQ_IN_INDEX) FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = v_db AND TABLE_NAME = v_shadow AND INDEX_NAME = 'PRIMARY');
			SET v_c1 = (SELECT COUNT(*) FROM information_schema.TABLE_CONSTRAINTS tc LEFT JOIN information_schema.CHECK_CONSTRAINTS cc ON cc.CONSTRAINT_SCHEMA = tc.CONSTRAINT_SCHEMA AND cc.CONSTRAINT_NAME = tc.CONSTRAINT_NAME WHERE tc.TABLE_SCHEMA = v_db AND tc.TABLE_NAME = v_shadow AND tc.CONSTRAINT_TYPE IN ('CHECK', 'FOREIGN KEY') AND EXISTS (SELECT 1 FROM information_schema.STATISTICS s WHERE s.TABLE_SCHEMA = v_db AND s.TABLE_NAME = v_shadow AND s.INDEX_NAME = 'PRIMARY' AND ((tc.CONSTRAINT_TYPE = 'CHECK' AND LOCATE(CONCAT('`', s.COLUMN_NAME, '`'), cc.CHECK_CLAUSE) > 0) OR EXISTS (SELECT 1 FROM information_schema.KEY_COLUMN_USAGE k WHERE k.CONSTRAINT_SCHEMA = tc.CONSTRAINT_SCHEMA AND k.CONSTRAINT_NAME = tc.CONSTRAINT_NAME AND k.TABLE_NAME = v_shadow AND k.COLUMN_NAME = s.COLUMN_NAME))));
			IF v_vec = 1 AND EXISTS (SELECT 1 FROM information_schema.COLUMNS o JOIN information_schema.COLUMNS c ON c.TABLE_SCHEMA = o.TABLE_SCHEMA AND c.TABLE_NAME = v_shadow AND c.COLUMN_NAME = o.COLUMN_NAME WHERE o.TABLE_SCHEMA = v_db AND o.TABLE_NAME = in_table AND o.COLUMN_COMMENT LIKE 'cloudsql\_vector VECTOR(%' AND NOT (c.COLUMN_TYPE <=> o.COLUMN_TYPE AND c.COLUMN_COMMENT <=> o.COLUMN_COMMENT)) THEN
				SET v_refuse = 'This version of MySQL doesn''t yet support ''modifying or dropping the comment or constraint of a vector embedding column''';
			ELSEIF v_indexed = 0 THEN
				SET v_reason = NULL;
			ELSEIF NOT (v_pk0 <=> v_pk1) THEN
				SET v_reason = 'You can''t drop or change the primary key of a table with a vector index. Drop the vector index first.';
			ELSEIF v_space = 'General' THEN
				SET v_reason = 'You can''t move a table with a vector index to a general tablespace. Drop the vector index first.';
			ELSEIF v_c1 > v_c0 THEN
				SET v_reason = 'You can''t add a constraint to the primary key of a table with a vector index. Drop the vector index first.';
			ELSEIF v_inst = 0 AND NOT (v_id0 <=> v_id1) THEN
				SET v_reason = 'Alter table operations that require the copy algorithm or a table rebuild aren''t supported on a table with a vector index.';
			END IF;
		END IF;
	END IF;
	BEGIN
		DECLARE CONTINUE HANDLER FOR SQLEXCEPTION BEGIN END;
		SET @cloudsql_vector_q = CONCAT('DROP TABLE IF EXISTS ', v_qs);
		PREPARE cloudsql_vector_stmt FROM @cloudsql_vector_q;
		EXECUTE cloudsql_vector_stmt;
		DEALLOCATE PREPARE cloudsql_vector_stmt;
	END;
	SET @cloudsql_vector_q = NULL;
	IF v_refuse IS NOT NULL THEN
		SIGNAL SQLSTATE '42000' SET MYSQL_ERRNO = 1235, MESSAGE_TEXT = v_refuse;
	END IF;
	IF v_reason IS NOT NULL THEN
		SIGNAL SQLSTATE '0A000' SET MYSQL_ERRNO = 1846, MESSAGE_TEXT = v_reason;
	END IF;
END$$
DROP PROCEDURE IF EXISTS mysql.cloudsql_vector_alter$$
CREATE DEFINER=`root`@`localhost` PROCEDURE mysql.cloudsql_vector_alter(IN cur_db VARCHAR(64), IN in_db VARCHAR(64), IN in_table VARCHAR(64), IN in_head LONGTEXT, IN in_tail LONGTEXT, IN in_instant VARCHAR(32)) SQL SECURITY INVOKER
BEGIN
	DECLARE v_db VARCHAR(64) DEFAULT COALESCE(in_db, cur_db);
	IF v_db IS NULL THEN
		SIGNAL SQLSTATE '3D000' SET MYSQL_ERRNO = 1046, MESSAGE_TEXT = 'No database selected';
	END IF;
	CALL mysql.cloudsql_vector_ddl_check(cur_db, in_db, in_table, in_head, in_tail, in_instant);
	SET @cloudsql_vector_q = CONCAT(in_head, '`', REPLACE(v_db, '`', '``'), '`.`', REPLACE(in_table, '`', '``'), '`', in_tail);
	PREPARE cloudsql_vector_stmt FROM @cloudsql_vector_q;
	SET @cloudsql_vector_q = NULL;
	EXECUTE cloudsql_vector_stmt;
	DEALLOCATE PREPARE cloudsql_vector_stmt;
END$$
DROP PROCEDURE IF EXISTS mysql.cloudsql_vector_alter_renaming$$
CREATE DEFINER=`root`@`localhost` PROCEDURE mysql.cloudsql_vector_alter_renaming(IN cur_db VARCHAR(64), IN in_db VARCHAR(64), IN in_table VARCHAR(64), IN in_head LONGTEXT, IN in_check_tail LONGTEXT, IN in_tail LONGTEXT, IN in_instant VARCHAR(32)) SQL SECURITY INVOKER
BEGIN
	DECLARE v_db VARCHAR(64) DEFAULT COALESCE(in_db, cur_db);
	IF v_db IS NULL OR in_tail IS NULL THEN
		SIGNAL SQLSTATE '3D000' SET MYSQL_ERRNO = 1046, MESSAGE_TEXT = 'No database selected';
	END IF;
	CALL mysql.cloudsql_vector_ddl_check(cur_db, in_db, in_table, in_head, in_check_tail, in_instant);
	SET @cloudsql_vector_q = CONCAT(in_head, '`', REPLACE(v_db, '`', '``'), '`.`', REPLACE(in_table, '`', '``'), '`', in_tail);
	PREPARE cloudsql_vector_stmt FROM @cloudsql_vector_q;
	SET @cloudsql_vector_q = NULL;
	EXECUTE cloudsql_vector_stmt;
	DEALLOCATE PREPARE cloudsql_vector_stmt;
END$$
DROP PROCEDURE IF EXISTS mysql.cloudsql_vector_preview_options$$
CREATE DEFINER=`root`@`localhost` PROCEDURE mysql.cloudsql_vector_preview_options(IN in_params TEXT, IN in_n BIGINT, IN in_dim BIGINT, OUT o_type VARCHAR(16), OUT o_measure VARCHAR(16), OUT o_parts BIGINT, OUT o_norm VARCHAR(1024), OUT o_config JSON) SQL SECURITY DEFINER
BEGIN
	DECLARE v_rest TEXT DEFAULT TRIM(COALESCE(in_params, ''));
	DECLARE v_item TEXT;
	DECLARE v_key VARCHAR(256);
	DECLARE v_val VARCHAR(256);
	DECLARE v_msg VARCHAR(512);
	DECLARE v_seen VARCHAR(256) DEFAULT ',';
	DECLARE v_neighbors BIGINT DEFAULT 10;
	DECLARE v_mem BIGINT;
	DECLARE v_type_src CHAR(1) DEFAULT 'G';
	DECLARE v_measure_src CHAR(1) DEFAULT 'D';
	DECLARE v_neighbors_src CHAR(1) DEFAULT 'D';
	DECLARE v_parts_src CHAR(1) DEFAULT 'G';
	SET o_type = NULL, o_measure = 'L2_SQUARED', o_parts = NULL, o_norm = '';
	WHILE v_rest <> '' DO
		SET v_item = TRIM(SUBSTRING_INDEX(v_rest, ',', 1));
		SET v_rest = IF(LOCATE(',', v_rest) > 0, TRIM(SUBSTRING(v_rest, LOCATE(',', v_rest) + 1)), '');
		IF LOCATE('=', v_item) = 0 THEN
			SET v_msg = LEFT(CONCAT('Invalid vector index parameter ''', v_item, ''': parameters are comma-separated key=value pairs'), 512);
			SIGNAL SQLSTATE 'HY000' SET MYSQL_ERRNO = 1105, MESSAGE_TEXT = v_msg;
		END IF;
		SET v_key = LOWER(TRIM(SUBSTRING_INDEX(v_item, '=', 1)));
		SET v_val = TRIM(SUBSTRING(v_item, LOCATE('=', v_item) + 1));
		IF v_key = 'num_parititions' THEN
			SET v_key = 'num_partitions';
		END IF;
		IF LOCATE(CONCAT(',', v_key, ','), v_seen) > 0 THEN
			SET v_msg = LEFT(CONCAT('Vector index parameter ''', v_key, ''' is specified more than once'), 512);
			SIGNAL SQLSTATE 'HY000' SET MYSQL_ERRNO = 1105, MESSAGE_TEXT = v_msg;
		END IF;
		SET v_seen = LEFT(CONCAT(v_seen, v_key, ','), 256);
		CASE v_key
		WHEN 'distance_measure' THEN
			IF UPPER(v_val) NOT IN ('L2_SQUARED', 'COSINE', 'DOT_PRODUCT') THEN
				SET v_msg = LEFT(CONCAT('Variable ''distance_measure'' can''t be set to the value of ''', v_val, ''''), 512);
				SIGNAL SQLSTATE '42000' SET MYSQL_ERRNO = 1231, MESSAGE_TEXT = v_msg;
			END IF;
			SET o_measure = UPPER(v_val), v_measure_src = 'C', v_val = UPPER(v_val);
		WHEN 'index_type' THEN
			IF UPPER(v_val) NOT IN ('BRUTE_FORCE', 'TREE_SQ', 'TREE_AH') THEN
				SET v_msg = LEFT(CONCAT('Variable ''index_type'' can''t be set to the value of ''', v_val, ''''), 512);
				SIGNAL SQLSTATE '42000' SET MYSQL_ERRNO = 1231, MESSAGE_TEXT = v_msg;
			END IF;
			SET o_type = UPPER(v_val), v_type_src = 'C', v_val = UPPER(v_val);
		WHEN 'num_neighbors' THEN
			IF NOT v_val REGEXP '^[0-9]{1,9}$' OR CAST(v_val AS UNSIGNED) < 1 THEN
				SET v_msg = LEFT(CONCAT('Variable ''num_neighbors'' can''t be set to the value of ''', v_val, ''''), 512);
				SIGNAL SQLSTATE '42000' SET MYSQL_ERRNO = 1231, MESSAGE_TEXT = v_msg;
			END IF;
			SET v_neighbors = CAST(v_val AS UNSIGNED), v_neighbors_src = 'C', v_val = CAST(v_neighbors AS CHAR);
		WHEN 'num_partitions' THEN
			IF NOT v_val REGEXP '^[0-9]{1,9}$' OR CAST(v_val AS UNSIGNED) < 1 THEN
				SET v_msg = LEFT(CONCAT('Variable ''num_partitions'' can''t be set to the value of ''', v_val, ''''), 512);
				SIGNAL SQLSTATE '42000' SET MYSQL_ERRNO = 1231, MESSAGE_TEXT = v_msg;
			END IF;
			SET o_parts = CAST(v_val AS UNSIGNED), v_parts_src = 'C', v_val = CAST(o_parts AS CHAR);
		ELSE
			SET v_msg = LEFT(CONCAT('Unknown vector index parameter ''', v_key, ''': distance_measure, num_neighbors, index_type and num_partitions are supported'), 512);
			SIGNAL SQLSTATE 'HY000' SET MYSQL_ERRNO = 1105, MESSAGE_TEXT = v_msg;
		END CASE;
		SET o_norm = LEFT(CONCAT(o_norm, IF(o_norm = '', '', ', '), v_key, '=', v_val), 1024);
	END WHILE;
	IF o_parts IS NOT NULL AND o_type IS NULL THEN
		SIGNAL SQLSTATE 'HY000' SET MYSQL_ERRNO = 1105, MESSAGE_TEXT = 'num_partitions is only allowed when index_type is specified';
	END IF;
	IF o_type IS NULL THEN
		SET o_type = IF(in_n < 10000, 'BRUTE_FORCE', 'TREE_SQ');
	END IF;
	IF o_type = 'BRUTE_FORCE' AND o_parts IS NOT NULL THEN
		SIGNAL SQLSTATE 'HY000' SET MYSQL_ERRNO = 1105, MESSAGE_TEXT = 'num_partitions isn''t applicable to a BRUTE_FORCE index';
	END IF;
	IF o_type <> 'BRUTE_FORCE' AND in_n < 1000 THEN
		SET v_msg = CONCAT('A ', o_type, ' index needs at least 1000 rows with non-NULL embeddings; the table has ', in_n);
		SIGNAL SQLSTATE 'HY000' SET MYSQL_ERRNO = 1105, MESSAGE_TEXT = v_msg;
	END IF;
	IF o_parts IS NOT NULL AND in_n < o_parts * 100 THEN
		SET v_msg = CONCAT('num_partitions ', o_parts, ' needs at least ', o_parts * 100, ' rows with non-NULL embeddings; the table has ', in_n);
		SIGNAL SQLSTATE 'HY000' SET MYSQL_ERRNO = 1105, MESSAGE_TEXT = v_msg;
	END IF;
	IF o_type = 'BRUTE_FORCE' THEN
		SET o_parts = 0;
	ELSEIF o_parts IS NULL THEN
		SET o_parts = GREATEST(1, LEAST(ROUND(SQRT(in_n)), in_n DIV 100));
	END IF;
	SET v_mem = in_n * 4 * in_dim;
	SET v_mem = GREATEST(1, CASE o_type WHEN 'TREE_SQ' THEN CEIL(v_mem / 3) WHEN 'TREE_AH' THEN CEIL(v_mem * 7 / 6) ELSE v_mem END);
	SET o_config = JSON_OBJECT('INDEX_TYPE', JSON_OBJECT('value', o_type, 'source', v_type_src), 'DISTANCE_MEASURE', JSON_OBJECT('value', o_measure, 'source', v_measure_src), 'NUM_NEIGHBORS', JSON_OBJECT('value', v_neighbors, 'source', v_neighbors_src), 'NUM_PARTITIONS', JSON_OBJECT('value', o_parts, 'source', IF(o_type = 'BRUTE_FORCE', 'D', v_parts_src)), 'DIMENSION', JSON_OBJECT('value', in_dim, 'source', 'G'), 'cloudsql_preview', JSON_OBJECT('options', o_norm, 'index_memory', v_mem, 'initial_size', in_n));
END$$
DROP PROCEDURE IF EXISTS mysql.cloudsql_vector_preview_name$$
CREATE DEFINER=`root`@`localhost` PROCEDURE mysql.cloudsql_vector_preview_name(IN in_name VARCHAR(256), IN in_what VARCHAR(16), OUT o_db VARCHAR(64), OUT o_name VARCHAR(64)) SQL SECURITY DEFINER
BEGIN
	DECLARE v_msg VARCHAR(512);
	IF in_name IS NULL OR LOCATE('.', in_name) = 0 THEN
		SET v_msg = LEFT(CONCAT('Incorrect vector ', in_what, ' name ''', COALESCE(in_name, 'NULL'), ''': give it as DB_NAME.', UPPER(in_what), '_NAME'), 512);
		SIGNAL SQLSTATE 'HY000' SET MYSQL_ERRNO = 1105, MESSAGE_TEXT = v_msg;
	END IF;
	SET o_db = TRIM(BOTH '`' FROM TRIM(SUBSTRING_INDEX(in_name, '.', 1)));
	SET o_name = TRIM(BOTH '`' FROM TRIM(SUBSTRING(in_name, LOCATE('.', in_name) + 1)));
	IF o_db = '' OR o_name = '' THEN
		SET v_msg = LEFT(CONCAT('Incorrect vector ', in_what, ' name ''', in_name, ''': give it as DB_NAME.', UPPER(in_what), '_NAME'), 512);
		SIGNAL SQLSTATE 'HY000' SET MYSQL_ERRNO = 1105, MESSAGE_TEXT = v_msg;
	END IF;
END$$
DROP PROCEDURE IF EXISTS mysql.cloudsql_vector_preview_build$$
CREATE DEFINER=`root`@`localhost` PROCEDURE mysql.cloudsql_vector_preview_build(IN v_db VARCHAR(64), IN v_tbl VARCHAR(64), IN v_index VARCHAR(64), IN v_col VARCHAR(64), IN v_len BIGINT, IN in_drop BOOL, IN v_measure VARCHAR(16), IN v_parts BIGINT, IN v_config JSON) SQL SECURITY DEFINER
BEGIN
	SET @cloudsql_vector_q = CONCAT('ALTER TABLE `', REPLACE(v_db, '`', '``'), '`.`', REPLACE(v_tbl, '`', '``'), '` ', IF(in_drop, CONCAT('DROP INDEX `', REPLACE(v_index, '`', '``'), '`, '), ''), 'ADD INDEX `', REPLACE(v_index, '`', '``'), '` (`', REPLACE(v_col, '`', '``'), '`(4)) COMMENT ''cloudsql_vector SCANN ', v_measure, ''', LOCK=SHARED');
	PREPARE cloudsql_vector_stmt FROM @cloudsql_vector_q;
	EXECUTE cloudsql_vector_stmt;
	DEALLOCATE PREPARE cloudsql_vector_stmt;
	SET @cloudsql_vector_q = NULL;
	REPLACE INTO mysql.cloudsql_vector_indexes VALUES (v_db, v_tbl, v_index, v_col, v_len DIV 4, v_measure, v_parts);
	REPLACE INTO mysql.cloudsql_vector_index_configs VALUES (v_db, v_tbl, v_config);
	BEGIN
		DECLARE CONTINUE HANDLER FOR 1146 BEGIN END;
		DELETE FROM mysql.cloudsql_vector_index_ids WHERE db = v_db AND tbl = v_tbl;
	END;
	DO cloudsql_vector_counter('r', CONCAT(v_db, '.', v_tbl), 0);
	DO cloudsql_vector_counter('l', CONCAT(v_db, '.', v_tbl), CAST(JSON_EXTRACT(v_config, '$.cloudsql_preview.index_memory') AS UNSIGNED));
	SET @cloudsql_vector_q = CONCAT('SELECT COUNT(*) INTO @cloudsql_vector_rows FROM `', REPLACE(v_db, '`', '``'), '`.`', REPLACE(v_tbl, '`', '``'), '`');
	PREPARE cloudsql_vector_stmt FROM @cloudsql_vector_q;
	EXECUTE cloudsql_vector_stmt;
	DEALLOCATE PREPARE cloudsql_vector_stmt;
	SET @cloudsql_vector_q = NULL;
	UPDATE mysql.innodb_table_stats SET n_rows = @cloudsql_vector_rows, last_update = NOW() WHERE database_name = v_db AND table_name = v_tbl;
	SET @cloudsql_vector_rows = NULL;
END$$
DROP PROCEDURE IF EXISTS mysql.create_vector_index$$
CREATE DEFINER=`root`@`localhost` PROCEDURE mysql.create_vector_index(IN index_name VARCHAR(64), IN table_name VARCHAR(256), IN column_name VARCHAR(64), IN parameters TEXT) SQL SECURITY DEFINER COMMENT 'Cloud SQL for MySQL vector search (Preview): CALL mysql.create_vector_index(INDEX_NAME, DB_NAME.TABLE_NAME, COLUMN_NAME, PARAMETERS)'
BEGIN
	DECLARE v_db VARCHAR(64);
	DECLARE v_tbl VARCHAR(64);
	DECLARE v_index VARCHAR(64) DEFAULT TRIM(BOTH '`' FROM TRIM(COALESCE(index_name, '')));
	DECLARE v_col VARCHAR(64) DEFAULT TRIM(BOTH '`' FROM TRIM(COALESCE(column_name, '')));
	DECLARE v_len BIGINT;
	DECLARE v_n BIGINT;
	DECLARE v_type VARCHAR(16);
	DECLARE v_measure VARCHAR(16);
	DECLARE v_parts BIGINT;
	DECLARE v_norm VARCHAR(1024);
	DECLARE v_config JSON;
	DECLARE v_now VARCHAR(19) DEFAULT DATE_FORMAT(NOW(), '%Y-%m-%d %H:%i:%s');
	DECLARE v_msg VARCHAR(512);
	IF v_index = '' THEN
		SET v_msg = LEFT(CONCAT('Incorrect index name ''', COALESCE(index_name, 'NULL'), ''''), 512);
		SIGNAL SQLSTATE '42000' SET MYSQL_ERRNO = 1280, MESSAGE_TEXT = v_msg;
	END IF;
	CALL mysql.cloudsql_vector_preview_name(table_name, 'table', v_db, v_tbl);
	IF EXISTS (SELECT 1 FROM mysql.cloudsql_vector_indexes v WHERE v.db = v_db AND v.index_name = v_index AND EXISTS (SELECT 1 FROM information_schema.STATISTICS s WHERE s.TABLE_SCHEMA = v.db AND s.TABLE_NAME = v.tbl AND s.INDEX_NAME = v.index_name)) THEN
		SET v_msg = LEFT(CONCAT('Vector index ''', v_db, '.', v_index, ''' already exists: an index name must be unique within the database'), 512);
		SIGNAL SQLSTATE '42000' SET MYSQL_ERRNO = 1061, MESSAGE_TEXT = v_msg;
	END IF;
	CALL mysql.cloudsql_vector_index_table(v_db, v_tbl, v_col, v_len, v_n);
	CALL mysql.cloudsql_vector_preview_options(parameters, v_n, v_len DIV 4, v_type, v_measure, v_parts, v_norm, v_config);
	SET v_config = JSON_SET(v_config, '$.cloudsql_preview.create_time', v_now, '$.cloudsql_preview.update_time', v_now);
	CALL mysql.cloudsql_vector_preview_build(v_db, v_tbl, v_index, v_col, v_len, FALSE, v_measure, v_parts, v_config);
END$$
DROP PROCEDURE IF EXISTS mysql.cloudsql_vector_preview_find$$
CREATE DEFINER=`root`@`localhost` PROCEDURE mysql.cloudsql_vector_preview_find(IN in_name VARCHAR(256), OUT o_db VARCHAR(64), OUT o_index VARCHAR(64), OUT o_tbl VARCHAR(64), OUT o_col VARCHAR(64), OUT o_dim BIGINT, OUT o_measure VARCHAR(16), OUT o_config JSON) SQL SECURITY DEFINER
BEGIN
	DECLARE v_msg VARCHAR(512);
	CALL mysql.cloudsql_vector_preview_name(in_name, 'index', o_db, o_index);
	SET o_tbl = NULL;
	SELECT v.tbl, v.column_name, v.dimension, v.dist_measure, c.config INTO o_tbl, o_col, o_dim, o_measure, o_config FROM mysql.cloudsql_vector_indexes v LEFT JOIN mysql.cloudsql_vector_index_configs c ON c.db = v.db AND c.tbl = v.tbl WHERE v.db = o_db AND v.index_name = o_index AND EXISTS (SELECT 1 FROM information_schema.STATISTICS s WHERE s.TABLE_SCHEMA = v.db AND s.TABLE_NAME = v.tbl AND s.INDEX_NAME = v.index_name) LIMIT 1;
	IF o_tbl IS NULL THEN
		SET v_msg = LEFT(CONCAT('Vector index ''', o_db, '.', o_index, ''' doesn''t exist'), 512);
		SIGNAL SQLSTATE '42000' SET MYSQL_ERRNO = 1091, MESSAGE_TEXT = v_msg;
	END IF;
END$$
DROP PROCEDURE IF EXISTS mysql.alter_vector_index$$
CREATE DEFINER=`root`@`localhost` PROCEDURE mysql.alter_vector_index(IN index_name VARCHAR(256), IN parameters TEXT) SQL SECURITY DEFINER COMMENT 'Cloud SQL for MySQL vector search (Preview): CALL mysql.alter_vector_index(DB_NAME.INDEX_NAME, PARAMETERS)'
BEGIN
	DECLARE v_db VARCHAR(64);
	DECLARE v_index VARCHAR(64);
	DECLARE v_tbl VARCHAR(64);
	DECLARE v_col VARCHAR(64);
	DECLARE v_dim BIGINT;
	DECLARE v_old_measure VARCHAR(16);
	DECLARE v_old JSON;
	DECLARE v_params TEXT DEFAULT parameters;
	DECLARE v_n BIGINT;
	DECLARE v_type VARCHAR(16);
	DECLARE v_measure VARCHAR(16);
	DECLARE v_parts BIGINT;
	DECLARE v_norm VARCHAR(1024);
	DECLARE v_config JSON;
	CALL mysql.cloudsql_vector_preview_find(index_name, v_db, v_index, v_tbl, v_col, v_dim, v_old_measure, v_old);
	IF v_params IS NULL OR TRIM(v_params) = '' THEN
		SET v_params = COALESCE(JSON_UNQUOTE(JSON_EXTRACT(v_old, '$.cloudsql_preview.options')), CONCAT('distance_measure=', v_old_measure));
	END IF;
	SET @cloudsql_vector_rows = NULL;
	SET @cloudsql_vector_q = CONCAT('SELECT COUNT(*) INTO @cloudsql_vector_rows FROM `', REPLACE(v_db, '`', '``'), '`.`', REPLACE(v_tbl, '`', '``'), '` WHERE `', REPLACE(v_col, '`', '``'), '` IS NOT NULL');
	PREPARE cloudsql_vector_stmt FROM @cloudsql_vector_q;
	EXECUTE cloudsql_vector_stmt;
	DEALLOCATE PREPARE cloudsql_vector_stmt;
	SET @cloudsql_vector_q = NULL;
	SET v_n = @cloudsql_vector_rows;
	SET @cloudsql_vector_rows = NULL;
	CALL mysql.cloudsql_vector_preview_options(v_params, v_n, v_dim, v_type, v_measure, v_parts, v_norm, v_config);
	SET v_config = JSON_SET(v_config, '$.cloudsql_preview.create_time', COALESCE(JSON_UNQUOTE(JSON_EXTRACT(v_old, '$.cloudsql_preview.create_time')), DATE_FORMAT(NOW(), '%Y-%m-%d %H:%i:%s')), '$.cloudsql_preview.update_time', DATE_FORMAT(NOW(), '%Y-%m-%d %H:%i:%s'));
	CALL mysql.cloudsql_vector_preview_build(v_db, v_tbl, v_index, v_col, v_dim * 4, TRUE, v_measure, v_parts, v_config);
END$$
DROP PROCEDURE IF EXISTS mysql.drop_vector_index$$
CREATE DEFINER=`root`@`localhost` PROCEDURE mysql.drop_vector_index(IN index_name VARCHAR(256)) SQL SECURITY DEFINER COMMENT 'Cloud SQL for MySQL vector search (Preview): CALL mysql.drop_vector_index(DB_NAME.INDEX_NAME)'
BEGIN
	DECLARE v_db VARCHAR(64);
	DECLARE v_index VARCHAR(64);
	DECLARE v_tbl VARCHAR(64);
	DECLARE v_col VARCHAR(64);
	DECLARE v_dim BIGINT;
	DECLARE v_measure VARCHAR(16);
	DECLARE v_config JSON;
	CALL mysql.cloudsql_vector_preview_find(index_name, v_db, v_index, v_tbl, v_col, v_dim, v_measure, v_config);
	SET @cloudsql_vector_q = CONCAT('ALTER TABLE `', REPLACE(v_db, '`', '``'), '`.`', REPLACE(v_tbl, '`', '``'), '` DROP INDEX `', REPLACE(v_index, '`', '``'), '`, LOCK=SHARED');
	PREPARE cloudsql_vector_stmt FROM @cloudsql_vector_q;
	EXECUTE cloudsql_vector_stmt;
	DEALLOCATE PREPARE cloudsql_vector_stmt;
	SET @cloudsql_vector_q = NULL;
	DELETE FROM mysql.cloudsql_vector_indexes WHERE db = v_db AND tbl = v_tbl;
	DELETE FROM mysql.cloudsql_vector_index_configs WHERE db = v_db AND tbl = v_tbl;
	BEGIN
		DECLARE CONTINUE HANDLER FOR 1146 BEGIN END;
		DELETE FROM mysql.cloudsql_vector_index_ids WHERE db = v_db AND tbl = v_tbl;
	END;
	DO cloudsql_vector_counter('r', CONCAT(v_db, '.', v_tbl), 0);
END$$
DELIMITER ;
