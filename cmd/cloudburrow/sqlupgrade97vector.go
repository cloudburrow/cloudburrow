package main

import _ "embed"

// mysql97VectorUpgradeSQL ends the load of an upgrade to MySQL 9.7
// (#3027): "As part of the upgrade to MySQL 9.7, all vector data is
// migrated to the community MySQL format instead of the VARBINARY format
// used by Cloud SQL for MySQL 8.4 and earlier databases"
// (upgrade-major-db-version-inplace, re-read 2026-12-16). Each 8.0/8.4
// vector embedding column (VARBINARY(4n) with its COMMENT 'cloudsql_vector
// VECTOR(n) USING VARBINARY' and its CHECK, vectorrewrite.go) becomes
// VECTOR(n), keeping its rows, without the COMMENT and CHECK ("no longer
// used to identify vector embedding columns", vector-search); its vector
// index, a prefix of the column mysqld 9.7 takes in no key, is dropped
// with the index's MUTATIONS triggers (mysql97VectorTriggersSQL; the old
// server's mysql schema, its
// vector index metadata among it, is not carried, as a logical upgrade
// keeps none of it), so the user makes it again on 9.7. A failure fails
// the load, and the upgrade starts the old version again.
// UNVERIFIED (re-read 2026-12-16): that Cloud SQL drops the vector
// indexes; Google's page names the data's migration only.
//
//go:embed sqlupgrade97vector.sql
var mysql97VectorUpgradeSQL string

// mysql97VectorTriggersSQL lists, as DROP TRIGGER statements, the 8.0/8.4
// vector indexes' MUTATIONS triggers the dump carried, which the upgrade
// pipes into a second mysql client: DROP TRIGGER is not taken in a
// prepared statement (MySQL's 1295), so a stored procedure cannot drop
// them.
const mysql97VectorTriggersSQL = "SELECT CONCAT('DROP TRIGGER `', REPLACE(TRIGGER_SCHEMA, '`', '``'), '`.`', REPLACE(TRIGGER_NAME, '`', '``'), '`;') " +
	"FROM information_schema.TRIGGERS WHERE TRIGGER_NAME LIKE 'cloudsql\\_vector\\_mutations\\_%';\n"
