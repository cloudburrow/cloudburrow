package sqladmin

import (
	"strings"
	"testing"
)

// TestDomainInstance (#2350, round 4): the connector listener finds the
// instance a connector names by a domain, through its TXT record or a
// CNAME to the instance's DNS name, as the connectors' DNS-name mode does.
func TestDomainInstance(t *testing.T) {
	s := &Server{engines: []Engine{newFake()}}
	records := map[string]struct {
		txt   []string
		cname string
	}{
		"db.example.com":    {txt: []string{"my-proj:us-central1:pg"}},
		"alias.example.com": {cname: "hop.example.com."},
		"hop.example.com":   {cname: dnsName("my-proj", "pg") + "."},
		"gone.example.com":  {txt: []string{"my-proj:us-central1:nope"}},
		"loop.example.com":  {cname: "loop.example.com."},
	}
	if _, _, _, ok := s.domainInstance("db.example.com"); ok {
		t.Error("a domain with no lookup set")
	}
	s.UseDomainRecords(func(name string) ([]string, string) {
		r := records[strings.TrimSuffix(name, ".")]
		return r.txt, r.cname
	})
	for _, name := range []string{"db.example.com", "alias.example.com"} {
		if p, i, _, ok := s.domainInstance(name); !ok || p != "my-proj" || i != "pg" {
			t.Errorf("%s: %q %q %v", name, p, i, ok)
		}
	}
	for _, name := range []string{"gone.example.com", "loop.example.com", "none.example.com"} {
		if _, _, _, ok := s.domainInstance(name); ok {
			t.Errorf("%s names an instance", name)
		}
	}
}
