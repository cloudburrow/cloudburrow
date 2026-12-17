package sqladmin

import "strings"

// SkipCharsetHandshakeFlag is the flag Cloud SQL lists for every MySQL
// version ("skip_character_set_client_handshake | boolean | on | off |
// default: off", no version note; the flags page, re-read 2026-12-16)
// whose server option mysqld 8.3.0 removed: MySQL 8.4's and 9.7's mysqld
// refuse to start with it (`mysqld --verbose --help` of 8.4 and 9.7.4
// lists no such option), #3047 and #3027.
const SkipCharsetHandshakeFlag = "skip_character_set_client_handshake"

// SkipCharsetHandshakeEmulated reports whether s's server has the flag
// but not the option: a MySQL 8.4 or 9.7 server, where the flag is never
// passed to mysqld and, while it is on, the vector front gives each
// session the server's character sets, as the option did (#3047, #3027).
func (s Spec) SkipCharsetHandshakeEmulated() bool {
	v := s.DatabaseVersion
	return s.MySQL() && (v == "MYSQL_8_4" || strings.HasPrefix(v, "MYSQL_8_4_") || mysql97(v))
}

// SkipCharsetHandshake reports whether s's server ignores the character
// set its clients ask for (the flag on) on a version where it is
// emulated.
func (s Spec) SkipCharsetHandshake() bool {
	if !s.SkipCharsetHandshakeEmulated() {
		return false
	}
	for _, f := range s.Flags {
		if f.Name == SkipCharsetHandshakeFlag {
			return strings.EqualFold(f.Value, "on")
		}
	}
	return false
}
