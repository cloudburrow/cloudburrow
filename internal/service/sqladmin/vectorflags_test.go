package sqladmin

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestVectorFlag2453(t *testing.T) {
	on := []Flag{{Name: VectorFlag, Value: "on"}}
	for _, c := range []struct {
		version string
		ok      bool
	}{{"MYSQL_8_0", true}, {"MYSQL_8_0_36", true}, {"MYSQL_8_0_41", true}, {"MYSQL_8_4", true},
		{"MYSQL_8_0_35", false}, {"MYSQL_8_0_18", false}, {"MYSQL_5_7", false}, {"MYSQL_5_6", false}, {"POSTGRES_16", false}} {
		err := vectorRefusal(Spec{DatabaseVersion: c.version, Flags: on})
		if (err == nil) != c.ok {
			t.Errorf("%s: vectorRefusal = %v", c.version, err)
		}
		if err != nil && (!strings.Contains(err.Error(), "8.0.36") || statusOf(err) != http.StatusBadRequest) {
			t.Errorf("%s: refusal %v", c.version, err)
		}
	}
	if !(Spec{DatabaseVersion: "MYSQL_8_0", Flags: on}).VectorOn() || (Spec{DatabaseVersion: "MYSQL_8_0", Flags: []Flag{{Name: VectorFlag, Value: "off"}}}).VectorOn() ||
		(Spec{DatabaseVersion: "MYSQL_8_0"}).VectorOn() || (Spec{DatabaseVersion: "POSTGRES_16", Flags: on}).VectorOn() {
		t.Error("VectorOn")
	}
	body := func(name, value string) instanceBody {
		var b instanceBody
		if err := json.Unmarshal([]byte(`{"settings":{"databaseFlags":[{"name":"`+name+`","value":"`+value+`"}]}}`), &b); err != nil {
			t.Fatal(err)
		}
		return b
	}
	for _, v := range []string{"on", "OFF"} {
		if err := body(VectorFlag, v).unsupported(); err != nil {
			t.Errorf("cloudsql_vector=%s: %v", v, err)
		}
	}
	if err := body(VectorFlag, "yes").unsupported(); err == nil || statusOf(err) != http.StatusBadRequest {
		t.Errorf("cloudsql_vector=yes: %v", err)
	}
	// Its memory flag is served since #2460 (TestVectorFlags2460).
	if err := body("cloudsql_vector_max_mem_size", "1073741824").unsupported(); err != nil {
		t.Errorf("cloudsql_vector_max_mem_size: %v", err)
	}
}

func TestVectorFlags2460(t *testing.T) {
	for _, c := range []struct {
		name, value string
		flags       []Flag
		ok          bool
	}{
		{"cloudsql_vector_max_mem_size", "1073741824", nil, true},
		{"cloudsql_vector_max_mem_size", "1073741823", nil, false},
		{"cloudsql_vector_max_mem_size", "2147483648", []Flag{{Name: "innodb_buffer_pool_size", Value: "4294967296"}}, true},
		{"cloudsql_vector_max_mem_size", "2147483649", []Flag{{Name: "innodb_buffer_pool_size", Value: "4294967296"}}, false},
		{"cloudsql_vector_max_mem_size", "1GB", nil, false},
		{"cloudsql_vector_iterative_filtering", "on", nil, true},
		{"cloudsql_vector_iterative_filtering", "Off", nil, true},
		{"cloudsql_vector_iterative_filtering", "1", nil, false},
		{"cloudsql_vector_iterative_filtering_max_neighbors", "10", nil, true},
		{"cloudsql_vector_iterative_filtering_max_neighbors", "1000", nil, true},
		{"cloudsql_vector_iterative_filtering_max_neighbors", "9", nil, false},
		{"cloudsql_vector_iterative_filtering_max_neighbors", "1001", nil, false},
	} {
		err := vectorFlagValue(c.name, c.value, c.flags)
		if (err == nil) != c.ok || (err != nil && statusOf(err) != http.StatusBadRequest) {
			t.Errorf("%s=%s: %v", c.name, c.value, err)
		}
	}
	for _, name := range []string{"cloudsql_vector_max_mem_size", "cloudsql_vector_iterative_filtering", "cloudsql_vector_iterative_filtering_max_neighbors"} {
		if !IsVectorFlag(name) {
			t.Errorf("IsVectorFlag(%s) = false", name)
		}
		// Each is MySQL 8.0.36 and later's.
		if err := vectorRefusal(Spec{DatabaseVersion: "MYSQL_5_7", Flags: []Flag{{Name: name, Value: "500"}}}); err == nil || !strings.Contains(err.Error(), "8.0.36") {
			t.Errorf("%s on MYSQL_5_7: %v", name, err)
		}
	}
	if IsVectorFlag("cloudsql_vector_other") {
		t.Error("IsVectorFlag(cloudsql_vector_other)")
	}
}
