package datamigration

// Promoting and restarting some of a job's databases (#2257): promote's
// and restart's objectsFilter, a MigrationJobObjectsConfig
// (https://docs.cloud.google.com/database-migration/docs/reference/rest/v1/projects.locations.migrationJobs/promote
// and .../restart: "Optional. The object filter to apply to the migration
// job.", read 2026-11-30). Google's PostgreSQL guides: "You can promote the
// entire migration job or promote selected individual databases" and "You
// can restart all databases in the migration job or only selected
// databases" (https://docs.cloud.google.com/database-migration/docs/postgres/migration-job-actions
// and .../postgres/promote-migration, read 2026-11-30); the console selects
// them on the job's Databases tab. gcloud sends the same filter from
// --databases-filter (SPECIFIED_OBJECTS of DATABASE identifiers).
//
// Served for AlloyDB and Cloud SQL destinations, new or existing, whose
// databases each replicate through a subscription of their own (an
// AlloyDB primary's, or a Cloud SQL external-primary replica's, which
// Cloud SQL's startExternalSync gives one subscription per database). A
// promotion of some databases drops their subscriptions alone; a Cloud
// SQL replica stays a replica until its last database is promoted, when
// the job promotes it (promoteReplica) and it is standalone. A restart of
// some databases drops them and their subscriptions and copies them again
// beside the others'. A promoted database
// is its job object's COMPLETED state, and later promotes and restarts
// leave it alone; the job is COMPLETED once every database it migrates is
// promoted (UNVERIFIED (docs re-read 2026-11-30, the pages above): Google
// documents neither the job's nor the objects' states after a partial
// promotion).

import (
	"context"
	"sort"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// filterOf is a promote or restart request's objectsFilter as the
// databases it selects; ok is false when the request has none (or it is
// ALL_OBJECTS, the whole job).
func filterOf(req proto.Message) (dbs []string, ok bool, err error) {
	var c struct {
		Source *sourceObjects `json:"sourceObjectsConfig"`
	}
	if !has(req, "objects_filter") || !decodeField(req, "objectsFilter", &c) || c.Source == nil {
		return nil, false, nil
	}
	src := *c.Source
	switch src.Type {
	case "", "OBJECTS_SELECTION_TYPE_UNSPECIFIED", "ALL_OBJECTS":
		if len(src.Included) == 0 && len(src.Excluded) == 0 {
			return nil, false, nil
		}
		if src.Type == "ALL_OBJECTS" && len(src.Included) > 0 {
			return nil, false, apierror.InvalidArgument("objects_filter.source_objects_config.object_configs are for objects_selection_type SPECIFIED_OBJECTS")
		}
	case "SPECIFIED_OBJECTS":
		if len(src.Included) == 0 {
			return nil, false, apierror.InvalidArgument("objects_filter.source_objects_config.object_configs: SPECIFIED_OBJECTS selects at least one object")
		}
	default:
		return nil, false, apierror.InvalidArgument("objects_filter.source_objects_config.objects_selection_type %q is not valid", src.Type)
	}
	if len(src.Excluded) > 0 {
		return nil, false, apierror.InvalidArgument("objects_filter.source_objects_config.excluded_object_configs: a promote or restart filter names the objects it acts on")
	}
	seen := map[string]bool{}
	for _, o := range src.Included {
		switch {
		case o.ID.Type != "" && o.ID.Type != "DATABASE" && o.ID.Type != "MIGRATION_JOB_OBJECT_TYPE_UNSPECIFIED", o.ID.Schema != "", o.ID.Table != "":
			return nil, false, unimplemented("objects_filter's schema and table objects",
				"a homogeneous migration's objects are its databases (docs/gaps.md)")
		case o.ID.Database == "":
			return nil, false, apierror.InvalidArgument("objects_filter: an object identifier's database is required")
		}
		if !seen[o.ID.Database] {
			seen[o.ID.Database] = true
			dbs = append(dbs, o.ID.Database)
		}
	}
	sort.Strings(dbs)
	return dbs, true, nil
}

// checkFilterTarget refuses a filter on a job whose destination cannot act
// on some databases alone; the caller holds mu.
func (s *Server) checkFilterTarget(j *dmspb.MigrationJob, verb string) error {
	src, dst := s.profiles[j.GetSource()], s.profiles[j.GetDestination()]
	if src == nil || dst == nil {
		return failedPrecondition("migration job %s's connection profiles no longer exist", j.GetName())
	}
	if src.GetPostgresql() == nil {
		return apierror.InvalidArgument("%s's objects_filter selects a PostgreSQL migration's databases; migration job %s migrates from MySQL", verb, j.GetName())
	}
	if _, ok := s.targetOf(dst); !ok {
		return apierror.InvalidArgument("migration job %s's destination %s is not a Cloud SQL or AlloyDB connection profile", j.GetName(), dst.GetName())
	}
	return nil
}

// promotedLocked are the databases of job a partial promotion promoted;
// the caller holds mu.
func (s *Server) promotedLocked(job string) map[string]bool {
	out := map[string]bool{}
	for _, o := range s.objects[job] {
		if o.Promoted {
			out[o.Database] = true
		}
	}
	return out
}

// markPromotedLocked records dbs of job promoted, adding the job objects
// fetchSourceObjects has not made; the caller holds mu.
func (s *Server) markPromotedLocked(job string, dbs []string) {
	now := s.now()
	by := map[string]*JobObject{}
	for _, o := range s.objects[job] {
		by[o.Database] = o
	}
	for _, db := range dbs {
		o := by[db]
		if o == nil {
			o = &JobObject{ID: objectID(job, db), Database: db, CreateTime: now}
			s.objects[job] = append(s.objects[job], o)
		}
		o.Promoted, o.UpdateTime = true, now
	}
}

// migrating are the databases a job still migrates: its selected source
// databases but those a partial promotion promoted (nil, a MySQL
// source's every database, stays nil).
func (s *Server) migrating(ctx context.Context, jc jobContext) ([]string, error) {
	dbs, err := s.sourceDatabases(ctx, jc)
	if err != nil || dbs == nil {
		return dbs, err
	}
	s.mu.Lock()
	promoted := s.promotedLocked(jc.name)
	s.mu.Unlock()
	out := []string{}
	for _, db := range dbs {
		if !promoted[db] {
			out = append(out, db)
		}
	}
	return out, nil
}

// pickDatabases checks a filter's databases against what the job
// migrates: each must be one of them.
func pickDatabases(job string, filter, migrating []string, promoted map[string]bool) error {
	in := map[string]bool{}
	for _, db := range migrating {
		in[db] = true
	}
	for _, db := range filter {
		switch {
		case promoted[db]:
			// UNVERIFIED (docs re-read 2026-11-30:
			// https://docs.cloud.google.com/database-migration/docs/postgres/promote-migration):
			// Google documents no refusal for a database already promoted.
			return failedPrecondition("database %s of migration job %s is already promoted", db, job)
		case !in[db]:
			return apierror.InvalidArgument("objects_filter: database %s is not one migration job %s migrates", db, job)
		}
	}
	return nil
}
