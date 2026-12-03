package sqladmin

import "strings"

// The connectors' DNS-name mode (#2350, round 4): a connector given a
// domain name in place of the connection name (WithDNSResolver in Go)
// reads the instance from the domain's TXT record, PROJECT:REGION:INSTANCE,
// or follows its CNAMEs to an instance's DNS name, then sends the domain
// as its TLS server name (sql/docs/postgres/connect-connectors). On Google
// the endpoint it dials is the instance's own; here one listener serves
// every instance, so it looks the domain up as the connector did, in
// Cloud DNS's zones.

// DomainRecords answers a domain's TXT strings and CNAME target in Cloud
// DNS's zones.
type DomainRecords func(name string) (txt []string, cname string)

// UseDomainRecords sets the lookup of the domains connectors name
// instances by; nil leaves such a name unknown.
func (s *Server) UseDomainRecords(f DomainRecords) {
	if f == nil {
		s.domainRecords.Store(nil)
		return
	}
	s.domainRecords.Store(&f)
}

// domainInstance finds the instance a domain names, following at most 10
// CNAMEs as the connectors do.
func (s *Server) domainInstance(name string) (project, instance string, node int, ok bool) {
	f := s.domainRecords.Load()
	if f == nil {
		return "", "", 0, false
	}
	current := name
	for depth := 0; depth < 10; depth++ {
		if project, instance, node, ok = s.serverNameInstance(current); ok {
			return project, instance, node, true
		}
		txt, cname := (*f)(current)
		for _, t := range txt {
			parts := strings.Split(strings.TrimSpace(t), ":")
			if len(parts) == 3 && parts[0] != "" && parts[2] != "" && s.engine(parts[2]) != nil {
				return parts[0], parts[2], 0, true
			}
		}
		if cname == "" || strings.TrimSuffix(cname, ".") == strings.TrimSuffix(current, ".") {
			return "", "", 0, false
		}
		current = cname
	}
	return "", "", 0, false
}
