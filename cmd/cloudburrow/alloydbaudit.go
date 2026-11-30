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

	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
	"github.com/cloudburrow/cloudburrow/internal/service/logging"
	"github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
)

// pgAuditEntryType is protoPayload.request's @type of a pgAudit record
// (docs.cloud.google.com/alloydb/docs/pgaudit/view-audit-log).
const pgAuditEntryType = "type.googleapis.com/google.cloud.alloydb.audit.v1.PgAuditEntry"

// alloyDBAuditWriter writes the servers' pgAudit records (#2278) to Cloud
// Logging as Google does: Data Access audit log entries
// (cloudaudit.googleapis.com%2Fdata_access) on the instance's
// alloydb.googleapis.com/Instance, an AuditLog whose methodName is
// alloydb.instances.query and whose request is the record's PgAuditEntry,
// with the fields and values view-audit-log shows (chunkCount and
// chunkIndex as strings, the IDs as numbers). The page's prerequisite is
// "Enable Data Access audit logs for the project", so an entry is written
// only when the project's effective IAM policy (its folders' and
// organization's too) enables Data Access logs for alloydb.googleapis.com
// or allServices; they are off by default.
//
// UNVERIFIED (re-read 2026-11-29:
// docs.cloud.google.com/alloydb/docs/pgaudit/view-audit-log, pgaudit/about
// and audit-logging): the log type a record needs: DATA_READ for the READ
// class, DATA_WRITE for the others (the pages say only "Data Access audit
// logs" and list the classes); its resourceName, the instance's (no page
// shows one). Its serviceName, alloydb.googleapis.com, is audit-logging's
// "Service name" query.
func alloyDBAuditWriter(api func() *logging.Server, registry func() *resourcemanager.Registry) func(alloydb.AuditEntry) {
	return func(a alloydb.AuditEntry) {
		srv := api()
		if srv == nil {
			return
		}
		var reg *resourcemanager.Registry
		if registry != nil {
			reg = registry()
		}
		need := "DATA_WRITE"
		if a.AuditClass == "READ" {
			need = "DATA_READ"
		}
		if !dataAccessTypes(reg, a.Project, "alloydb.googleapis.com")[need] {
			return
		}
		e, err := alloyDBAuditEntry(a)
		if err != nil {
			log.Printf("alloydb: an audit entry: %v", err)
			return
		}
		if _, err := srv.WriteLogEntries(context.Background(), &loggingpb.WriteLogEntriesRequest{Entries: []*loggingpb.LogEntry{e}}); err != nil {
			log.Printf("alloydb: writing an audit entry: %v", err)
		}
	}
}

// alloyDBAuditEntry is a's log entry.
func alloyDBAuditEntry(a alloydb.AuditEntry) (*loggingpb.LogEntry, error) {
	req := map[string]any{
		"@type":             pgAuditEntryType,
		"auditClass":        a.AuditClass,
		"auditType":         a.AuditType,
		"chunkCount":        fmt.Sprint(a.ChunkCount),
		"chunkIndex":        fmt.Sprint(a.ChunkIndex),
		"command":           a.Command,
		"database":          a.Database,
		"databaseSessionId": a.DatabaseSessionID,
		"parameter":         a.Parameter,
		"statement":         a.Statement,
		"statementId":       a.StatementID,
		"substatementId":    a.SubstatementID,
		"user":              a.User,
	}
	if a.ObjectType != "" {
		req["objectType"] = a.ObjectType
	}
	if a.Object != "" {
		req["object"] = a.Object
	}
	if a.Rows >= 0 {
		req["rows"] = fmt.Sprint(a.Rows)
	}
	st, err := structpb.NewStruct(req)
	if err != nil {
		return nil, err
	}
	payload, err := anypb.New(&auditpb.AuditLog{ServiceName: "alloydb.googleapis.com", MethodName: "alloydb.instances.query",
		ResourceName: a.Instance, Request: st, AuthenticationInfo: &auditpb.AuthenticationInfo{}})
	if err != nil {
		return nil, err
	}
	h := fnv.New64a()
	fmt.Fprint(h, a.Instance, a.NodeID, a.DatabaseSessionID, a.AuditType, a.StatementID, a.SubstatementID, a.ChunkIndex, a.At.UnixNano())
	return &loggingpb.LogEntry{
		LogName: "projects/" + a.Project + "/logs/cloudaudit.googleapis.com%2Fdata_access",
		Resource: &monitoredres.MonitoredResource{Type: "alloydb.googleapis.com/Instance", Labels: map[string]string{
			"resource_container": a.Project, "location": a.Location, "cluster_id": a.Cluster, "instance_id": a.InstanceID}},
		Payload:   &loggingpb.LogEntry_ProtoPayload{ProtoPayload: payload},
		Timestamp: timestamppb.New(a.At), Severity: ltype.LogSeverity_INFO, InsertId: fmt.Sprintf("%016x", h.Sum64()),
	}, nil
}
