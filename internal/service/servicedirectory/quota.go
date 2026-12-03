package servicedirectory

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/quotalimit"
)

// Quotas (#2357 round 4). Google's quotas page
// (https://docs.cloud.google.com/service-directory/quotas, re-read
// 2026-12-02) names five: namespaces per project per region, services per
// namespace, endpoints per service, registration requests per minute per
// region and lookup requests per minute per region. It gives no default
// value for any of them (they are on the console's Quotas page only), so
// none is enforced by default here: each is a Cloud Quotas quota of
// servicedirectory.googleapis.com, and a granted QuotaPreference is the
// project's limit, enforced as Google enforces the value a preference
// sets. Google's quota IDs and metric names are not published; these
// follow Cloud Quotas' documented form (UNVERIFIED, re-read 2026-12-02).
//
// "With an API request, the response is HTTP status 413 Request Entity
// Too Large" (the same page): the JSON API answers a quota's refusal 413,
// with RESOURCE_EXHAUSTED as its status; gRPC, which has no 413, answers
// RESOURCE_EXHAUSTED.

// ServiceName is the API's service name.
const ServiceName = "servicedirectory.googleapis.com"

// The quota IDs.
const (
	QuotaNamespaces   = "NAMESPACES-per-project-region"
	QuotaServices     = "SERVICES-per-namespace"
	QuotaEndpoints    = "ENDPOINTS-per-service"
	QuotaRegistration = "REGISTRATION-REQUESTS-per-minute-per-project-region"
	QuotaLookup       = "LOOKUP-REQUESTS-per-minute-per-project-region"
)

// Unlimited is a quota's value with no preference granted: Google
// publishes no default (Cloud Quotas' -1 is unlimited).
const Unlimited = -1

// QuotaDef is one of the API's quotas, as Cloud Quotas describes it.
type QuotaDef struct {
	ID, Metric, MetricTitle, Title, Unit string
	// Rate is a per-minute quota.
	Rate bool
}

// QuotaDefs are the five quotas Google's page names, with its titles.
var QuotaDefs = []QuotaDef{
	{ID: QuotaNamespaces, Metric: ServiceName + "/namespaces", MetricTitle: "Namespaces", Title: "Namespaces per project per region", Unit: "1/{project}/{region}"},
	{ID: QuotaServices, Metric: ServiceName + "/services", MetricTitle: "Services", Title: "Services per namespace", Unit: "1/{project}/{region}"},
	{ID: QuotaEndpoints, Metric: ServiceName + "/endpoints", MetricTitle: "Endpoints", Title: "Endpoints per service", Unit: "1/{project}/{region}"},
	{ID: QuotaRegistration, Metric: ServiceName + "/registration_requests", MetricTitle: "Registration requests", Title: "Registration requests per minute per region", Unit: "1/min/{project}/{region}", Rate: true},
	{ID: QuotaLookup, Metric: ServiceName + "/lookup_requests", MetricTitle: "Lookup requests", Title: "Lookup requests per minute per region", Unit: "1/min/{project}/{region}", Rate: true},
}

func quotaDef(id string) QuotaDef {
	for _, q := range QuotaDefs {
		if q.ID == id {
			return q
		}
	}
	return QuotaDef{ID: id}
}

// limit is project's value of quota id in region: a granted preference's,
// else Unlimited.
func limit(project, id, region string) int64 {
	return quotalimit.Limit(project, ServiceName, id, map[string]string{"region": region}, Unlimited)
}

// number is project's number when it is given by ID.
func (s *Server) number(project string) string {
	if _, err := strconv.ParseUint(project, 10, 64); err == nil || s.opts.ProjectNumber == nil {
		return project
	}
	return s.opts.ProjectNumber(project)
}

// quotaExceeded is the refusal of a call past quota id's value.
func (s *Server) quotaExceeded(id, project, region string, value int64) error {
	q := quotaDef(id)
	number := s.number(project)
	msg := fmt.Sprintf("Quota exceeded for quota metric '%s' and limit '%s' of service '%s' for consumer 'project_number:%s'.",
		q.MetricTitle, q.Title, ServiceName, number)
	reason := "RESOURCE_EXHAUSTED"
	if q.Rate {
		reason = "RATE_LIMIT_EXCEEDED"
	}
	info, _ := anypb.New(&errdetails.ErrorInfo{Reason: reason, Domain: "googleapis.com", Metadata: map[string]string{
		"service":           ServiceName,
		"consumer":          "projects/" + number,
		"quota_metric":      q.Metric,
		"quota_limit":       q.ID,
		"quota_limit_value": strconv.FormatInt(value, 10),
		"quota_location":    region,
		"quota_unit":        q.Unit,
	}})
	help, _ := anypb.New(&errdetails.Help{Links: []*errdetails.Help_Link{{
		Description: "Request a higher quota limit.",
		Url:         "https://cloud.google.com/docs/quotas/help/request_increase",
	}}})
	return &apierror.Error{Code: codes.ResourceExhausted, Message: msg, Reason: "quotaExceeded", Details: []*anypb.Any{info, help}}
}

// checkCountLocked refuses one more of quota id when count already meets
// the project's value. The caller holds mu; the value is read under it,
// from the Cloud Quotas store, which never calls back here.
func (s *Server) checkCountLocked(id, project, region string, count int) error {
	if v := limit(project, id, region); v >= 0 && int64(count) >= v {
		return s.quotaExceeded(id, project, region, v)
	}
	return nil
}

// namespacesInLocked counts the namespaces of project (by ID or number)
// in region.
func (s *Server) namespacesInLocked(project, region string) int {
	n, num := 0, s.number(project)
	for k := range s.namespaces {
		m := namespaceRE.FindStringSubmatch(k)
		if m != nil && m[2] == region && s.number(m[1]) == num {
			n++
		}
	}
	return n
}

func (s *Server) servicesOfLocked(namespace string) int {
	n := 0
	for k := range s.services {
		if strings.HasPrefix(k, namespace+"/services/") {
			n++
		}
	}
	return n
}

func (s *Server) endpointsCountLocked(service string) int {
	n := 0
	for k := range s.endpoints {
		if strings.HasPrefix(k, service+"/endpoints/") {
			n++
		}
	}
	return n
}

// Usage is a project's usage of an allocation quota in region, for Cloud
// Quotas' check that refuses a decrease below it: the namespaces in the
// region, or the most services of one of its namespaces, or the most
// endpoints of one of its services.
func (s *Server) Usage(project, id, region string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	num := s.number(project)
	in := func(name string) bool {
		m := parentOfRE.FindStringSubmatch(name)
		return m != nil && s.number(m[1]) == num && (region == "" || m[2] == region)
	}
	var most int
	switch id {
	case QuotaNamespaces:
		counts := map[string]int{}
		for k := range s.namespaces {
			if m := parentOfRE.FindStringSubmatch(k); m != nil && in(k) {
				counts[m[2]]++
			}
		}
		for _, c := range counts {
			most = max(most, c)
		}
	case QuotaServices:
		for k := range s.namespaces {
			if in(k) {
				most = max(most, s.servicesOfLocked(k))
			}
		}
	case QuotaEndpoints:
		for k := range s.services {
			if in(k) {
				most = max(most, s.endpointsCountLocked(k))
			}
		}
	}
	return int64(most)
}

var (
	parentOfRE = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)`)
	nameInRE   = regexp.MustCompile(`projects/([^/]+)/locations/([^/]+)`)
)

// rateKey is one project's region's minute of a rate quota.
type rateKey struct{ quota, project, region string }

type rateWindow struct {
	minute time.Time
	used   int64
}

// chargeRate counts one call to rate quota id in project's region, and
// refuses it past the minute's value. The minute is the calendar minute,
// as Google's per-minute quotas refill.
func (s *Server) chargeRate(id, project, region string) error {
	v := limit(project, id, region)
	if v < 0 {
		return nil
	}
	minute := s.now().Truncate(time.Minute)
	k := rateKey{id, s.number(project), region}
	s.rateMu.Lock()
	defer s.rateMu.Unlock()
	if s.rates == nil {
		s.rates = map[rateKey]*rateWindow{}
	}
	w := s.rates[k]
	if w == nil || !w.minute.Equal(minute) {
		w = &rateWindow{minute: minute}
		s.rates[k] = w
	}
	if w.used >= v {
		return s.quotaExceeded(id, project, region, v)
	}
	w.used++
	return nil
}

// ResetRates forgets the minute's counts.
func (s *Server) ResetRates() {
	s.rateMu.Lock()
	defer s.rateMu.Unlock()
	s.rates = nil
}

// rateQuotaOf is the rate quota a method is charged to: every method of
// RegistrationService (v1 and v1beta1) is a registration request,
// LookupService's ResolveService a lookup; Locations none.
func rateQuotaOf(method string) string {
	switch {
	case strings.HasPrefix(method, "/google.cloud.servicedirectory.") && strings.Contains(method, ".RegistrationService/"):
		return QuotaRegistration
	case strings.HasPrefix(method, "/google.cloud.servicedirectory.") && strings.Contains(method, ".LookupService/"):
		return QuotaLookup
	}
	return ""
}

// requestLocation is the project and region a request names: its name,
// parent or resource, or its message's name (an update's).
func requestLocation(req any) (project, region string) {
	m, ok := req.(proto.Message)
	if !ok {
		return "", ""
	}
	r := m.ProtoReflect()
	fields := r.Descriptor().Fields()
	for _, n := range []protoreflect.Name{"name", "parent", "resource"} {
		if f := fields.ByName(n); f != nil && f.Kind() == protoreflect.StringKind {
			if mm := nameInRE.FindStringSubmatch(r.Get(f).String()); mm != nil {
				return mm[1], mm[2]
			}
		}
	}
	for i := 0; i < fields.Len(); i++ {
		f := fields.Get(i)
		if f.Kind() != protoreflect.MessageKind || f.IsList() || f.IsMap() || !r.Has(f) {
			continue
		}
		sub := r.Get(f).Message()
		if nf := sub.Descriptor().Fields().ByName("name"); nf != nil && nf.Kind() == protoreflect.StringKind {
			if mm := nameInRE.FindStringSubmatch(sub.Get(nf).String()); mm != nil {
				return mm[1], mm[2]
			}
		}
	}
	return "", ""
}

// QuotaInterceptor charges each call to its rate quota (gRPC, and the
// JSON API through its transcoder).
func (s *Server) QuotaInterceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	if id := rateQuotaOf(info.FullMethod); id != "" {
		if project, region := requestLocation(req); project != "" {
			if err := s.chargeRate(id, project, region); err != nil {
				return nil, err
			}
		}
	}
	return handler(ctx, req)
}

// quota413 answers the JSON API's quota refusals (429, RESOURCE_EXHAUSTED)
// with the 413 Google's quotas page gives.
type quota413 struct {
	http.ResponseWriter
	hit bool
}

func (w *quota413) WriteHeader(code int) {
	if code == http.StatusTooManyRequests {
		w.hit = true
		w.Header().Del("Content-Length")
		code = http.StatusRequestEntityTooLarge
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *quota413) Write(b []byte) (int, error) {
	if w.hit {
		out := bytes.Replace(b, []byte(`"code":429`), []byte(`"code":413`), 1)
		out = bytes.Replace(out, []byte(`"code": 429`), []byte(`"code": 413`), 1)
		if _, err := w.ResponseWriter.Write(out); err != nil {
			return 0, err
		}
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

func (w *quota413) Unwrap() http.ResponseWriter { return w.ResponseWriter }
