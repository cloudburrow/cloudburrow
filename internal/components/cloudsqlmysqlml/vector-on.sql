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
CREATE OR REPLACE DEFINER=`root`@`localhost` SQL SECURITY DEFINER VIEW mysql.cloudsql_vector_index_list AS SELECT v.index_name AS INDEX_NAME, CONCAT(v.db, '.', v.tbl) AS TABLE_NAME, 'TREE_SQ' AS INDEX_TYPE, v.dimension AS DIMENSION, v.dist_measure AS DIST_MEASURE, 'Ready' AS STATUS, 'INDEX_READY_TO_USE' AS STATE, v.num_leaves AS NUM_LEAVES, v.num_leaves AS NUM_LEAVES_TO_SEARCH, cloudsql_vector_counter('q', CONCAT(v.db, '.', v.tbl), 0) AS QUERIES, cloudsql_vector_counter('m', CONCAT(v.db, '.', v.tbl), 0) AS MUTATIONS, v.num_leaves * v.dimension * 8 AS TREE_MEMORY FROM mysql.cloudsql_vector_indexes v WHERE EXISTS (SELECT 1 FROM information_schema.STATISTICS s WHERE s.TABLE_SCHEMA = v.db AND s.TABLE_NAME = v.tbl AND s.INDEX_NAME = v.index_name);
CREATE OR REPLACE DEFINER=`root`@`localhost` SQL SECURITY DEFINER VIEW mysql.cloudsql_innodb_vector_indexes AS SELECT * FROM mysql.cloudsql_vector_index_list WHERE cloudsql_vector_counter('l', TABLE_NAME, 0) = 1;
DO cloudsql_vector_counter('x', '', @@CLOUDSQL_VECTOR_MAX_MEM_SIZE@@);
CREATE OR REPLACE DEFINER=`root`@`localhost` SQL SECURITY DEFINER VIEW mysql.cloudsql_innodb_all_vector_indexes AS SELECT ii.INDEX_ID AS id, it.TABLE_ID AS table_id, CAST(0 AS UNSIGNED) AS sub_table_id, 'INDEX_READY_TO_USE' AS state, 0 AS corrupted, COALESCE(c.config, JSON_OBJECT('INDEX_TYPE', JSON_OBJECT('value', 'TREE_SQ', 'source', 'D'), 'QUANTIZER', JSON_OBJECT('value', 'SQ8', 'source', 'D'), 'DISTANCE_MEASURE', JSON_OBJECT('value', v.dist_measure, 'source', 'C'), 'NUM_LEAVES', JSON_OBJECT('value', v.num_leaves, 'source', 'G'), 'NUM_LEAVES_TO_SEARCH', JSON_OBJECT('value', v.num_leaves, 'source', 'G'), 'DIMENSION', JSON_OBJECT('value', v.dimension, 'source', 'G'))) AS config FROM mysql.cloudsql_vector_indexes v JOIN information_schema.INNODB_TABLES it ON it.NAME = CONCAT(v.db, '/', v.tbl) JOIN information_schema.INNODB_INDEXES ii ON ii.TABLE_ID = it.TABLE_ID AND ii.NAME = v.index_name LEFT JOIN mysql.cloudsql_vector_index_configs c ON c.db = v.db AND c.tbl = v.tbl;
CREATE OR REPLACE DEFINER=`root`@`localhost` SQL SECURITY DEFINER VIEW mysql.cloudsql_innodb_vector_indexes_memory AS SELECT 'ENABLED' AS STATE, CAST(@@CLOUDSQL_VECTOR_MAX_MEM_SIZE@@ AS UNSIGNED) AS TOTAL_MEMORY, CAST(COALESCE(SUM(TREE_MEMORY), 0) AS UNSIGNED) AS INDEX_MEMORY, CAST(0 AS UNSIGNED) AS TRAINING_MEMORY, COUNT(*) AS LOADED_INDEX FROM mysql.cloudsql_innodb_vector_indexes;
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
	DECLARE v_leaves_src CHAR(1) DEFAULT IF(in_leaves IS NULL, 'G', 'C');
	IF v_db IS NULL THEN
		SIGNAL SQLSTATE '3D000' SET MYSQL_ERRNO = 1046, MESSAGE_TEXT = 'No database selected';
	END IF;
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
DELIMITER ;
