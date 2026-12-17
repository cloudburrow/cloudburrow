DROP PROCEDURE IF EXISTS mysql.cloudsql_vector_upgrade97;
DELIMITER $$
CREATE DEFINER=`root`@`localhost` PROCEDURE mysql.cloudsql_vector_upgrade97() SQL SECURITY DEFINER
BEGIN
	DECLARE v_done INT DEFAULT 0;
	DECLARE v_db, v_tbl, v_col, v_name VARCHAR(64);
	DECLARE v_len BIGINT;
	DECLARE v_null VARCHAR(3);
	DECLARE v_q TEXT;
	DECLARE c_cols CURSOR FOR SELECT TABLE_SCHEMA, TABLE_NAME, COLUMN_NAME, CHARACTER_OCTET_LENGTH, IS_NULLABLE FROM information_schema.COLUMNS WHERE DATA_TYPE = 'varbinary' AND COLUMN_COMMENT LIKE 'cloudsql\_vector VECTOR(%' AND TABLE_SCHEMA NOT IN ('mysql', 'sys', 'information_schema', 'performance_schema') ORDER BY TABLE_SCHEMA, TABLE_NAME, ORDINAL_POSITION;
	DECLARE CONTINUE HANDLER FOR NOT FOUND SET v_done = 1;
	CREATE TEMPORARY TABLE cloudsql_vector_upgrade97_cols (db VARCHAR(64), tbl VARCHAR(64), col VARCHAR(64), len BIGINT, nullable VARCHAR(3));
	OPEN c_cols;
	cols: LOOP
		FETCH c_cols INTO v_db, v_tbl, v_col, v_len, v_null;
		IF v_done = 1 THEN
			LEAVE cols;
		END IF;
		INSERT INTO cloudsql_vector_upgrade97_cols VALUES (v_db, v_tbl, v_col, v_len, v_null);
	END LOOP;
	CLOSE c_cols;
	BEGIN
		DECLARE v_done2 INT DEFAULT 0;
		DECLARE c_work CURSOR FOR SELECT db, tbl, col, len, nullable FROM cloudsql_vector_upgrade97_cols;
		DECLARE CONTINUE HANDLER FOR NOT FOUND SET v_done2 = 1;
		OPEN c_work;
		work: LOOP
			FETCH c_work INTO v_db, v_tbl, v_col, v_len, v_null;
			IF v_done2 = 1 THEN
				LEAVE work;
			END IF;
			SET v_q = CONCAT('ALTER TABLE `', REPLACE(v_db, '`', '``'), '`.`', REPLACE(v_tbl, '`', '``'), '`');
			SET v_q = CONCAT(v_q, COALESCE((SELECT GROUP_CONCAT(DISTINCT CONCAT(' DROP INDEX `', REPLACE(INDEX_NAME, '`', '``'), '`') SEPARATOR ',') FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = v_db AND TABLE_NAME = v_tbl AND COLUMN_NAME = v_col AND INDEX_COMMENT LIKE 'cloudsql\_vector SCANN %'), ''));
			SET v_q = CONCAT(v_q, IF(v_q LIKE '%DROP INDEX%', ',', ''), COALESCE((SELECT GROUP_CONCAT(CONCAT(' DROP CHECK `', REPLACE(cc.CONSTRAINT_NAME, '`', '``'), '`') SEPARATOR ',') FROM information_schema.CHECK_CONSTRAINTS cc JOIN information_schema.TABLE_CONSTRAINTS tc ON tc.CONSTRAINT_SCHEMA = cc.CONSTRAINT_SCHEMA AND tc.CONSTRAINT_NAME = cc.CONSTRAINT_NAME WHERE tc.TABLE_SCHEMA = v_db AND tc.TABLE_NAME = v_tbl AND tc.CONSTRAINT_TYPE = 'CHECK' AND REPLACE(cc.CHECK_CLAUSE, ' ', '') LIKE CONCAT('%length(`', REPLACE(v_col, '`', '``'), '`)=', v_len, ')%')), ''));
			SET v_q = CONCAT(v_q, IF(v_q LIKE '%DROP %', ',', ''), ' MODIFY `', REPLACE(v_col, '`', '``'), '` VECTOR(', v_len DIV 4, ')', IF(v_null = 'NO', ' NOT NULL', ' NULL'));
			SET @cloudsql_vector_q = v_q;
			PREPARE cloudsql_vector_stmt FROM @cloudsql_vector_q;
			EXECUTE cloudsql_vector_stmt;
			DEALLOCATE PREPARE cloudsql_vector_stmt;
		END LOOP;
		CLOSE c_work;
	END;
	DROP TEMPORARY TABLE cloudsql_vector_upgrade97_cols;
	SET @cloudsql_vector_q = NULL;
END$$
DELIMITER ;
CALL mysql.cloudsql_vector_upgrade97();
DROP PROCEDURE mysql.cloudsql_vector_upgrade97;
