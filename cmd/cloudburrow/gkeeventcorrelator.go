package main

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
	"k8s.io/utils/lru"
)

// eventCorrelator is client-go's EventCorrelator (kubernetes/client-go
// tools/record/events_cache.go, master, read 2026-12-03) with its
// defaults (NewBroadcaster's CorrelatorOptions{}, populateDefaults), as
// the recorder of one broadcaster runs it on each Event before writing
// it (event.go recordToSink, #2496):
//
//   - EventAggregator (EventAggregatorByReasonFunc): Events of the same
//     source, object, type and reason with different messages are counted
//     in a set of messages, reset after 600 s without one; from the 10th
//     different message in that window, each Event is replaced by one
//     "(combined from similar events): <message>" Event, keyed by the
//     aggregate key, and one message is popped from the set (PopAny).
//   - eventLogger: an Event whose key (getEventKey, or the aggregate key
//     for a combined one) was seen before takes that Event's name and
//     first timestamp and count+1, and is written as a patch of count,
//     lastTimestamp and message. The count is kept before the spam filter
//     runs, so an Event the filter drops still raises the next one's.
//   - EventSourceObjectSpamFilter: a token bucket per source, object and
//     type (getSpamKey) of burst 25 refilled at float32(1/300) per second,
//     golang.org/x/time/rate's Limiter as flowcontrol's
//     tokenBucketPassiveRateLimiter uses it; an Event it refuses is not
//     written.
//
// Each cache is an LRU of 4096 entries (k8s.io/utils/lru), as client-go's.
type eventCorrelator struct {
	mu         sync.Mutex
	aggregates *lru.Cache // aggregate key -> *aggregateRecord
	observed   *lru.Cache // event key -> corrEventLog
	spam       *lru.Cache // spam key -> *rate.Limiter
}

// client-go's defaults (events_cache.go).
const (
	corrLRUEntries        = 4096
	corrAggregateMax      = 10
	corrAggregateInterval = 600 * time.Second
	corrSpamBurst         = 25
	corrCombinedPrefix    = "(combined from similar events): "
)

// corrSpamQPS is defaultSpamQPS (1. / 300., a float32) as rate.Limit
// takes it.
var corrSpamQPS = rate.Limit(float32(1. / 300.))

func newEventCorrelator() *eventCorrelator {
	return &eventCorrelator{aggregates: lru.New(corrLRUEntries), observed: lru.New(corrLRUEntries), spam: lru.New(corrLRUEntries)}
}

// corrEvent is a v1.Event as makeEvent and generateEvent make it, with
// the fields the correlator reads.
type corrEvent struct {
	// The involved object: a v1 Service.
	Namespace, Name, UID string
	// Source.Component (and ReportingController); the source's Host and
	// the reference's FieldPath are empty.
	Component       string
	Type, Reason    string
	Message         string
	EventName       string // metadata.name
	Count           int
	First, Last     time.Time
	ResourceVersion string
}

// aggregateRecord is client-go's: the messages seen and the last time.
type aggregateRecord struct {
	localKeys map[string]struct{}
	last      time.Time
}

// corrEventLog is client-go's eventLog: the last observation of an Event.
type corrEventLog struct {
	count           int
	first           time.Time
	name            string
	resourceVersion string
}

// eventName is util.GenerateEventName: the object's name, a dot and the
// time in hexadecimal nanoseconds.
func eventName(object string, t time.Time) string { return fmt.Sprintf("%v.%x", object, t.UnixNano()) }

// The involved object's reference as getEventKey and its peers join it:
// Kind, Namespace, Name (FieldPath), UID, APIVersion.
func (e corrEvent) eventKey() string {
	return strings.Join([]string{e.Component, "", "Service", e.Namespace, e.Name, "", e.UID, "v1", e.Type, e.Reason, e.Message}, "")
}

func (e corrEvent) spamKey() string {
	return strings.Join([]string{e.Component, "", "Service", e.Namespace, e.Name, e.UID, "v1", e.Type}, "")
}

// aggregateKey is EventAggregatorByReasonFunc's: ReportingController is
// the source's component, ReportingInstance its (empty) host.
func (e corrEvent) aggregateKey() string {
	return strings.Join([]string{e.Component, "", "Service", e.Namespace, e.Name, e.UID, "v1", e.Type, e.Reason, e.Component, ""}, "")
}

// newCorrEvent is makeEvent's Event at now.
func newCorrEvent(namespace, name, uid string, e gkeEvent, now time.Time) corrEvent {
	return corrEvent{Namespace: namespace, Name: name, UID: uid, Component: e.component, Type: e.typ, Reason: e.reason, Message: e.message,
		EventName: eventName(name, now), Count: 1, First: now, Last: now}
}

// correlate is EventCorrelate at now: the Event to write (a patch of an
// Event written before when its Count is above 1), or skip when the spam
// filter refuses it.
func (c *eventCorrelator) correlate(ev corrEvent, now time.Time) (out corrEvent, skip bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	agg, key := c.aggregate(ev, now)
	out = c.observe(agg, key)
	return out, c.filter(out, now)
}

// aggregate is EventAggregator.EventAggregate.
func (c *eventCorrelator) aggregate(ev corrEvent, now time.Time) (corrEvent, string) {
	var record *aggregateRecord
	aggKey, localKey := ev.aggregateKey(), ev.Message
	if v, ok := c.aggregates.Get(aggKey); ok {
		record = v.(*aggregateRecord)
	} else {
		record = &aggregateRecord{}
	}
	if now.Sub(record.last) > corrAggregateInterval {
		record = &aggregateRecord{localKeys: map[string]struct{}{}}
	}
	record.localKeys[localKey] = struct{}{}
	record.last = now
	c.aggregates.Add(aggKey, record)
	if len(record.localKeys) < corrAggregateMax {
		return ev, ev.eventKey()
	}
	// sets.Set.PopAny: whichever key ranging over the map gives first.
	for k := range record.localKeys {
		delete(record.localKeys, k)
		break
	}
	combined := corrEvent{Namespace: ev.Namespace, Name: ev.Name, UID: ev.UID, Component: ev.Component, Type: ev.Type, Reason: ev.Reason,
		Message: corrCombinedPrefix + ev.Message, EventName: eventName(ev.Name, now), Count: 1, First: now, Last: now}
	return combined, aggKey
}

// observe is eventLogger.eventObserve.
func (c *eventCorrelator) observe(ev corrEvent, key string) corrEvent {
	if v, ok := c.observed.Get(key); ok {
		if last := v.(corrEventLog); last.count > 0 {
			ev.EventName, ev.ResourceVersion, ev.First, ev.Count = last.name, last.resourceVersion, last.first, last.count+1
		}
	}
	c.observed.Add(key, corrEventLog{count: ev.Count, first: ev.First, name: ev.EventName, resourceVersion: ev.ResourceVersion})
	return ev
}

// filter is EventSourceObjectSpamFilter.Filter: true drops the Event.
func (c *eventCorrelator) filter(ev corrEvent, now time.Time) bool {
	key := ev.spamKey()
	var lim *rate.Limiter
	if v, ok := c.spam.Get(key); ok {
		lim = v.(*rate.Limiter)
	} else {
		lim = rate.NewLimiter(corrSpamQPS, corrSpamBurst)
	}
	drop := !lim.AllowN(now, 1)
	c.spam.Add(key, lim)
	return drop
}

// updateState is UpdateState with the Event the server returned: it is
// kept under the written Event's own key (getEventKey).
func (c *eventCorrelator) updateState(ev corrEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.observed.Add(ev.eventKey(), corrEventLog{count: ev.Count, first: ev.First, name: ev.EventName, resourceVersion: ev.ResourceVersion})
}
