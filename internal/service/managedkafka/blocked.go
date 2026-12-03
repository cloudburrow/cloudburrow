package managedkafka

// Produce and Fetch while a cluster's Cloud KMS key cannot be used
// (cmek.go): "message publishing and delivery fails with errors". The front
// answers them itself, every partition KAFKA_STORAGE_ERROR (56: the broker
// cannot read or write its log, which is what an unreadable key leaves
// it). Kafka's clients retry it, so publishing and delivery resume once
// the key can be used again. The code is UNVERIFIED: Google names no error
// (docs re-read 2026-12-02: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/encryption).

import (
	"time"

	"github.com/twmb/franz-go/pkg/kmsg"
)

const (
	errKafkaStorage            = 56
	errFetchSessionIDNotFound  = 70
	blockedFetchWait           = 500 * time.Millisecond
	blockedResponseDescription = "the cluster's Cloud KMS key cannot be used"
)

// answerBlocked answers a Produce or Fetch with the key's refusal, once
// the broker has answered every request sent before it; false ends the
// session.
func (ss *session) answerBlocked(frame []byte) bool {
	ss.mu.Lock()
	for ss.inflight > 0 && !ss.closed {
		ss.cond.Wait()
	}
	closed := ss.closed
	ss.mu.Unlock()
	if closed {
		return false
	}
	body, flexible, answered, ok := blockedResponse(frame)
	if !ok {
		return false
	}
	if !answered {
		return true // a Produce with acks 0 is not answered
	}
	if wait := fetchWait(frame); wait > 0 {
		time.Sleep(wait)
	}
	h, err := parseHeader(frame, func(k, v int16) bool { return flexible })
	if err != nil {
		return false
	}
	ss.wmu.Lock()
	defer ss.wmu.Unlock()
	return respond(ss.conn, h.corr, flexible, body) == nil
}

// fetchWait is how long a Fetch waits before its refusal: its
// max_wait_ms, at most blockedFetchWait, so a consumer does not spin.
func fetchWait(frame []byte) time.Duration {
	if len(frame) < 4 || int16(uint16(frame[0])<<8|uint16(frame[1])) != 1 {
		return 0
	}
	return blockedFetchWait
}

// blockedResponse is the refusal of a Produce (key 0) or Fetch (key 1):
// the response body, whether its header is flexible, and whether it is
// answered at all.
func blockedResponse(frame []byte) (body []byte, flexible, answered, ok bool) {
	key := int16(uint16(frame[0])<<8 | uint16(frame[1]))
	version := int16(uint16(frame[2])<<8 | uint16(frame[3]))
	msg := blockedResponseDescription
	switch key {
	case 0:
		req := kmsg.NewPtrProduceRequest()
		req.Version = version
		h, err := parseHeader(frame, func(k, v int16) bool { return req.IsFlexible() })
		if err != nil || req.ReadFrom(h.body) != nil {
			return nil, false, false, false
		}
		if req.Acks == 0 {
			return nil, false, false, true
		}
		resp := kmsg.NewPtrProduceResponse()
		resp.Version = version
		for _, t := range req.Topics {
			rt := kmsg.NewProduceResponseTopic()
			rt.Topic, rt.TopicID = t.Topic, t.TopicID
			for _, p := range t.Partitions {
				rp := kmsg.NewProduceResponseTopicPartition()
				rp.Partition, rp.ErrorCode, rp.BaseOffset, rp.LogAppendTime, rp.LogStartOffset = p.Partition, errKafkaStorage, -1, -1, -1
				rp.ErrorMessage = &msg
				rt.Partitions = append(rt.Partitions, rp)
			}
			resp.Topics = append(resp.Topics, rt)
		}
		return resp.AppendTo(nil), resp.IsFlexible(), true, true
	case 1:
		req := kmsg.NewPtrFetchRequest()
		req.Version = version
		h, err := parseHeader(frame, func(k, v int16) bool { return req.IsFlexible() })
		if err != nil || req.ReadFrom(h.body) != nil {
			return nil, false, false, false
		}
		resp := kmsg.NewPtrFetchResponse()
		resp.Version = version
		if len(req.Topics) == 0 && req.SessionEpoch > 0 {
			// An incremental fetch naming nothing: end its session, so the
			// next full fetch names its partitions.
			resp.ErrorCode = errFetchSessionIDNotFound
			return resp.AppendTo(nil), resp.IsFlexible(), true, true
		}
		for _, t := range req.Topics {
			rt := kmsg.NewFetchResponseTopic()
			rt.Topic, rt.TopicID = t.Topic, t.TopicID
			for _, p := range t.Partitions {
				rp := kmsg.NewFetchResponseTopicPartition()
				rp.Partition, rp.ErrorCode, rp.HighWatermark, rp.LastStableOffset, rp.LogStartOffset = p.Partition, errKafkaStorage, -1, -1, -1
				rp.PreferredReadReplica = -1
				rt.Partitions = append(rt.Partitions, rp)
			}
			resp.Topics = append(resp.Topics, rt)
		}
		return resp.AppendTo(nil), resp.IsFlexible(), true, true
	}
	return nil, false, false, false
}
