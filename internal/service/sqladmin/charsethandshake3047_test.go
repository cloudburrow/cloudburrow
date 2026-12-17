package sqladmin

import "testing"

// TestSkipCharsetHandshake3047: the flag is emulated on MySQL 8.4 alone
// (mysqld 8.3.0 removed the option); 8.0's mysqld takes it itself.
func TestSkipCharsetHandshake3047(t *testing.T) {
	on := []Flag{{Name: SkipCharsetHandshakeFlag, Value: "on"}}
	for _, c := range []struct {
		v              string
		flags          []Flag
		emulated, skip bool
	}{
		{"MYSQL_8_4", on, true, true},
		{"MYSQL_8_4", []Flag{{Name: SkipCharsetHandshakeFlag, Value: "ON"}}, true, true},
		{"MYSQL_8_4", []Flag{{Name: SkipCharsetHandshakeFlag, Value: "off"}}, true, false},
		{"MYSQL_8_4", nil, true, false},
		{"MYSQL_8_0", on, false, false},
		{"MYSQL_8_0_41", on, false, false},
		{"MYSQL_5_7", on, false, false},
		{"POSTGRES_16", on, false, false},
	} {
		s := Spec{DatabaseVersion: c.v, Flags: c.flags}
		if s.SkipCharsetHandshakeEmulated() != c.emulated || s.SkipCharsetHandshake() != c.skip {
			t.Errorf("%s %v: emulated %v, on %v; want %v, %v", c.v, c.flags, s.SkipCharsetHandshakeEmulated(), s.SkipCharsetHandshake(), c.emulated, c.skip)
		}
	}
}
