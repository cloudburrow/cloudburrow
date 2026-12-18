package ratequota

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/quotalimit"
	"github.com/cloudburrow/cloudburrow/internal/sched"
)

// TestChargeRefillsEachMinute: the minute is Google's rolling window
// (#3220), so the quota refills a minute after the first call, not at the
// clock's next whole minute.
func TestChargeRefillsEachMinute(t *testing.T) {
	clock := sched.NewFakeClock(time.Date(2026, 11, 20, 10, 0, 59, 0, time.UTC))
	l := New()
	l.Clock = clock
	l.Register(Metric{Service: "x.googleapis.com", Name: "x.googleapis.com/read_requests", Title: "Read requests",
		Limit: "ReadRequestsPerMinutePerProject", LimitTitle: "Read requests per minute per project", Default: 1})
	if err := l.Set("x.googleapis.com/read_requests", "lowered", 0); err != nil {
		t.Fatal(err)
	}
	if err := l.Charge("x.googleapis.com/read_requests", "p"); err != nil {
		t.Fatal(err)
	}
	err := l.Charge("x.googleapis.com/read_requests", "p")
	st := status.Convert(err)
	if st.Code() != codes.ResourceExhausted {
		t.Fatalf("second call = %v", err)
	}
	var info *errdetails.ErrorInfo
	for _, d := range st.Details() {
		if i, ok := d.(*errdetails.ErrorInfo); ok {
			info = i
		}
	}
	if info == nil || info.GetReason() != Reason || info.GetMetadata()["quota_metric"] != "x.googleapis.com/read_requests" || info.GetMetadata()["quota_limit_value"] != "1" {
		t.Errorf("ErrorInfo = %v", info)
	}
	if err := l.Charge("x.googleapis.com/read_requests", "lowered"); status.Code(err) != codes.ResourceExhausted {
		t.Errorf("a project lowered to 0 = %v", err)
	}
	clock.Advance(time.Second)
	if err := l.Charge("x.googleapis.com/read_requests", "p"); status.Code(err) != codes.ResourceExhausted {
		t.Errorf("at the clock's next whole minute, a second after the first call = %v; want RESOURCE_EXHAUSTED", err)
	}
	clock.Advance(59*time.Second - time.Nanosecond)
	if err := l.Charge("x.googleapis.com/read_requests", "p"); status.Code(err) != codes.ResourceExhausted {
		t.Errorf("just under a minute after the first call = %v; want RESOURCE_EXHAUSTED", err)
	}
	clock.Advance(time.Nanosecond)
	if err := l.Charge("x.googleapis.com/read_requests", "p"); err != nil {
		t.Errorf("a minute after the first call = %v", err)
	}
	l.Clear("", "lowered")
	if err := l.Charge("x.googleapis.com/read_requests", "lowered"); err != nil {
		t.Errorf("after Clear = %v", err)
	}
	if err := l.Set("nope", "", 1); err == nil {
		t.Error("an unknown metric was set")
	}
}

// fixedSource grants one quota a value in one project.
type fixedSource struct {
	project, service, quotaID string
	value                     int64
}

func (f fixedSource) Value(project, service, quotaID string, _ map[string]string) (int64, bool) {
	if project == f.project && service == f.service && quotaID == f.quotaID {
		return f.value, true
	}
	return 0, false
}

// TestPreferenceIsTheLimit (#2090): a granted Cloud Quotas preference is
// the project's limit, over the configured one, and is read at each call,
// so a change applies to the next one; other projects keep theirs.
func TestPreferenceIsTheLimit(t *testing.T) {
	l := New()
	l.Clock = sched.NewFakeClock(time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC))
	m := Metric{Service: "s.googleapis.com", Name: "s.googleapis.com/read_requests", Title: "Read requests",
		Limit: "ReadRequestsPerMinutePerProject", LimitTitle: "Read requests per minute per project", Default: 100}
	l.Register(m)
	if m.QuotaID() != "ReadRequestsPerMinutePerProject" {
		t.Fatalf("QuotaID = %q", m.QuotaID())
	}
	if err := l.Set(m.Name, "", 50); err != nil {
		t.Fatal(err)
	}
	quotalimit.Use(fixedSource{"p", m.Service, m.QuotaID(), 1})
	t.Cleanup(func() { quotalimit.Use(nil) })
	if err := l.Charge(m.Name, "p"); err != nil {
		t.Fatal(err)
	}
	err := l.Charge(m.Name, "p")
	if err == nil || !strings.Contains(err.Error(), "Quota exceeded") {
		t.Fatalf("second call = %v; want the refusal at the preference's 1", err)
	}
	if v, _ := l.Configured(m.Name, "p"); v != 50 {
		t.Errorf("Configured = %d, want 50", v)
	}
	quotalimit.Use(fixedSource{"p", m.Service, m.QuotaID(), 3})
	if err := l.Charge(m.Name, "p"); err != nil {
		t.Errorf("after raising the preference: %v", err)
	}
	for i := 0; i < 50; i++ {
		if err := l.Charge(m.Name, "q"); err != nil {
			t.Fatalf("another project's call %d: %v", i+1, err)
		}
	}
	if len(l.Metrics()) != 1 {
		t.Errorf("Metrics = %v", l.Metrics())
	}
}

// TestMinuteIsRollingAcrossTheClocksMinute (#3220): calls that start just
// before the clock's whole minute and run past it are one minute, as
// Google's per-minute quotas are a rolling window from the first request
// (https://docs.cloud.google.com/docs/quotas/overview): the limit's
// next call is refused until a minute after the first, then allowed. A
// calendar-minute count reset at 10:01:00 and let call 1,101 through.
func TestMinuteIsRollingAcrossTheClocksMinute(t *testing.T) {
	start := time.Date(2026, 12, 18, 19, 1, 59, 910_000_000, time.UTC)
	clock := sched.NewFakeClock(start)
	l := New()
	l.Clock = clock
	m := Metric{Service: "x.googleapis.com", Name: "x.googleapis.com/read_requests", Title: "Read requests",
		Limit: "ReadRequestsPerMinutePerProject", LimitTitle: "Read requests per minute per project", Default: 1100}
	l.Register(m)
	// 1,100 calls over 0.11 s, as in the failing run: 19:01:59.91 to 19:02:00.02.
	for i := 0; i < 1100; i++ {
		if err := l.Charge(m.Name, "p"); err != nil {
			t.Fatalf("call %d at %s: %v", i+1, clock.Now().Format("15:04:05.000"), err)
		}
		clock.Advance(100 * time.Microsecond)
	}
	if !clock.Now().After(start.Truncate(time.Minute).Add(time.Minute)) {
		t.Fatalf("the calls ended at %s, before the clock's minute", clock.Now())
	}
	if err := l.Charge(m.Name, "p"); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("call 1,101 at %s = %v; want RESOURCE_EXHAUSTED", clock.Now().Format("15:04:05.000"), err)
	}
	clock.Advance(start.Add(time.Minute).Sub(clock.Now()) - time.Nanosecond)
	if err := l.Charge(m.Name, "p"); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("just under a minute after the first call = %v; want RESOURCE_EXHAUSTED", err)
	}
	clock.Advance(time.Nanosecond)
	for i := 0; i < 1100; i++ {
		if err := l.Charge(m.Name, "p"); err != nil {
			t.Fatalf("the next minute's call %d: %v", i+1, err)
		}
	}
	if err := l.Charge(m.Name, "p"); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("the next minute's call 1,101 = %v; want RESOURCE_EXHAUSTED", err)
	}
}

// TestWindowStartsAtTheFirstRequest: the window a call opens after an
// idle spell starts at that call, not where the last one would have
// ended.
func TestWindowStartsAtTheFirstRequest(t *testing.T) {
	t0 := time.Date(2026, 12, 18, 10, 0, 30, 0, time.UTC)
	var w Window
	if !w.Take(t0, 1) || w.Take(t0.Add(59*time.Second), 1) {
		t.Fatal("first window")
	}
	t1 := t0.Add(90 * time.Second) // idle past the first window's end
	if !w.Take(t1, 1) {
		t.Fatal("a call after the window ended was refused")
	}
	if w.Take(t0.Add(2*time.Minute), 1) {
		t.Error("the second window ended a minute after the first's start; want a minute after its own first call")
	}
	if !w.Take(t1.Add(time.Minute), 1) {
		t.Error("a minute after the second window's first call was refused")
	}
	var zero Window
	if zero.Take(t0, 0) {
		t.Error("a limit of 0 allowed a call")
	}
}
