package sqladmin

import (
	"math"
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

// IsVectorFlag reports whether name is cloudsql_vector or one of the
// other cloudsql_vector_* flags (#2460), which are Cloud SQL's and never
// mysqld's.
func IsVectorFlag(name string) bool {
	return name == VectorFlag || vectorIntFlags[name] != nil || name == vectorIterative
}

// The other cloudsql_vector_* flags, as the flags page gives them (read
// 2026-12-03): cloudsql_vector_max_mem_size "integer
// 1073741824...innodb_buffer_pool_size/2", default 1073741824;
// cloudsql_vector_iterative_filtering "boolean on | off", default off;
// cloudsql_vector_iterative_filtering_max_neighbors "integer 10...1000",
// default 500; each "supported in MySQL 8.0.36 and later". The two
// iterative-filtering flags are the global values of the session
// variables of those names (#2464), which the vector library's daemon
// plugin declares (components.WithCloudSQLMySQLVectorIterative). An index
// is searched exactly, every leaf, so no index memory is held and a
// filtered search returns every matching row up to its LIMIT, which
// iterative filtering approaches (UNVERIFIED, re-read 2026-12-05, that
// Cloud SQL's results are the same).
const vectorIterative = "cloudsql_vector_iterative_filtering"

var vectorIntFlags = map[string]*[2]int64{
	"cloudsql_vector_max_mem_size":                      {1073741824, 0},
	"cloudsql_vector_iterative_filtering_max_neighbors": {10, 1000},
}

// vectorFlagValue checks a cloudsql_vector_* flag's value; flags are the
// instance's other flags, whose innodb_buffer_pool_size, when set, bounds
// cloudsql_vector_max_mem_size at half of it.
func vectorFlagValue(name, value string, flags []Flag) error {
	r := vectorIntFlags[name]
	if r == nil {
		if v := strings.ToLower(value); v != "on" && v != "off" {
			return Errorf(http.StatusBadRequest, "Invalid request: Invalid flag value %q for flag %s: it must be on or off.", value, name)
		}
		return nil
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return Errorf(http.StatusBadRequest, "Invalid request: Invalid flag value %q for flag %s: it must be an integer.", value, name)
	}
	lo, hi := r[0], r[1]
	if name == "cloudsql_vector_max_mem_size" {
		for _, f := range flags {
			if f.Name == "innodb_buffer_pool_size" {
				if bp, err := strconv.ParseInt(f.Value, 10, 64); err == nil {
					hi = bp / 2
				}
			}
		}
		if hi == 0 {
			hi = math.MaxInt64
		}
	}
	if n < lo || n > hi {
		return Errorf(http.StatusBadRequest, "Invalid request: Invalid flag value %q for flag %s: it must be between %d and %d.", value, name, lo, hi)
	}
	return nil
}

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

// VectorMaxMemSize is the instance's cloudsql_vector_max_mem_size, or
// its default, 1073741824 (the flags page, read 2026-12-03):
// information_schema.innodb_vector_indexes_memory's TOTAL_MEMORY (#2463).
func (s Spec) VectorMaxMemSize() int64 {
	for _, f := range s.Flags {
		if f.Name == "cloudsql_vector_max_mem_size" {
			if n, err := strconv.ParseInt(f.Value, 10, 64); err == nil && n > 0 {
				return n
			}
		}
	}
	return 1073741824
}

// VectorIterative is the instance's cloudsql_vector_iterative_filtering
// and cloudsql_vector_iterative_filtering_max_neighbors flags (#2464): on,
// and the maximum, or 0 when the flag is not set (the default, 500).
func (s Spec) VectorIterative() (on bool, maxNeighbors int64) {
	for _, f := range s.Flags {
		switch f.Name {
		case vectorIterative:
			on = strings.EqualFold(f.Value, "on")
		case vectorIterative + "_max_neighbors":
			if n, err := strconv.ParseInt(f.Value, 10, 64); err == nil && n > 0 {
				maxNeighbors = n
			}
		}
	}
	return on, maxNeighbors
}

// mysql8036 reports whether a MySQL version is 8.0.36 or later: MYSQL_8_0
// is 8.0.46 here (components.CloudSQLMySQL80Image), and MYSQL_9_7 (#2829)
// is later.
func mysql8036(v string) bool {
	if v == "MYSQL_8_0" || v == "MYSQL_8_4" || strings.HasPrefix(v, "MYSQL_8_4_") || mysql97(v) {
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
		if !IsVectorFlag(f.Name) {
			continue
		}
		if !mysql8036(spec.DatabaseVersion) {
			return Errorf(http.StatusBadRequest, "Invalid request: flag %s is supported only in MySQL 8.0.36 and later, not %s.", f.Name, spec.DatabaseVersion)
		}
		if mysql97(spec.DatabaseVersion) {
			return unimplemented("flag "+f.Name+" on "+spec.DatabaseVersion, mysql97VectorWhy)
		}
	}
	return nil
}

// mysql97 is whether v is MySQL 9.7 (#2829).
func mysql97(v string) bool { return v == "MYSQL_9_7" || strings.HasPrefix(v, "MYSQL_9_7_") }

// mysql97VectorWhy is why MySQL 9.7's vector search and Vertex AI
// integration are 501 (#3027): Cloud SQL for MySQL 9.7 stores embeddings
// in MySQL's own VECTOR type, whose built-in functions the 8.0 and 8.4
// builds' vector functions would collide with, and that build is not made.
const mysql97VectorWhy = "MySQL 9.7's vector search (the community VECTOR type) and Vertex AI integration are not built yet (#3027); " +
	"MYSQL_8_0 and MYSQL_8_4 have both"
