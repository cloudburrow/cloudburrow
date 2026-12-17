package mysqlvector

import "io"

// skipHandshakeSQL is what MySQL's server does for a client when it runs
// with --skip-character-set-client-handshake (#3047): it ignores the
// character set the client asks for and gives the session the global
// character_set_client, collation_connection and character_set_results
// (sql/auth/sql_authentication.cc's thd_init_client_charset, MySQL 8.0).
// mysqld 8.3 and later have no such option, and Cloud SQL lists the flag
// for every MySQL version (the flags page, re-read 2026-12-16), so on 8.4
// and 9.7 (#3027) the front gives each session those values once the
// server has signed it in, and again after each COM_CHANGE_USER, whose
// character set mysqld would ignore the same way.
const skipHandshakeSQL = "SET SESSION character_set_client = @@GLOBAL.character_set_client, " +
	"collation_connection = @@GLOBAL.collation_connection, character_set_results = @@GLOBAL.character_set_results"

// skipHandshakeCommand is skipHandshakeSQL's COM_QUERY body: with
// CLIENT_QUERY_ATTRIBUTES, no attributes (parameter_count and
// parameter_set_count 0).
func skipHandshakeCommand(caps uint32) []byte {
	b := []byte{myComQuery}
	if caps&myQueryAttributes != 0 {
		b = append(b, 0, 1)
	}
	return append(b, skipHandshakeSQL...)
}

// readRawPacket reads one packet (its frames, headers included) from r.
func readRawPacket(r io.Reader) ([]byte, error) {
	var out []byte
	for {
		var h [4]byte
		if _, err := io.ReadFull(r, h[:]); err != nil {
			return nil, err
		}
		n := int(h[0]) | int(h[1])<<8 | int(h[2])<<16
		buf := make([]byte, 4+n)
		copy(buf, h[:])
		if _, err := io.ReadFull(r, buf[4:]); err != nil {
			return nil, err
		}
		out = append(out, buf...)
		if n < myMaxPayload {
			return out, nil
		}
	}
}

// skipHandshake sends skipHandshakeSQL to the server on up and reads its
// answer from r: nil for its OK, the server's error message otherwise.
func skipHandshake(up io.Writer, r io.Reader, caps uint32) error {
	if _, err := up.Write(myPacket(0, skipHandshakeCommand(caps))); err != nil {
		return err
	}
	p, err := readRawPacket(r)
	if err != nil {
		return err
	}
	if len(p) > 4 && p[4] == 0xff {
		msg := ""
		if len(p) > 13 {
			msg = string(p[13:])
		}
		return &VectorError{Code: uint16(p[5]) | uint16(p[6])<<8, Message: "skip_character_set_client_handshake: " + msg}
	}
	return nil
}
