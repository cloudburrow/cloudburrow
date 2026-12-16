package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// TestCloudSQLConsoleMySQL97_2829: the console's create page offers MySQL
// 9.7 among the served MySQL versions, and creates a MYSQL_9_7 instance.
func TestCloudSQLConsoleMySQL97_2829(t *testing.T) {
	var body string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"name":"op","status":"DONE"}`)
	}))
	defer ts.Close()
	p := cloudSQLInstancesProvider{endpoint: strings.TrimPrefix(ts.URL, "http://"), versions: sqladmin.EngineVersions("MYSQL")}
	_, fields := p.CreateForm()
	for _, f := range fields {
		if f.Name == "mysqlVersion" && strings.Join(orderedLabels(f), ",") != "MySQL 8.0,MySQL 8.4,MySQL 9.7" {
			t.Errorf("MySQL versions %v", orderedLabels(f))
		}
	}
	if _, err := p.Create(context.Background(), "proj", map[string]string{"engine": "MySQL", "mysqlVersion": "MYSQL_9_7", "name": "nine",
		"edition": "ENTERPRISE_PLUS", "preset": "Development", "noPassword": "true"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `"databaseVersion":"MYSQL_9_7"`) || !strings.Contains(body, `"edition":"ENTERPRISE_PLUS"`) {
		t.Errorf("instances.insert body %s", body)
	}
}

// TestMySQL97Accounts2829: an upgrade's dump loaded into MySQL 9.7, which
// has no mysql_native_password plugin, creates each such account with
// caching_sha2_password and gives it back its plugin and hash in
// mysql.user, so it stays and cannot sign in; other statements pass as
// they are, and the privileges are flushed at the end.
func TestMySQL97Accounts2829(t *testing.T) {
	dump := "CREATE USER `app`@`%` IDENTIFIED WITH 'mysql_native_password' AS '*6BB4837EB74329105EE4568DDA7DC67ED2CA2AD9' REQUIRE NONE " +
		"PASSWORD EXPIRE DEFAULT ACCOUNT UNLOCK PASSWORD HISTORY DEFAULT PASSWORD REUSE INTERVAL DEFAULT PASSWORD REQUIRE CURRENT DEFAULT;\n" +
		"GRANT USAGE ON *.* TO `app`@`%`;\n" +
		"CREATE USER `o'``k`@`10.0.0.%` IDENTIFIED WITH 'mysql_native_password' REQUIRE NONE;\n" +
		"CREATE USER `new`@`%` IDENTIFIED WITH 'caching_sha2_password' AS 0x2441243030352455 REQUIRE NONE;\n" +
		"INSERT INTO `t` VALUES ('CREATE USER `x`@`%` IDENTIFIED WITH ''mysql_native_password''');\n" +
		"-- no newline at the end"
	r := mysql97Accounts(strings.NewReader(dump))
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	want := "CREATE USER `app`@`%` IDENTIFIED WITH 'caching_sha2_password' REQUIRE NONE PASSWORD EXPIRE DEFAULT ACCOUNT UNLOCK PASSWORD HISTORY " +
		"DEFAULT PASSWORD REUSE INTERVAL DEFAULT PASSWORD REQUIRE CURRENT DEFAULT;\n" +
		"UPDATE mysql.user SET plugin = 'mysql_native_password', authentication_string = '*6BB4837EB74329105EE4568DDA7DC67ED2CA2AD9' " +
		"WHERE User = 'app' AND Host = '%';\n" +
		"GRANT USAGE ON *.* TO `app`@`%`;\n" +
		"CREATE USER `o'``k`@`10.0.0.%` IDENTIFIED WITH 'caching_sha2_password' REQUIRE NONE;\n" +
		"UPDATE mysql.user SET plugin = 'mysql_native_password', authentication_string = '' WHERE User = 'o''`k' AND Host = '10.0.0.%';\n" +
		"CREATE USER `new`@`%` IDENTIFIED WITH 'caching_sha2_password' AS 0x2441243030352455 REQUIRE NONE;\n" +
		"INSERT INTO `t` VALUES ('CREATE USER `x`@`%` IDENTIFIED WITH ''mysql_native_password''');\n" +
		"-- no newline at the end\nFLUSH PRIVILEGES;\n"
	if string(b) != want {
		t.Errorf("got\n%s\nwant\n%s", b, want)
	}
}
