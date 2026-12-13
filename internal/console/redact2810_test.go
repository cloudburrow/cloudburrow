package console

import (
	"math/rand/v2"
	"strings"
	"testing"
)

// redactAll is Redact with every pattern run on every message, as it was
// before its words (#2810).
func redactAll(message string) string {
	out := message
	for _, re := range credentialPatterns {
		out = re.ReplaceAllStringFunc(out, func(match string) string {
			if i := strings.IndexAny(match, ":="); i >= 0 && !strings.HasPrefix(match, "ya29.") &&
				!strings.HasPrefix(match, "cbl_") && !strings.HasPrefix(match, "eyJ") &&
				!strings.HasPrefix(match, "-----BEGIN") {
				if strings.HasSuffix(match, `"`) && strings.Count(match[i:], `"`) >= 2 {
					return match[:i+1] + ` "[REDACTED]"`
				}
				return match[:i+1] + " [REDACTED]"
			}
			return "[REDACTED]"
		})
	}
	return out
}

// TestRedactWordsAreExact2810: Redact, which runs a pattern only on a
// message holding one of its words, redacts every message as running every
// pattern does: random messages built from the patterns' pieces, in any
// case, and with letters (?i) folds from outside ASCII.
func TestRedactWordsAreExact2810(t *testing.T) {
	if len(credentialKeys) != len(credentialPatterns) || len(credentialFolds) != len(credentialPatterns) {
		t.Fatalf("%d patterns, %d word lists, %d folds", len(credentialPatterns), len(credentialKeys), len(credentialFolds))
	}
	pieces := []string{"ya29.", "YA29.", "cbl_", "CBL_", "Authorization", "authorization: ", "Bearer ", "bearer", "api_key", "API-KEY",
		"apikey=", "password", "PASSWORD=", "ſecret: ", "secret", "Token", "tokens\"", "credential", "credentials': ", ": ", "=", "\"",
		"'", " ", "\n", "abcdefgh1234", "x.y.z", "eyJabcdefghijk", ".abcdefghijk.", "eyj", "-----BEGIN RSA PRIVATE KEY-----", "MIIEow",
		"-----END RSA PRIVATE KEY-----", "-----begin private key-----", "INSERT INTO spatial_ref_sys VALUES (2000, 'EPSG');", "K", "é"}
	r := rand.New(rand.NewPCG(2810, 1))
	for i := 0; i < 50000; i++ {
		var b strings.Builder
		for n := r.IntN(12); n >= 0; n-- {
			b.WriteString(pieces[r.IntN(len(pieces))])
		}
		m := b.String()
		if got, want := Redact(m), redactAll(m); got != want {
			t.Fatalf("Redact(%q) = %q, want %q", m, got, want)
		}
	}
	for _, m := range []string{"password=hunter2", "Authorization: Bearer abcdefghijkl", "ſecret=x", "plain text, no secrets here"} {
		if got, want := Redact(m), redactAll(m); got != want {
			t.Errorf("Redact(%q) = %q, want %q", m, got, want)
		}
	}
}

// TestRecorderRedactsTheKeptPart2810: a long message is cut before it is
// redacted, but a credential that starts in the part kept, and runs past
// it, is still redacted.
func TestRecorderRedactsTheKeptPart2810(t *testing.T) {
	r := NewRecorder(10, nil)
	key := "-----BEGIN RSA PRIVATE KEY-----\n" + strings.Repeat("MIIEowIBAAKCAQEA", 300) + "\n-----END RSA PRIVATE KEY-----"
	msg := strings.Repeat("a", MaxMessageBytes-100) + " " + key + strings.Repeat(" more", 100000)
	e := r.Log(Entry{Message: msg})
	if strings.Contains(e.Message, "MIIE") || !strings.Contains(e.Message, "[REDACTED]") || !strings.HasSuffix(e.Message, "[truncated]") {
		t.Errorf("kept %q", e.Message[MaxMessageBytes-120:])
	}
	tok := strings.Repeat("b", MaxMessageBytes-20) + " password=" + strings.Repeat("s", 5000) + strings.Repeat(" x", 50000)
	if e := r.Log(Entry{Message: tok}); strings.Contains(e.Message, "sss") {
		t.Errorf("a password across the cut was kept: %q", e.Message[MaxMessageBytes-40:])
	}
}

// BenchmarkRedactPlan2810 is Redact on an auto_explain plan's text, which
// holds none of the credentials' words.
func BenchmarkRedactPlan2810(b *testing.B) {
	s := "duration: 0.050 ms  plan:\nQuery Text: " + strings.Repeat("INSERT INTO spatial_ref_sys VALUES (2000, 'EPSG', 2000, '+proj=longlat +ellps=WGS84');\n", 3000)
	b.SetBytes(int64(len(s)))
	for i := 0; i < b.N; i++ {
		_ = Redact(s)
	}
}

// TestCredentialHitsMatchContains2810: credentialHits, one pass over a
// message's pairs of bytes, finds the patterns whose words
// strings.Contains finds in the message (lowered for a folding pattern),
// and a message's first byte outside ASCII, for random messages of the
// words' pieces in any case, cut anywhere.
func TestCredentialHitsMatchContains2810(t *testing.T) {
	var pieces []string
	for _, words := range credentialKeys {
		for _, w := range words {
			pieces = append(pieces, w, strings.ToUpper(w), w[:len(w)-1], w[1:], strings.ToUpper(w[:1])+w[1:])
		}
	}
	pieces = append(pieces, "a", "p", "-", "--", " ", "é", "ſ", "x", "e", "y")
	r := rand.New(rand.NewPCG(2810, 3))
	for i := 0; i < 100000; i++ {
		var b strings.Builder
		for n := r.IntN(6); n >= 0; n-- {
			b.WriteString(pieces[r.IntN(len(pieces))])
		}
		m := b.String()
		hits, ascii := credentialHits(m)
		wantASCII := true
		for k := 0; k < len(m); k++ {
			wantASCII = wantASCII && m[k] < 0x80
		}
		if ascii != wantASCII {
			t.Fatalf("%q: ascii %v", m, ascii)
		}
		if !ascii {
			continue
		}
		lower := strings.ToLower(m)
		for k, words := range credentialKeys {
			in := m
			if credentialFolds[k] {
				in = lower
			}
			want := false
			for _, w := range words {
				want = want || strings.Contains(in, w)
			}
			if got := hits&(1<<k) != 0; got != want {
				t.Fatalf("%q: pattern %d hit %v, want %v", m, k, got, want)
			}
		}
	}
}
