package mysqlvector

// myPacket frames body as one MySQL packet of sequence number seq.
func myPacket(seq byte, body []byte) []byte {
	n := len(body)
	return append([]byte{byte(n), byte(n >> 8), byte(n >> 16), seq}, body...)
}
