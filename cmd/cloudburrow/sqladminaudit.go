package main

import (
	"context"
	"fmt"
	"hash/fnv"
	"log"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	auditpb "google.golang.org/genproto/googleapis/cloud/audit"
	ltype "google.golang.org/genproto/googleapis/logging/type"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/service/logging"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// sqlAdminAuditWriter writes the Cloud SQL Admin API's system event audit
// log entries (#2345) to the instance's Cloud Logging: read pool
// autoscaling's "system event audit log message associated with method
// cloudsql.instances.readPoolAutoScale, which contains the old and new
// node count" (docs.cloud.google.com/sql/docs/postgres/read-pool-autoscaling,
// read 2026-12-02), in cloudaudit.googleapis.com%2Fsystem_event, which
// Google always writes, on the pool's cloudsql_database resource.
//
// UNVERIFIED (re-read 2026-12-02: read-pool-autoscaling and
// docs.cloud.google.com/sql/docs/postgres/audit-logging, neither shows an
// entry): the names of the old and new node counts (here the AuditLog's
// metadata oldNodeCount and newNodeCount), the resourceName
// (projects/P/instances/I) and the severity (NOTICE).
func sqlAdminAuditWriter(api func() *logging.Server) func(sqladmin.AuditEvent) {
	return func(e sqladmin.AuditEvent) {
		srv := api()
		if srv == nil {
			return
		}
		entry, err := sqlAdminAuditEntry(e)
		if err != nil {
			log.Printf("cloudsql: an audit entry: %v", err)
			return
		}
		if _, err := srv.WriteLogEntries(context.Background(), &loggingpb.WriteLogEntriesRequest{Entries: []*loggingpb.LogEntry{entry}}); err != nil {
			log.Printf("cloudsql: writing an audit entry: %v", err)
		}
	}
}

// sqlAdminAuditEntry is e's log entry.
func sqlAdminAuditEntry(e sqladmin.AuditEvent) (*loggingpb.LogEntry, error) {
	md, err := structpb.NewStruct(map[string]any{"oldNodeCount": e.OldNodeCount, "newNodeCount": e.NewNodeCount})
	if err != nil {
		return nil, err
	}
	resource := "projects/" + e.Project + "/instances/" + e.Instance
	payload, err := anypb.New(&auditpb.AuditLog{ServiceName: "cloudsql.googleapis.com", MethodName: e.Method,
		ResourceName: resource, Metadata: md, AuthenticationInfo: &auditpb.AuthenticationInfo{}})
	if err != nil {
		return nil, err
	}
	h := fnv.New64a()
	fmt.Fprint(h, resource, e.Method, e.OldNodeCount, e.NewNodeCount, e.Time.UnixNano())
	return &loggingpb.LogEntry{
		LogName: "projects/" + e.Project + "/logs/cloudaudit.googleapis.com%2Fsystem_event",
		Resource: &monitoredres.MonitoredResource{Type: "cloudsql_database", Labels: map[string]string{
			"project_id": e.Project, "database_id": e.Project + ":" + e.Instance, "region": e.Region}},
		Payload:   &loggingpb.LogEntry_ProtoPayload{ProtoPayload: payload},
		Timestamp: timestamppb.New(e.Time), Severity: ltype.LogSeverity_NOTICE, InsertId: fmt.Sprintf("%016x", h.Sum64()),
	}, nil
}
