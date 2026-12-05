package sqladmin

import (
	"net/http"
	"strconv"
	"strings"
)

// Cloud SQL for MySQL's vector search (#2453), as
// docs.cloud.google.com/sql/docs/mysql/enable-vector-search, work-with-vectors,
// search-filter-vector-embeddings and the flags page give it (read
// 2026-12-03): the cloudsql_vector flag ("boolean on | off, default off,
// supported in MySQL 8.0.36 and later"; "static. After you update the
// instance with the flag ... your instance restarts automatically") turns
// on VECTOR(n) USING VARBINARY columns and the vector functions. It is
// Cloud SQL's, never mysqld's: the server runs the image with the vector
// functions (components.WithCloudSQLMySQLVector), and the connector
// rewrites the column type (VectorRewriter).

// VectorFlag is the database flag that turns vector search on.
const VectorFlag = "cloudsql_vector"

// IsVectorFlag reports whether name is cloudsql_vector, which is Cloud
// SQL's and never mysqld's.
func IsVectorFlag(name string) bool { return name == VectorFlag }

// VectorOn reports whether spec is a MySQL server with cloudsql_vector on.
func (s Spec) VectorOn() bool {
	if !s.MySQL() {
		return false
	}
	for _, f := range s.Flags {
		if f.Name == VectorFlag {
			return strings.EqualFold(f.Value, "on")
		}
	}
	return false
}

// mysql8036 reports whether a MySQL version is 8.0.36 or later: MYSQL_8_0
// is 8.0.46 here (components.CloudSQLMySQL80Image).
func mysql8036(v string) bool {
	if v == "MYSQL_8_0" || v == "MYSQL_8_4" || strings.HasPrefix(v, "MYSQL_8_4_") {
		return true
	}
	if minor, ok := strings.CutPrefix(v, "MYSQL_8_0_"); ok {
		n, err := strconv.Atoi(minor)
		return err == nil && n >= 36
	}
	return false
}

// vectorRefusal refuses cloudsql_vector before MySQL 8.0.36, and on
// PostgreSQL and SQL Server, whose flags it is not. Its wording is
// CloudBurrow's: Google documents none (UNVERIFIED, re-read 2026-12-03).
func vectorRefusal(spec Spec) error {
	for _, f := range spec.Flags {
		if f.Name != VectorFlag {
			continue
		}
		if !mysql8036(spec.DatabaseVersion) {
			return Errorf(http.StatusBadRequest, "Invalid request: flag %s is supported only in MySQL 8.0.36 and later, not %s.", f.Name, spec.DatabaseVersion)
		}
	}
	return nil
}

// vectorOn reports whether e, a connector's target, is a MySQL server
// with cloudsql_vector on.
func (s *Server) vectorOn(e Engine) bool {
	if e == nil || !isMySQLEngine(e) {
		return false
	}
	spec, ok := s.specOfInstance(e.Instance())
	return ok && spec.VectorOn()
}
