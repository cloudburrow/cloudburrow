// Package bigqueryfront checks BigQuery REST requests before the emulator
// sees them (#861).
//
// CloudBurrow serves BigQuery with goccy/bigquery-emulator, a community
// project run unmodified from its pinned image (dependencies.json). It
// validates almost nothing: measured against that image, it created a
// dataset "d-1" and a table "t!", stored rows missing a REQUIRED value,
// stored "x" in a NUMERIC column as 0, stored a string in a REPEATED
// INTEGER column after which the table could not be read at all, inserted
// the good rows of a batch with a bad one whatever skipInvalidRows said, and
// answered a duplicate dataset, a duplicate column and a wrong-type value
// with 500, which the Go client retries until its deadline.
//
// Rather than fork the emulator, this front stands in its request path and
// refuses what BigQuery refuses, as BigQuery answers it. It runs in the
// emulator's pod (#902), as `cloudburrow-storage bigquery-front` from the
// locally built storage image (Run), and serves the Service's REST port,
// so the host's tunnel, the console and every pod that dials
// bigquery.<namespace> reach the emulator only through it, with or without
// Cloud Run and without pods reaching the host:
//
//   - datasets.insert: an invalid dataset ID is 400 invalid; an existing
//     dataset is 409 duplicate.
//   - tables.insert, tables.update and tables.patch: an invalid table ID or
//     schema (a field name, a duplicate field, an unknown type or mode) is 400.
//   - tabledata.insertAll: each row is checked against the table's schema.
//     Without skipInvalidRows, a batch with an invalid row inserts nothing
//     and every row gets an insertErrors entry: "invalid" for the bad ones,
//     "stopped" for the rest. With it, the valid rows are inserted and only
//     the invalid ones are reported. ignoreUnknownValues drops fields the
//     table does not have instead of refusing the row. A value in a RECORD
//     nested in a RECORD with a REPEATED one among them is stored and read
//     back since the engine CloudBurrow builds carries goccy/googlesqlite#76
//     (#1061); it was 501 against the pinned v0.8.1 (#874, #881, #900).
//   - jobs.insert and jobs.query (#881): the table a load, copy or query job
//     writes to is held to the table ID rule, and a load's schema to the
//     schema rules, 400 invalid (a load into a schema with a RECORD inside a
//     REPEATED RECORD, 501 against the pinned v0.8.1, is loaded since
//     #1061); a CREATE TABLE or CREATE SCHEMA statement
//     is held to the table, column and dataset ID rules, 400 invalidQuery
//     (checkDDL).
//   - (#901) ALTER TABLE's new names, the columns a CREATE TABLE ... AS
//     SELECT's query gives (ctasColumns), and the DDL inside a script's
//     blocks are held to the same rules; an ALTER TABLE or a control-flow
//     block the emulator would report done without doing is 501 (checkDDL).
//     A load with autodetect and no schema is checked in the table it made,
//     and failed as BigQuery fails it (autodetectLoad).
//   - (#916, #917, #918, #919) a view's ID and its query's columns, through
//     CREATE VIEW and tables.insert; a CREATE TABLE ... AS SELECT whose
//     query cannot run alone, after its script; a lone CREATE OR REPLACE of
//     an existing table or view, which the front carries out (replace); a
//     failing script with an EXCEPTION handler, RAISE and materialized
//     views, 501 (serveQuery). A load with no sourceFormat is sent as CSV,
//     a CSV header BigQuery would not detect is 501 (headerDiffers), a
//     resumable upload is served by the front (resumable), and jobs.list,
//     jobs.get and jobs.getQueryResults report the jobs the front failed.
//   - (#931, #932, #934, #937) a CSV load whose columns are given loads
//     every row, as BigQuery does (csvLoad); CREATE TABLE or VIEW ... IF
//     NOT EXISTS of one that exists does nothing (skipIfExists); a job the
//     emulator failed reads back failed (jobFailures.watch); CREATE TABLE
//     LIKE, COPY and CLONE and snapshot tables are 501 (checkDDL), but for
//     a lone statement (tablelikecopy.go, cloneddl.go).
//   - (#944, #945, #946) a CSV load from Cloud Storage is read by the
//     front and loaded as an upload (gcsload.go); a CSV load's
//     fieldDelimiter, quote, allowJaggedRows and nullMarker are carried
//     out on its data (csvDialect); CREATE SCHEMA of a dataset that exists
//     fails as BigQuery fails it (createSchema).
//   - (#951, #952) CREATE SCHEMA of a new dataset makes it through
//     datasets.insert (createSchema); a CSV load's other options are
//     carried out on its data, or are 501 (csvDialect.withOptions).
//   - (#933, #935, #936, #938, #939) a script's variables are sent under
//     names of their own, so none outlives its script (renameVariables); a
//     script that fails after a statement that changes data is 501, as the
//     emulator rolled all of it back (serveQuery); CREATE OR REPLACE and
//     DROP of a TEMP table the script made are 501 (checkDDL); a CREATE
//     TEMP TABLE ... AS SELECT whose query cannot run alone is checked by
//     running the statements before it (tempColumns); a job the front
//     rewrote shows the client's text (jobTexts); and an extract job is
//     sent on only as the emulator writes it as BigQuery does (extractJob).
//   - (#955, #956, #957, #958) after a failed script, the emulator's
//     catalog and list of tables are put back in step with its tables
//     (resyncCatalog), and a failed query job, which the emulator commits
//     up to the failing statement, fails as BigQuery fails it; only the
//     references to a script variable are renamed, and a statement where
//     BigQuery may read another name of the variable's is 501
//     (renameVariables); the extracts the emulator writes differently from
//     BigQuery (JSON, GZIP, another delimiter, an empty table's header) are
//     written by the front itself (writeExtract); and jobs.list gives each
//     job's configuration (jobConfigs).
//   - (#960, #966) a load's job reports statistics.load: what the front
//     counted of the data it read, or the rows the table gained and the
//     upload's or objects' bytes (countLoad).
//   - (#970, #971, #972, #973, #975, #976) a job with no jobReference is
//     given one (withReference); every job's times are milliseconds
//     (jobRecords.timed); jobs.list is ordered, paged and filtered as
//     BigQuery's (jobRecords.serveJobList); a Parquet load with no schema
//     takes its table's, or is 501 (parquetSchema); a CSV extract of an
//     empty STRING is 501 (emptyStringColumn); a function a failed script
//     made is taken out of the catalog again, and DROP SCHEMA was 501
//     until #990 (scriptFunctions, createSchema).
//   - (#986, #987, #990) CREATE FUNCTION of a function that exists fails
//     as BigQuery fails it, and a lone CREATE OR REPLACE FUNCTION of one
//     replaces it (functionDDL); a copy job is carried out by the front
//     as a job of its own (copyJob); DROP SCHEMA is carried out through
//     datasets.delete (planDropSchema).
//   - (#1000, #1001) a FLOAT column is made FLOAT64 in the emulator's
//     engine, and reads back FLOAT (floattype.go); DROP SCHEMA finds the
//     functions routines.insert made and those of the emulator's jobs from
//     before the front started (knownFunctions).
//   - (#1010, #1011, #1013, #1015) a table name a query gives without a
//     dataset is sent in its default dataset, and tabledata.list and CSV
//     extracts of a table whose ID another dataset has read dataset.table,
//     as the emulator reads a bare table ID
//     as the first table of that ID in any dataset (qualify.go); an
//     EXECUTE IMMEDIATE is carried out, or 501 (execimmediate.go); a
//     tables.patch or tables.update that adds columns makes the table
//     again with them, and one BigQuery refuses is 400 (schemaupdate.go).
//   - (#1032, #1034, #1035) the Storage Read API's port is served
//     too, and a read of a table whose ID another dataset has is 501
//     (storageread.go); a schema's GoogleSQL type names are sent by their
//     legacy names (typenames.go); a view's table name without a dataset
//     is 400 (viewnames.go). Table functions, 501 against the pinned
//     v0.8.1 whose engine freed them (#1043), are made, replaced and
//     dropped since #1061, whose engine keeps them and drops them (DROP
//     TABLE FUNCTION): a failed script's, a replaced one and a dataset's
//     under CASCADE are dropped as functions are (functions.go,
//     functionddl.go, dropschema.go).
//   - (#1008, #1009, #1014) a lone DML statement's job reports its
//     statement type and the rows it changed, and a MERGE from a subquery
//     is run from a table (dml.go); tables.patch merges and removes labels
//     and clears a description, and a schema that drops, retypes or adds
//     a REQUIRED column is 400 (tablepatch.go); a view made by CREATE
//     VIEW reads back with its query as written (views.go).
//   - (#1054) tables.patch and tables.update take one path: the table is
//     read once, its schema change checked, columns added, and a patch's
//     labels and description applied (tablepatch.go); a lone DML
//     statement's table names are qualified before its rows are counted
//     (rewriteQuery, script.go); a CREATE VIEW's query is not read in the
//     default dataset (#1049, qualify.go).
//   - (#1046, #1063, #1095, #1098) the Storage Read API's rows are
//     written by the front from a query of the table's whole name, as
//     Arrow (REPEATED columns as lists) or Avro (with valid names), never
//     by the emulator, whose ReadRows could crash it (storageread.go,
//     storagerows.go); which table IDs are shared is kept between
//     requests, and tabledata.list of such a table reads each page by
//     LIMIT and OFFSET (tableids.go, qualify.go).
//   - (#1371) a dataset made without a location is in the default, US,
//     and datasets.get, datasets.list, tables.get, every job and
//     INFORMATION_SCHEMA.SCHEMATA say so (location.go); the default is
//     the project's default_location, ALTER PROJECT SET OPTIONS
//     (projectoptions.go, #1375).
//
// Everything else passes through untouched.
package bigqueryfront

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/orgpolicy"
)

// maxBody bounds a request body the front reads. BigQuery's own limit for
// an insertAll request is 10 MB; this leaves room above it and stops only
// an unbounded one.
const maxBody = 64 << 20

// route matches the REST paths the front checks. The prefix is optional
// because the Go client, given an endpoint, sends paths with it and other
// clients may not.
var route = regexp.MustCompile(`^(/bigquery/v2)?/projects/([^/]+)/datasets(?:/([^/]+)(?:/tables(?:/([^/]+)(?:/(insertAll|data))?)?)?)?$`)

// Wrap returns next with the checks in front of it. next is the path to the
// emulator; the front also sends it the reads a check needs (whether a
// dataset exists, a table's schema), with the client's own Host.
//
// The front keeps two things between requests: the jobs it failed after
// the emulator ran them (a load whose detected schema BigQuery would
// refuse, autodetectLoad; a script checked after it ran, serveQuery), so
// that jobs.get and jobs.list report them failed as BigQuery would; and the
// resumable uploads in progress, which it receives itself (resumable).
//
// Options set what else the front reads: WithStorage, the instance's Cloud
// Storage, which a load from gs:// URIs is read from (#944) and an extract
// job's bucket is looked up in (#939).
//
// The front also keeps the client's text of each job it changed before
// the emulator ran it, so that jobs.get and jobs.list show it (jobTexts).
func Wrap(next http.Handler, opts ...Option) http.Handler {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	// A CREATE OR REPLACE the front carries out is never seen half done
	// (replacegate.go, #3122): every request to the engine passes the gate.
	gate := &replaceGate{}
	next = gate.engine(next)
	// Every project Resource Manager has ACTIVE (knownprojects.go, #1764).
	known := &knownProjects{rm: o.resourceManager} // numbers: below
	next = known.engine(next)
	// A client request's repeated reads of a dataset or table are the
	// engine's first answer (readmemo.go, #1623).
	next = memoReads(next)
	storage := newStorageReader(o.storage)
	storageHost := strings.TrimPrefix(o.storage, "http://")
	failed := &jobFailures{}
	uploads := &uploadSessions{}
	texts := &jobTexts{}
	configs := &jobConfigs{}
	own := &frontJobs{}
	records := o.records // shared with the Storage Read front (storagerows.go)
	if records == nil {
		records = &jobRecords{}
	}
	views := &viewTexts{}  // #1014
	policies := o.policies // #1218, shared with the Storage Read front
	if policies == nil {
		policies = &rowPolicies{}
	}
	iam := &iamPolicies{}                           // iam.go, #1231
	buffers := &streamBuffers{stamp: o.streamTimes} // streamingbuffer.go, #1273, #1370
	settings := &projectOptions{}                   // projectoptions.go, #1375
	jobRows := &jobsTable{logf: o.logf}             // jobstable.go, #1378
	newest := &newestJobs{}                         // joblisting.go, #1633
	open := &openJobs{}                             // jobsopen.go, #1633
	tables := &tableSettings{}                      // tableoptions.go, #1390
	linked := &linkedDatasets{}                     // loglinks.go, #1423
	hubs := o.hubs                                  // hublinks.go, #1960, shared with the Storage Read front
	if hubs == nil {
		hubs = &hubLinks{}
	}
	icebergs := &icebergTables{}                                      // iceberg.go, #1427
	dropped := &droppedStore{}                                        // dropped.go, #1460
	models := &bqModels{}                                             // models.go, #1465
	connections := &bqConnections{resourceManager: o.resourceManager} // connections.go, #1755
	reservations := &bqReservations{}                                 // reservations.go, #2193
	objects := &objectTables{storage: storage}                        // objecttables.go, #1783
	objects.public = o.storagePublic                                  // signedurls.go, #1786
	wireJobsTable(texts, records, own, jobRows)
	numbers := &projectNumbers{} // projectnumbers.go, #1551
	known.numbers = numbers
	reservations.numbers, reservations.now = numbers, func() time.Time { return buffers.clock() }
	// Jobs that outlive their request (asyncjobs.go, #1819).
	async := &asyncJobs{location: settings.defaultLocation, made: jobRows.noteMade, clock: func() time.Time { return buffers.clock() }}
	async.stopped = func(r *http.Request, j *asyncJob, e rowError) {
		r = r.WithContext(context.WithoutCancel(r.Context()))
		if job, ok := own.get(j.project, j.id); ok {
			c := map[string]any{}
			for k, v := range job {
				c[k] = v
			}
			failJob(c, e)
			own.add(j.project, j.id, c)
			return
		}
		f := front{next: next, base: j.base, records: records, jobs: own, failed: failed, buffers: buffers}
		if st, _ := f.get(r, "/jobs/"+url.PathEscape(j.id)); st == http.StatusOK {
			failed.add(j.project, j.id, e)
			return
		}
		conf := map[string]any{}
		for k, v := range j.conf {
			conf[k] = v
		}
		job := f.recordFailedJob(r, j.project, j.id, j.location, conf, e, j.created)
		if c, _ := job["configuration"].(map[string]any); c != nil {
			delete(c, "jobType")
			c["jobType"] = jobTypeOf(c)
		}
	}
	if o.logf != nil {
		frontLogf.Store(&o.logf) // serviceclient.go, #1628
	}
	if o.stateDir != "" {
		buffers.keepClock(clockStateFile(o.stateDir), o.logf) // #1513: before any time is read
	}
	// Every time the front reports, and the engine's (bigquery-emulator
	// patches 0034, 0041), is the instance's clock, the front's, which
	// clock:advance moves (#1487).
	clock := buffers.clock
	if records.now == nil {
		records.now = clock
	}
	if policies.now == nil {
		policies.now = clock
	}
	models.now = clock
	connections.now = clock
	functions := &knownFunctions{started: clock().UnixMilli(), now: clock}
	if o.stateDir != "" {
		dropped.keep(droppedStateFile(o.stateDir), o.logf)         // dropped.go, #1460
		icebergs.keep(o.stateDir, o.logf)                          // iceberg.go, #1427
		models.keep(modelsStateFile(o.stateDir), o.logf)           // models.go, #1465
		connections.keep(connectionsStateFile(o.stateDir), o.logf) // connections.go, #1755
		objects.keep(o.stateDir, o.logf)                           // objecttables.go, #1783
		tables.keep(tableSettingsStateFile(o.stateDir), o.logf)    // tableoptions.go, #1390
		buffers.keep(streamBuffersStateFile(o.stateDir), o.logf)   // streamingbuffer.go, #1273
		iam.keep(iamPoliciesStateFile(o.stateDir), o.logf)         // iam.go, #1231
		settings.keep(projectOptionsStateFile(o.stateDir), o.logf) // projectoptions.go, #1375
		policies.keep(rowPoliciesStateFile(o.stateDir), o.logf)    // rowpolicies.go, #1218
		functions.keep(functionsStateFile(o.stateDir), o.logf)     // functionstate.go
		texts.keep(jobTextsStateFile(o.stateDir), o.logf)          // jobtextstate.go, #1028
		jobRows.keep(jobsTableStateFile(o.stateDir), o.logf)       // jobstablestate.go, #1632
		open.keep(jobsOpenStateFile(o.stateDir), o.logf)           // jobsopen.go, #1633
		failed.mapped.keep(jobErrorsStateFile(o.stateDir), o.logf) // joberrorsmemo.go, #1628
		views.keep(viewTextsStateFile(o.stateDir), o.logf)         // viewtextstate.go, #1028
		linked.keep(linkedDatasetsStateFile(o.stateDir), o.logf)   // loglinks.go, #1435
		hubs.keep(hubLinksStateFile(o.stateDir), o.logf)           // hublinks.go, #1960
		numbers.keep(projectNumbersStateFile(o.stateDir), o.logf)  // projectnumbers.go, #1551
		// reservations.go, #2193: the Reservation API's state.
		reservations.keep(reservationsStateFile(o.stateDir), o.logf)
	}
	ids := o.ids // #1063
	if ids == nil {
		ids = &tableIDs{}
	}
	if o.restarts != nil {
		// The emulator restarted, empty: drop what the front kept (#1016).
		o.restarts.onRestart(func() {
			failed.reset()
			texts.reset()
			configs.reset()
			own.reset()
			records.reset()
			functions.reset()
			views.reset()
			ids.reset()
			policies.reset()
			iam.reset()
			buffers.reset()
			settings.reset()
			jobRows.reset()
			newest.reset()
			open.reset()
			async.reset()
			tables.reset()
			// linked is kept: the Logging server's links outlive the
			// emulator, and it makes their datasets again (loglinks.go).
			hubs.reset()
			models.reset()
			buffers.syncEngine(next, o.logf) // #1487: a restarted engine's clock is the system's
		})
	}
	// listJobs answers jobs.list, r a GET of a project's jobs: here, and
	// for a query of INFORMATION_SCHEMA.JOBS (infoschemajobs.go, #1275).
	// The engine's list is decoded once, and each layer changes it in
	// place (joblisting.go, #1639).
	listJobs := func(r *http.Request) jobListing {
		j := jobsRoute.FindStringSubmatch(r.URL.EscapedPath())
		if j == nil {
			return errorListing(http.StatusInternalServerError, "internalError", "cloudburrow: not a jobs.list path")
		}
		base := j[1] + "/projects/" + j[2]
		project := projectOf("/" + j[2])
		l := records.listJobs(r, project, func() jobListing {
			return own.listed(r, project, failed.listed(async.listed(r, project, engineListing(next, r, project, newest, open)))) // asyncjobs.go, #1819
		})
		return texts.listed(configs.listed(r, next, base, l))
	}
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if numbers.serve(w, r) { // projectnumbers.go, #1551
			return
		}
		if objects.agents.serveCerts(w, r) { // signedurls.go, #1786: the service agents' certificates
			return
		}
		if connections.serve(w, r, numbers) { // connections.go, #1755: the BigQuery Connection API
			return
		}
		if reservations.serve(w, r) { // reservations.go, #2193: the BigQuery Reservation API
			return
		}
		if iam.serveRewriteMember(w, r, next, connections) { // iam.go, datasetaccessrewrite.go and connectionrewrite.go, #1751, #1795
			return
		}
		if (front{next: next, buffers: buffers, dropped: dropped, tables: tables, iam: iam, policies: policies, views: views, ids: ids,
			functions: functions, records: records, settings: settings, models: models}).serveUndelete(w, r) { // dropped.go, #1460
			return
		}
		if serveUnserved(w, r) { // unserved.go, #1200
			return
		}
		if buffers.serveClock(w, r, next) { // streamingbuffer.go, #1370
			return
		}
		buffers.flushDue(next, r)               // streamingbuffer.go, #1273
		if serveServiceAccount(w, r, numbers) { // datasetupdate.go, #1205
			return
		}
		if (front{next: next, records: records, policies: policies, functions: functions, configs: configs}).serveIAM(w, r, iam) { // iam.go, #1231
			return
		}
		if r.Method == http.MethodDelete {
			w = &noContentWriter{ResponseWriter: w} // nocontent.go, #1236
		}
		if key := deletedIAMKey(r); key != "" {
			// A table's or routine's policy goes with it (iam.go, #1231).
			sw := &statusWriter{ResponseWriter: w}
			w = sw
			defer func() {
				if sw.status/100 == 2 {
					iam.drop(key)
				}
			}()
		}
		if serveCustomConstraints(w, r, next) { // customconstraints.go, #1895
			return
		}
		if (front{next: next, records: records, policies: policies}).serveRowPolicies(w, r) { // rowpolicies.go, #1218
			return
		}
		if (front{next: next, records: records, models: models, buffers: buffers}).serveModels(w, r) { // models.go, #1465
			return
		}
		if tableIDsMayChange(r) {
			defer ids.change()() // tableids.go, #1063
		}
		if j := jobsRoute.FindStringSubmatch(r.URL.EscapedPath()); j != nil && r.Method == http.MethodGet && j[3] == "jobs" &&
			!strings.HasPrefix(r.URL.EscapedPath(), "/upload/") {
			// jobs.list: the failures the front gave (failed) and the
			// front's own jobs (own, #957) make the whole list; the times,
			// paging and filters BigQuery gives it (records, #971, #972)
			// cut it to the page asked for; only then are the
			// configurations the emulator leaves out read (configs, #958),
			// since that can mean a jobs.get per job, and the client's text
			// of the jobs the front changed put in them (texts). Reading
			// configurations before paging read every job of the project,
			// the front's own check queries too, and outlasted a client
			// (landing run 36437541734).
			listJobs(r).write(w)
			return
		}
		if j := jobActionRoute.FindStringSubmatch(r.URL.EscapedPath()); j != nil {
			project := projectOf("/" + j[2])
			if serveInternalJob(w, r, project, j[3]) { // internaljobs.go, #1555
				return
			}
			if id, err := url.PathUnescape(j[3]); err == nil {
				defer jobRows.noteMade(project, id) // jobstable.go, #1528
			}
			if own.serveJobAction(w, r, project, j[3], j[4]) {
				return
			}
			if j[4] == "cancel" && r.Method == http.MethodPost {
				records.serveJob(w, project, true, func(w http.ResponseWriter) { next.ServeHTTP(w, r) })
				return
			}
		}
		if j := jobsRoute.FindStringSubmatch(r.URL.EscapedPath()); j != nil && strings.HasPrefix(r.URL.EscapedPath(), "/upload/") &&
			r.URL.Query().Get("uploadType") == "resumable" && (r.Method == http.MethodPost || r.Method == http.MethodPut) {
			f := front{next: next, base: j[1] + "/projects/" + j[2], failed: failed, uploads: uploads, texts: texts, storage: storage, storageHost: storageHost,
				configs: configs, jobs: own, records: records, functions: functions, buffers: buffers, linked: linked, settings: settings}
			f.resumable(w, r)
			return
		}
		if j := jobsRoute.FindStringSubmatch(r.URL.EscapedPath()); j != nil && r.Method == http.MethodPost {
			// Reads go to the REST path, never the upload one.
			f := front{next: next, base: j[1] + "/projects/" + j[2], failed: failed, texts: texts, storage: storage, storageHost: storageHost,
				configs: configs, jobs: own, records: records, functions: functions, views: views, ids: ids, policies: policies,
				listJobs: listJobs, iam: iam, buffers: buffers, settings: settings, jobsTable: jobRows, newest: newest, open: open,
				resourceManager: o.resourceManager, tables: tables, linked: linked, hubs: hubs, icebergs: icebergs, dropped: dropped, models: models,
				onnx: o.onnx, tfconvert: o.tfconvert, spark: o.spark, vertexai: o.vertexai, timesfm: o.timesfm, connections: connections, numbers: numbers, objects: objects,
				cdcStreams: o.cdcStreams, reservations: reservations, sinks: o.sinks}
			if j[3] == "jobs" {
				f.withDefaultJobKey(w, r, func(w http.ResponseWriter) { f.insertJob(w, r) }) // #1456, defaultjobkey.go
			} else {
				withInfinities(w, r, func(w http.ResponseWriter) { f.query(w, r) }) // #1077, #1101
			}
			f.syncJobsTableSoon(r) // jobstable.go, #1419
			return
		}
		if j := jobRoute.FindStringSubmatch(r.URL.EscapedPath()); j != nil && r.Method == http.MethodGet {
			project := projectOf("/" + j[2])
			if serveInternalJob(w, r, project, j[4]) { // internaljobs.go, #1555
				return
			}
			if j[3] == "jobs" && own.serveJobAction(w, r, project, j[4], "") {
				return
			}
			if j[3] == "queries" && own.failedJobResults(w, project, j[4]) { // #1397, failedjobs.go
				return
			}
			serve := func(w http.ResponseWriter) {
				texts.serveJob(w, project, j[4], func(w http.ResponseWriter) { failed.getJob(next, w, r, project, j[4], j[3] == "queries") })
			}
			if j[3] == "jobs" {
				records.serveJob(w, project, false, serve) // #971
				return
			}
			withInfinities(w, r, serve) // jobs.getQueryResults, #1077, #1101
			return
		}
		if m := routinesRoute.FindStringSubmatch(r.URL.EscapedPath()); m != nil && (r.Method == http.MethodPost || r.Method == http.MethodGet) {
			f := front{next: next, base: m[1] + "/projects/" + m[2], functions: functions, records: records, configs: configs, buffers: buffers}
			if r.Method == http.MethodPost {
				f.insertRoutine(w, r, projectOf(f.base)) // #1001
				return
			}
			if ds, err := url.PathUnescape(m[3]); err == nil {
				f.listRoutines(w, r, projectOf(f.base), ds) // #1177
				return
			}
		}
		if m := routineRoute.FindStringSubmatch(r.URL.EscapedPath()); m != nil {
			f := front{next: next, base: m[1] + "/projects/" + m[2], functions: functions, records: records, configs: configs, buffers: buffers}
			ds, err1 := url.PathUnescape(m[3])
			id, err2 := url.PathUnescape(m[4])
			if err1 == nil && err2 == nil {
				f.serveRoutine(w, r, projectOf(f.base), ds, id) // #1177
				return
			}
		}
		m := route.FindStringSubmatch(r.URL.EscapedPath())
		if m == nil {
			next.ServeHTTP(w, r)
			return
		}
		prefix, project := m[1], m[2]
		dataset, err1 := url.PathUnescape(m[3])
		table, err2 := url.PathUnescape(m[4])
		if err1 != nil || err2 != nil {
			next.ServeHTTP(w, r)
			return
		}
		f := front{next: next, base: prefix + "/projects/" + project, failed: failed, records: records, views: views, ids: ids, policies: policies,
			buffers: buffers, tables: tables, linked: linked, hubs: hubs, settings: settings, icebergs: icebergs, storageHost: storageHost,
			dropped: dropped, iam: iam, functions: functions, models: models, open: open, // functions, models: #1483, droppedroutines.go; open: purge.go
			storage: storage, connections: connections, numbers: numbers, objects: objects, resourceManager: o.resourceManager} // #1783, objecttables.go
		if f.serveHubWriter(w, r, dataset, func(w http.ResponseWriter, r *http.Request) { // #1960, hublinks.go
			datasetInsertLocation(r, settings.defaultLocation(projectOf(f.base)))
			datasetInsertDefaults(r, settings, projectOf(f.base))
			f.insertDataset(w, r)
		}) {
			return
		}
		if _, hub := f.hubLink(dataset); hub && r.Method == http.MethodDelete && m[4] == "" && !strings.HasSuffix(r.URL.EscapedPath(), "/tables") {
			f.deleteHubLinked(w, r, dataset) // #1960: deleting a linked dataset is not a write into it
			return
		}
		if f.serveLinkedWriter(w, r, m[3], func(w http.ResponseWriter, r *http.Request) { // #1423, loglinks.go
			if r.Method == http.MethodPost {
				datasetInsertLocation(r, settings.defaultLocation(projectOf(f.base)))
				datasetInsertDefaults(r, settings, projectOf(f.base)) // #1417, projectdefaults.go
				f.insertDataset(w, r)
				return
			}
			if r.Method == http.MethodDelete && r.Header.Get(PurgeHeader) != "" {
				// A purge's deletes carry the linked writer's header too,
				// so a linked dataset can go (cmd/cloudburrow's
				// bigqueryResetter): each was sent straight to the engine,
				// and the dataset's routines, models and row access
				// policies outlived the purge (#1781).
				f.deleteDatasetPurging(w, r, dataset)
				return
			}
			next.ServeHTTP(w, r)
		}) {
			return
		}
		if what := linkedRequestWhat(r.Method, m[4], m[5]); m[3] != "" && what != "" && f.refuseLinkedWrite(w, r, dataset, what) { // #1423, loglinks.go
			return
		}
		if f.serveHubRead(w, r, dataset, table, m[5]) { // #1960, hublinks.go
			return
		}
		if r.Method == http.MethodDelete && m[3] != "" && m[4] == "" && !strings.HasSuffix(r.URL.EscapedPath(), "/tables") {
			// A dataset's models go with it, and keep one without
			// deleteContents (models.go, #1465).
			if len(models.list(projectOf(f.base), dataset)) > 0 && r.URL.Query().Get("deleteContents") != "true" {
				writeError(w, http.StatusBadRequest, "resourceInUse", fmt.Sprintf("Dataset %s:%s is still in use", projectOf(f.base), dataset))
				return
			}
			// deleteDatasetKeeping (below) keeps them with the dataset and
			// drops them (#1483, droppedroutines.go).
		}
		switch {
		case m[4] != "" && strings.Contains(table, "$") && strings.Index(table, "$") > 0 && (m[5] == "" || m[5] == "data"):
			f.servePartition(w, r, dataset, table, m[5]) // #1273, partitionreads.go
		case r.Method == http.MethodPost && m[3] == "":
			datasetInsertLocation(r, settings.defaultLocation(projectOf(f.base))) // #1371, location.go; #1375
			datasetInsertDefaults(r, settings, projectOf(f.base))                 // #1417, projectdefaults.go
			f.insertDataset(w, r)
		case r.Method == http.MethodGet && m[3] == "":
			f.listDatasets(w, r) // #1371, location.go
		case r.Method == http.MethodPost && m[3] != "" && m[4] == "" && f.insertObjectTable(w, r, dataset): // #1783, objecttables.go
		case r.Method == http.MethodPost && m[3] != "" && m[4] == "":
			f.insertIcebergTable(w, r, dataset) // #1427, iceberg.go
		case (r.Method == http.MethodPut || r.Method == http.MethodPatch) && m[3] != "" && m[4] == "" && !strings.HasSuffix(r.URL.EscapedPath(), "/tables"):
			f.updateDataset(w, r, dataset) // #1205, datasetupdate.go
		case r.Method == http.MethodGet && m[3] != "" && m[4] == "" && !strings.HasSuffix(r.URL.EscapedPath(), "/tables"):
			f.getDataset(w, r, dataset) // #1205, the front's etag
		case (r.Method == http.MethodPut || r.Method == http.MethodPatch) && m[4] != "" && m[5] == "":
			f.insertTable(w, r, dataset, table, true)
		case r.Method == http.MethodGet && m[4] != "" && m[5] == "" && f.serveObjectTableGet(w, r, dataset, table): // #1783, objecttables.go
		case r.Method == http.MethodGet && m[4] != "" && m[5] == "":
			f.withModified(w, r, dataset, table, func(w http.ResponseWriter) { f.getTablePrivacy(w, r, dataset, table) }) // #1014, #1002, #2105, #1589 privacybudget.go
		case r.Method == http.MethodGet && m[3] != "" && m[4] == "" && strings.HasSuffix(r.URL.EscapedPath(), "/tables"):
			if !f.objects.any() {
				f.listTables(w, r, dataset) // #1002, snapshots.go
				break
			}
			rec := newRecorder()
			f.listTables(rec, r, dataset)
			if rec.status == 0 || rec.status == http.StatusOK { // #1783: object tables are EXTERNAL
				b := f.listedObjectTables(dataset, rec.body.Bytes())
				rec.body.Reset()
				rec.body.Write(b)
				rec.header.Del("Content-Length")
			}
			rec.copyTo(w)
		case r.Method == http.MethodPost && m[5] == "insertAll" && f.objects.any() && f.isObjectTable(r, dataset, table): // #1783
			writeError(w, http.StatusBadRequest, "invalid", readOnlyObjectTable(projectOf(f.base), dataset, table))
		case r.Method == http.MethodPost && m[5] == "insertAll":
			f.insertAll(w, r, dataset, table)
		case r.Method == http.MethodGet && m[5] == "data":
			f.listTableData(w, r, dataset, table) // #1015
		case r.Method == http.MethodDelete && m[4] != "" && m[5] == "" && f.tables.watched(streamKey(projectOf(f.base), dataset, table)):
			f.deleteWatched(w, r, dataset, table) // #1390, materializedviews.go
		case r.Method == http.MethodDelete && m[4] != "" && m[5] == "":
			f.deleteTableKeeping(w, r, dataset, table) // #1460, dropped.go
		case r.Method == http.MethodDelete && m[3] != "" && m[4] == "" && !strings.HasSuffix(r.URL.EscapedPath(), "/tables") && r.Header.Get(PurgeHeader) != "":
			f.deleteDatasetPurging(w, r, dataset) // #1540, purge.go
		case r.Method == http.MethodDelete && m[3] != "" && m[4] == "" && !strings.HasSuffix(r.URL.EscapedPath(), "/tables"):
			f.deleteDatasetKeeping(w, r, dataset) // #1460, dropped.go
		default:
			next.ServeHTTP(w, r)
		}
	})
	// Per-project IAM of a caller with a token the instance minted
	// (iamcheck.go, #1767).
	iamChecks := &iamState{policies: iam}
	if o.stateDir != "" {
		iamChecks.keepCreators(jobCreatorsStateFile(o.stateDir), o.logf) // iamcheck.go, #1780
	}
	if o.restarts != nil {
		o.restarts.onRestart(iamChecks.resetCreators)
	}
	engine := next
	// The whole front, which a continuous query's runs go through
	// (continuousjob.go, #2193).
	var whole http.Handler
	defer func() { cqRegistry.rest = whole }()
	whole = gate.client(methodOverride(gunzipRequests(iamChecks.handler(engine, async.handler(known.client(withRequestReads(jobErrors(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { // #1581, errorcodes.go; #1582, engineerrors.go
		buffers.syncPending(next, r) // #1513: the clock a restarted front kept
		// The files of the tables for Apache Iceberg whose rows the
		// request changed are written before it is answered; a failure is
		// its answer (#1427, iceberg.go).
		if icebergs.any() && (r.Method != http.MethodGet || strings.Contains(r.URL.Path, "/jobs/") || strings.Contains(r.URL.Path, "/queries/")) {
			rec := newRecorder()
			if !serveJobLocations(rec, r, next, settings, func(w http.ResponseWriter) { inner.ServeHTTP(w, r) }) {
				inner.ServeHTTP(rec, r)
			}
			status, why := icebergs.syncAll(r, func(base string) front {
				return front{next: next, base: base, ids: ids, storageHost: storageHost, icebergs: icebergs}
			})
			if status != 0 && (rec.status == 0 || rec.status/100 == 2) {
				writeError(w, status, why.Reason, why.Message)
				return
			}
			rec.copyTo(w)
			return
		}
		// Every job the front answers has a location (#1371, location.go).
		if !serveJobLocations(w, r, next, settings, func(w http.ResponseWriter) { inner.ServeHTTP(w, r) }) {
			inner.ServeHTTP(w, r)
		}
	}), next, settings, failed))))))))
	return whole
}

// methodOverride serves a POST that names another method in its
// X-HTTP-Method-Override header as a request of that method, as Google's
// APIs do (cloud.google.com/apis/docs/http, "HTTP method override"): the
// Java clients' google-http-client sends every PATCH so (its
// HttpURLConnection has no PATCH), and the emulator honours the header
// (its methodOverrideMiddleware) while the front routed on the POST, so a
// Java tables.patch skipped the front's checks and carried out none of
// them: one adding columns changed the table's metadata and not the
// engine's table, whose inserts of the new columns then failed "Column
// ... is not present" (#2256, PubSub_CDC_to_BigQuery's BigQueryMapper).
func methodOverride(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m := strings.ToUpper(strings.TrimSpace(r.Header.Get("X-HTTP-Method-Override"))); r.Method == http.MethodPost && m != "" {
			r2 := r.Clone(r.Context())
			r2.Method = m
			r2.Header.Del("X-HTTP-Method-Override")
			next.ServeHTTP(w, r2)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// gunzipRequests serves a request whose body is gzip-compressed
// (Content-Encoding: gzip, which Google's APIs accept and the Java
// clients send for every JSON body, as google-api-client does by default)
// as the same request uncompressed, so the front checks and answers it
// as it does any other: without it, the checks that read a body (an
// extract job's format, a load's schema, #2215) passed a compressed one
// to the engine unread. A body that is not valid gzip is 400.
func gunzipRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Content-Encoding")), "gzip") || r.Body == nil || r.Body == http.NoBody {
			next.ServeHTTP(w, r)
			return
		}
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			writeError(w, http.StatusBadRequest, "parseError", "The request body is not valid gzip: "+err.Error())
			return
		}
		r2 := r.Clone(r.Context())
		r2.Body = struct {
			io.Reader
			io.Closer
		}{zr, r.Body}
		r2.ContentLength = -1
		r2.Header.Del("Content-Encoding")
		r2.Header.Del("Content-Length")
		next.ServeHTTP(w, r2)
	})
}

// now is the instance's clock (#1487): the front's, which the CloudBurrow
// extension clock:advance moves and the engine follows (streamingbuffer.go).
// Every time the front reports is read from it.
func (f front) now() time.Time { return f.buffers.clock() }

type front struct {
	next http.Handler
	// icebergs are the BigQuery tables for Apache Iceberg (iceberg.go,
	// #1427), or nil.
	icebergs *icebergTables
	// tables are the table settings the front keeps, and the tables whose
	// reads it checks (tableoptions.go, #1390), or nil.
	tables *tableSettings
	// base is the path up to and including the project, as the client sent
	// it: reads the front makes go to the same prefix.
	base string
	// failed are the jobs the front reports failed (autodetectLoad).
	failed *jobFailures
	// uploads are the resumable uploads in progress (resumable).
	uploads *uploadSessions
	// storage reads the instance's Cloud Storage (gcsload.go), or is nil.
	storage *storageReader
	// storageHost is that Cloud Storage as host:port, or "" (extractJob).
	storageHost string
	// texts are the jobs whose text the front changed (jobTexts).
	texts *jobTexts
	// configs are the configurations of the jobs sent (jobConfigs, #958).
	configs *jobConfigs
	// jobs are the jobs the front carried out itself (frontJobs, #957).
	jobs *frontJobs
	// records are the jobs' times and the front's own queries
	// (jobRecords, #971, #972).
	records *jobRecords
	// functions are the functions CREATE FUNCTION statements may have
	// made (knownFunctions, #990).
	functions *knownFunctions
	// views are the client's texts of the views' queries (viewTexts,
	// #1014).
	views *viewTexts
	// ids are the table IDs of every dataset (tableIDs, #1063), or nil.
	ids *tableIDs
	// buffers are the streaming buffers of ingestion-time partitioned
	// tables (streamingbuffer.go, #1273), or nil.
	buffers *streamBuffers
	// cdcStreams are the tables receiving change data capture, whose
	// mutating DML is refused (storagewritecdc.go, #2003), or nil.
	cdcStreams *cdcStreams
	// policies are the tables' row access policies (rowpolicies.go,
	// #1218), or nil.
	policies *rowPolicies
	// listJobs answers jobs.list for a GET of a project's jobs, decoded
	// (joblisting.go), the records INFORMATION_SCHEMA.JOBS reads
	// (infoschemajobs.go, #1275), or is nil.
	listJobs func(*http.Request) jobListing
	// iam are the tables' and routines' IAM policies (iam.go, #1231),
	// which OBJECT_PRIVILEGES reads (#1355), or nil.
	iam *iamPolicies
	// settings are the projects' options, default_location
	// (projectoptions.go, #1375), or nil.
	settings *projectOptions
	// jobsTable is the table of INFORMATION_SCHEMA.JOBS rows
	// (jobstable.go, #1378), or nil.
	jobsTable *jobsTable
	// newest are the last job the engine listed of each project
	// (joblisting.go, #1633), or nil.
	newest *newestJobs
	// open are the engine's jobs not DONE of each project (jobsopen.go,
	// #1633), or nil.
	open *openJobs
	// resourceManager is the instance's Resource Manager, which
	// JOBS_BY_FOLDER and JOBS_BY_ORGANIZATION read the project's ancestry
	// from (infoschemahierarchy.go, #1392), or "".
	resourceManager string
	// linked are the Log Analytics linked datasets, read-only to clients
	// (loglinks.go, #1423), or nil.
	linked *linkedDatasets
	// hubs are the Analytics Hub linked datasets (hublinks.go, #1960), or
	// nil.
	hubs *hubLinks
	// dropped are the deleted tables and datasets kept for their time
	// travel window (dropped.go, #1460), or nil.
	dropped *droppedStore
	// models are the BigQuery ML models (models.go, #1465), or nil.
	models *bqModels
	// onnx runs imported ONNX models (modelonnx.go, #1711): the runner
	// of the onnx build's CLI, or nil, and every ONNX model is 501.
	onnx onnxRunner
	// tfconvert converts imported TENSORFLOW models to TensorFlow Lite
	// (modeltensorflow.go, #1775): the CLI's converter, or nil, and every
	// TENSORFLOW model is 501.
	tfconvert tfConverter
	// spark runs stored procedures for Apache Spark (sparkprocs.go,
	// #2104): the CLI's runner, or nil, and every one is 501.
	spark sparkRunner
	// vertexai is the instance's local Vertex AI endpoint (http://host:port),
	// which remote models run on (modelremote.go, #1760), or "".
	vertexai string
	// timesfm is the instance's TimesFM broker (http://host:port), which
	// AI.FORECAST, AI.DETECT_ANOMALIES and AI.EVALUATE run on
	// (aiforecast.go, #2293), or "".
	timesfm string
	// connections and numbers are the Connection API's connections and
	// the project numbers that key them (connections.go), which a remote
	// model names.
	connections *bqConnections
	// objects are the object tables (objecttables.go, #1783), or nil.
	objects *objectTables
	numbers *projectNumbers
	// reservations are the Reservation API's (reservations.go, #2193),
	// whose CONTINUOUS assignments continuous queries run on; sinks the
	// instance's Pub/Sub, Bigtable and Spanner they export to
	// (continuousexport.go).
	reservations *bqReservations
	sinks        continuousSinks
}

// Option is an option of Wrap.
type Option func(*options)

type options struct {
	storage string
	// storagePublic is the address clients reach that Cloud Storage at
	// (http://host:port), which signed URLs name (signedurls.go, #1786).
	storagePublic string
	// restarts watches the emulator restart (restart.go, #1016).
	restarts *emulatorWatch
	// configs are the configurations of the jobs the emulator ran
	// (jobConfigs, #958).
	configs *jobConfigs
	// jobs are the jobs the front carried out itself (frontJobs, #957).
	jobs *frontJobs
	// records are the jobs' times and the front's own queries
	// (jobRecords, #971, #972).
	records *jobRecords
	// ids are the table IDs of every dataset, shared with the Storage
	// Read front (tableIDs, #1063).
	ids *tableIDs
	// policies are the row access policies, shared with the Storage Read
	// front (rowpolicies.go, #1218).
	policies *rowPolicies
	// hubs are the Analytics Hub linked datasets, shared with the Storage
	// Read front (hublinks.go, #1960, #1989).
	hubs *hubLinks
	// cdcStreams are the tables receiving change data capture through
	// the Storage Write API, shared with it (storagewritecdc.go, #2003).
	cdcStreams *cdcStreams
	// stateDir is where the front keeps what a restart of its own must
	// not lose (functionstate.go); empty: memory alone. logf logs.
	stateDir string
	logf     func(string, ...any)
	// streamTimes is whether a table that is not partitioned streams
	// as a partitioned one does, keeping its rows' stream time for DML
	// (streamingbuffer.go, #1370): the engine behind the front has the
	// column (bigquery-emulator patch 0018).
	streamTimes bool
	// resourceManager is the instance's Resource Manager
	// (http://host:port), or "" (infoschemahierarchy.go, #1392).
	resourceManager string
	// onnx runs imported ONNX models, or nil (modelonnx.go, #1711).
	onnx onnxRunner
	// tfconvert converts imported TENSORFLOW models, or nil
	// (modeltensorflow.go, #1775).
	tfconvert tfConverter
	// spark runs stored procedures for Apache Spark, or nil (sparkprocs.go,
	// #2104).
	spark sparkRunner
	// vertexai is the local Vertex AI endpoint remote models run on, or ""
	// (modelremote.go, #1760).
	vertexai string
	// timesfm is the instance's TimesFM broker the TimesFM functions run
	// on, or "" (aiforecast.go, #2293).
	timesfm string
	// sinks are the instance's Pub/Sub, Bigtable and Spanner, which
	// continuous queries export to (continuousexport.go, #2193).
	sinks continuousSinks
}

// WithStorage gives the front the instance's Cloud Storage JSON API, at
// endpoint (http://host:port), to read a load's gs:// URIs from (#944) and
// look an extract job's bucket up in (#939).
func WithStorage(endpoint string) Option {
	return func(o *options) { o.storage = endpoint }
}

// WithStoragePublic gives the front the address clients reach the
// instance's Cloud Storage at (http://host:port), which the signed URLs
// of EXTERNAL_OBJECT_TRANSFORM name (#1786).
func WithStoragePublic(endpoint string) Option {
	return func(o *options) { o.storagePublic = endpoint }
}

// readBody reads r's body and puts it back, so it can still be forwarded.
func readBody(r *http.Request) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	_ = r.Body.Close()
	if err != nil {
		return nil, err
	}
	if len(b) > maxBody {
		return nil, errors.New("request body is too large")
	}
	setBody(r, b)
	return b, nil
}

func setBody(r *http.Request, b []byte) {
	r.Body = io.NopCloser(bytes.NewReader(b))
	r.ContentLength = int64(len(b))
	r.Header.Del("Content-Length")
}

// decode reads r's JSON body into v and returns the body. A body the front
// cannot read as JSON, or a compressed one, is not checked: it is forwarded
// as it is, so the emulator's answer to it is unchanged.
func decode(r *http.Request, v any) ([]byte, bool) {
	if r.Header.Get("Content-Encoding") != "" {
		return nil, false
	}
	b, err := readBody(r)
	if err != nil {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	return b, dec.Decode(v) == nil
}

func (f front) insertDataset(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DatasetReference struct {
			DatasetID string `json:"datasetId"`
		} `json:"datasetReference"`
		Location string `json:"location"`
	}
	raw, ok := decode(r, &body)
	if !ok {
		f.next.ServeHTTP(w, r)
		return
	}
	id := body.DatasetReference.DatasetID
	if msg := checkDatasetID(id); msg != "" {
		writeError(w, http.StatusBadRequest, "invalid", msg)
		return
	}
	// gcp.resourceLocations (#1890), asked of the host whatever
	// --iam-enforcement: a dataset is created only where the constraint
	// allows (its location, the default US filled in above), 412
	// FAILED_PRECONDITION with Google's documented message.
	if p := projectOf(f.base); p != "" {
		if err := orgpolicy.CheckLocations(r.Context(), "projects/"+p, "projects/"+p, body.Location); err != nil {
			writeError(w, http.StatusPreconditionFailed, "conditionNotMet", err.Error())
			return
		}
	}
	if f.refuseCustomDatasetCreate(w, r, raw) { // customconstraints.go, #1895
		return
	}
	if msg := datasetCollationRefused(raw); msg != "" { // #1508, collationddl.go
		writeError(w, http.StatusBadRequest, "invalid", msg)
		return
	}
	// The emulator answers an existing dataset with 500 "dataset ... is
	// already created" (measured); BigQuery answers 409.
	if status, _ := f.get(r, "/datasets/"+url.PathEscape(id)); status == http.StatusOK {
		writeError(w, http.StatusConflict, "duplicate", "Already Exists: Dataset "+projectOf(f.base)+":"+id)
		return
	}
	if b, ok := withDefaultAccess(raw); ok {
		setBody(r, b)
	}
	f.next.ServeHTTP(w, r)
}

// defaultDatasetAccess is the access list BigQuery gives a dataset created
// without one: the project's readers, writers and owners, by their special
// groups. BigQuery adds the creator too, as an OWNER by userByEmail; a
// local caller has no identity, so that entry is left out. The emulator
// gives such a dataset no access at all, and Terraform's
// google_bigquery_dataset_iam_* resources, which read the access list as the
// dataset's policy, crash on its absence (#1304).
var defaultDatasetAccess = json.RawMessage(`[{"role":"WRITER","specialGroup":"projectWriters"},` +
	`{"role":"OWNER","specialGroup":"projectOwners"},{"role":"READER","specialGroup":"projectReaders"}]`)

// withDefaultAccess returns a datasets.insert body with BigQuery's default
// access list when it names none, and false when it names one or is not a
// JSON object.
func withDefaultAccess(body []byte) ([]byte, bool) {
	var content map[string]json.RawMessage
	if json.Unmarshal(body, &content) != nil || content == nil {
		return nil, false
	}
	if a, ok := content["access"]; ok && !bytes.Equal(bytes.TrimSpace(a), []byte("null")) {
		return nil, false
	}
	content["access"] = defaultDatasetAccess
	b, err := json.Marshal(content)
	return b, err == nil
}

// wireJobsTable tells rows, the table of JOBS rows, of the jobs its background
// sync lists again (#1528): each job timed, each script's jobs, the
// front's own, and each job whose text the front changed, which it adds
// once the engine has the job, so that a sync may have written its row
// without it (#1617).
func wireJobsTable(texts *jobTexts, records *jobRecords, own *frontJobs, rows *jobsTable) {
	records.made, own.made, texts.made = rows.noteMade, rows.noteMade, rows.noteMade
}

// insertTableChecked checks tables.insert's body, or with update, tables.update's
// and tables.patch's, whose table ID is in the path. A table made with a
// FLOAT field is made through createTable (#1000, floattype.go).
//
// A tables.update or tables.patch of table is then carried out through
// updateTable (#1009, #1010, #1054, tablepatch.go).
func (f front) insertTableChecked(w http.ResponseWriter, r *http.Request, dataset, table string, update bool) {
	var body struct {
		TableReference *struct {
			TableID string `json:"tableId"`
		} `json:"tableReference"`
		Schema *tableSchema `json:"schema"`
		View   *struct {
			Query        string `json:"query"`
			UseLegacySQL *bool  `json:"useLegacySql"`
		} `json:"view"`
		MaterializedView *struct {
			Query string `json:"query"`
		} `json:"materializedView"`
	}
	raw, ok := decode(r, &body)
	if !ok {
		f.next.ServeHTTP(w, r)
		return
	}
	if code, reason, msg := tableCollationRefusal(raw); code != 0 { // #1508, collationddl.go
		writeError(w, code, reason, msg)
		return
	}
	raw = legacyTableTypes(r, raw, body.Schema) // #1034, typenames.go
	raw = withoutBudgetRemaining(r, raw)        // #1589, privacybudget.go
	// #1589, privacypolicy.go: one privacy method, never switched on a view.
	if msg := f.restPolicyRefusal(r, dataset, table, raw, update); msg != "" {
		writeError(w, http.StatusBadRequest, "invalid", msg)
		return
	}
	if !update && body.View == nil && body.MaterializedView == nil {
		raw = f.defaultTableKey(r, dataset, raw)       // #1417, projectdefaults.go
		raw = f.defaultTableCollation(r, dataset, raw) // #1459, collation.go
	}
	if !update {
		id := ""
		if body.TableReference != nil {
			id = body.TableReference.TableID
		}
		if msg := checkTableID(id); msg != "" {
			writeError(w, http.StatusBadRequest, "invalid", msg)
			return
		}
		if msg := externalSchemaMissing(raw); msg != "" { // #2368, schemaless.go
			writeError(w, http.StatusBadRequest, "invalid", msg)
			return
		}
	}
	if body.Schema != nil {
		if msg := checkSchema(body.Schema.Fields, ""); msg != "" {
			writeError(w, http.StatusBadRequest, "invalid", msg)
			return
		}
	}
	// A view's columns, and a materialized view's, are its query's
	// (#916): the emulator made a view whose query gave a column `w!`
	// (measured). The query is run alone to read them, as a CREATE VIEW's
	// is; one that cannot run is left to the emulator, which refuses it
	// (measured: 400 "Table not found"). A legacy SQL view is not read:
	// the emulator parses every view as GoogleSQL (measured: a legacy
	// view's [ds.t] was a syntax error).
	var viewQuery string
	switch {
	case body.View != nil && (body.View.UseLegacySQL == nil || !*body.View.UseLegacySQL):
		viewQuery = body.View.Query
	case body.MaterializedView != nil:
		viewQuery = body.MaterializedView.Query
	}
	if msg := unqualifiedViewTable(viewQuery); msg != "" { // #1035, viewnames.go
		writeError(w, http.StatusBadRequest, "invalid", msg)
		return
	}
	if strings.TrimSpace(viewQuery) != "" {
		if msg, _ := f.ctasColumns(r, queryOptions{}, viewQuery); msg != "" {
			writeError(w, http.StatusBadRequest, "invalid", msg)
			return
		}
	}
	if !update && body.MaterializedView != nil && body.View == nil { // #1390, materializedviews.go
		f.insertMV(w, r, dataset, raw)
		return
	}
	if bytes.Contains(raw, []byte(`"requirePartitionFilter"`)) || bytes.Contains(raw, []byte(`"privacyPolicy"`)) { // #1390, tableoptions.go; #1426, privacypolicy.go
		key := table
		if body.TableReference != nil && key == "" {
			key = body.TableReference.TableID
		}
		f.tables.watchTable(streamKey(projectOf(f.base), dataset, key))
	}
	if !update && body.View == nil && body.MaterializedView == nil && body.Schema != nil &&
		f.createTableFloat64(w, r, dataset, raw, body.Schema.Fields) {
		return
	}
	if update {
		f.updateTable(w, r, dataset, table, raw, body.Schema)
		return
	}
	f.next.ServeHTTP(w, r)
}

// insertRequest is the part of a TableDataInsertAllRequest the checks read.
// What is forwarded is what the client sent, less any row or unknown field
// the front drops.
// https://cloud.google.com/bigquery/docs/reference/rest/v2/tabledata/insertAll
type insertRequest struct {
	SkipInvalidRows     bool `json:"skipInvalidRows"`
	IgnoreUnknownValues bool `json:"ignoreUnknownValues"`
	Rows                []struct {
		InsertID string         `json:"insertId,omitempty"`
		JSON     map[string]any `json:"json"`
	} `json:"rows"`
}

// insertErrorEntry is one element of a TableDataInsertAllResponse's
// insertErrors.
type insertErrorEntry struct {
	Index  int        `json:"index"`
	Errors []rowError `json:"errors"`
}

type insertResponse struct {
	Kind         string             `json:"kind"`
	InsertErrors []insertErrorEntry `json:"insertErrors,omitempty"`
}

func (f front) insertAll(w http.ResponseWriter, r *http.Request, dataset, table string) {
	// The pseudo-columns of streamed rows are the front's to name
	// (streamingbuffer.go, #1624), never a client's.
	r.Header.Del(streamColumnsHeader)
	// The whole request is decoded to find its rows, and re-encoded with
	// the rest of its fields (templateSuffix, traceId) as they came.
	var raw map[string]json.RawMessage
	body, ok := decode(r, &raw)
	var req insertRequest
	if ok {
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		ok = dec.Decode(&req) == nil
	}
	if !ok {
		f.next.ServeHTTP(w, r)
		return
	}
	if f.refuseSnapshotWrite(w, r, dataset, table, "tabledata.insertAll") { // #1002, snapshots.go
		return
	}
	if f.tables != nil { // #1778, autoembed.go
		rows := make([]map[string]any, len(req.Rows))
		for i, row := range req.Rows {
			rows[i] = row.JSON
		}
		if msg := f.refuseGeneratedRows(projectOf(f.base), dataset, table, rows); msg != "" {
			writeError(w, http.StatusBadRequest, "invalid", msg)
			return
		}
	}

	// A partition decorator, and an ingestion-time partitioned table's
	// streaming buffer (#1273, streamingbuffer.go).
	base, dec, decorated := decorated(table)
	status, got := f.get(r, "/datasets/"+url.PathEscape(dataset)+"/tables/"+url.PathEscape(base))
	if status != http.StatusOK {
		if decorated {
			writeError(w, http.StatusNotFound, "notFound", "Not found: Table "+projectOf(f.base)+":"+dataset+"."+base)
			return
		}
		// Not found, or the emulator failing: forward, so the client gets
		// the emulator's own answer to the insert.
		f.next.ServeHTTP(w, r)
		return
	}
	var meta struct {
		Schema tableSchema `json:"schema"`
		// DefaultRoundingMode rounds the rows' NUMERIC and BIGNUMERIC
		// values (#1401, decimalrows.go).
		DefaultRoundingMode string `json:"defaultRoundingMode"`
	}
	if err := json.Unmarshal(got, &meta); err != nil {
		f.next.ServeHTTP(w, r)
		return
	}
	var pm partitionMeta
	streamed := false
	if json.Unmarshal(got, &pm) == nil && (pm.TimePartitioning != nil || pm.RangePartitioning != nil) && f.buffers != nil &&
		(pm.ingestion() || !decorated) {
		// A table partitioned by a column streams into its buffer too
		// (#1273, streamingbuffer.go).
		streamed = true
	} else if ok := json.Unmarshal(got, &pm) == nil; ok && pm.TimePartitioning == nil && pm.RangePartitioning == nil &&
		f.buffers != nil && f.buffers.stamp && !decorated && len(raw["templateSuffix"]) == 0 && plainTable(got) &&
		!hasRangeField(pm.Schema.Fields) {
		// Any other table streams as a partitioned one does, so its rows
		// keep their stream time, which DML reads (#1370,
		// streamingbuffer.go). Not one with a RANGE column, which the
		// emulator's tables.insert cannot make a scratch copy of, should a
		// stream need one: its rows stream straight in, held from DML only
		// while in the buffer.
		streamed = true
	}
	if decorated && !pm.ingestion() {
		name := projectOf(f.base) + ":" + dataset + "." + table
		if _, code, msg := partitionFilter(pm, dec, name); code != 0 {
			writeError(w, code, reasonOf(code, "invalid"), msg)
			return
		}
		// "Streaming using a partition decorator is only supported for
		// daily partitioned tables", where it overrides the "date
		// inference" of an ingestion-time partitioned table
		// (streaming-data-into-bigquery); a row of a table partitioned by
		// a column or an integer range is in the partition its column
		// gives, and a decorator of one is refused (#1458). UNVERIFIED
		// (docs re-read 2026-11-30: the page, the tabledata.insertAll
		// reference and managing-partitioned-table-data say nothing of a
		// decorator of such a table): the status, reason and message are
		// those users report BigQuery answering, not documented ones.
		writeError(w, http.StatusBadRequest, "invalid", "Streaming to metadata partition of column based partitioning table "+
			name+" is disallowed.")
		return
	}

	var invalid []insertErrorEntry
	keep := make([]int, 0, len(req.Rows)) // original index of each forwarded row
	type outRow struct {
		InsertID string         `json:"insertId,omitempty"`
		JSON     map[string]any `json:"json"`
	}
	var rows []outRow
	for i, row := range req.Rows {
		cleaned, errs := checkRow(meta.Schema.Fields, row.JSON, req.IgnoreUnknownValues)
		if len(errs) == 0 { // #1401, decimalrows.go
			errs = decimalOverflow(meta.Schema.Fields, cleaned, meta.DefaultRoundingMode)
		}
		if len(errs) == 0 && streamed && !pm.ingestion() && pm.TimePartitioning != nil {
			if msg := streamBounds(pm, cleaned[pm.TimePartitioning.Field], f.buffers.clock()); msg != "" {
				errs = []rowError{{Reason: "invalid", Location: pm.TimePartitioning.Field, Message: msg}}
			}
		}
		if len(errs) > 0 {
			invalid = append(invalid, insertErrorEntry{Index: i, Errors: errs})
			continue
		}
		keep = append(keep, i)
		rows = append(rows, outRow{InsertID: row.InsertID, JSON: cleaned})
	}

	if len(invalid) > 0 && !req.SkipInvalidRows {
		// "skipInvalidRows: Insert all valid rows of a request, even if
		// invalid rows exist. The default value is false, which causes the
		// entire request to fail if any invalid rows exist." The valid
		// rows are reported "stopped", as BigQuery reports them.
		all := invalid
		for _, i := range keep {
			all = append(all, insertErrorEntry{Index: i, Errors: []rowError{{Reason: "stopped"}}})
		}
		sort.Slice(all, func(a, b int) bool { return all[a].Index < all[b].Index })
		writeJSON(w, http.StatusOK, insertResponse{Kind: "bigquery#tableDataInsertAllResponse", InsertErrors: all})
		return
	}
	if len(rows) == 0 {
		writeJSON(w, http.StatusOK, insertResponse{Kind: "bigquery#tableDataInsertAllResponse", InsertErrors: invalid})
		return
	}

	// A BYTES value is checked and sent in standard base64 (#1065, #1075),
	// and a wide number as its digits (#1129, storedvalues.go).
	for i, row := range rows {
		if _, p := fixValues(meta.Schema.Fields, row.JSON, fmt.Sprintf("the row at index %d", keep[i]), ""); p != nil {
			writeError(w, p.code, p.reason, p.msg)
			return
		}
		exactNumbers(meta.Schema.Fields, row.JSON)
	}

	encoded, err := json.Marshal(rows)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internalError", err.Error())
		return
	}
	raw["rows"] = encoded
	out, err := json.Marshal(raw)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internalError", err.Error())
		return
	}
	setBody(r, out)

	rec := newRecorder()
	if streamed {
		if !f.streamIngestion(w, r, dataset, base, dec, pm, out, rec) {
			return
		}
	} else {
		f.next.ServeHTTP(rec, r)
	}
	if len(invalid) == 0 || rec.status != http.StatusOK {
		rec.copyTo(w)
		return
	}
	// Some rows were dropped before forwarding: the emulator's indexes are
	// into the rows it saw, so they are mapped back to the request's.
	var resp insertResponse
	if err := json.Unmarshal(rec.body.Bytes(), &resp); err != nil {
		rec.copyTo(w)
		return
	}
	for _, e := range resp.InsertErrors {
		if e.Index >= 0 && e.Index < len(keep) {
			e.Index = keep[e.Index]
		}
		invalid = append(invalid, e)
	}
	sort.Slice(invalid, func(a, b int) bool { return invalid[a].Index < invalid[b].Index })
	writeJSON(w, http.StatusOK, insertResponse{Kind: "bigquery#tableDataInsertAllResponse", InsertErrors: invalid})
}

// get reads base+path from the emulator as r's client would, and returns
// the status and body.
func (f front) get(r *http.Request, path string) (int, []byte) {
	return f.send(r, http.MethodGet, path, nil)
}

// send makes a request of its own to base+path on the emulator, with r's
// Host and context, and returns the status and body: a read a check needs,
// a query that reads a result's columns, or the removal of a table a
// refused load made.
func (f front) send(r *http.Request, method, path string, body []byte) (int, []byte) {
	return f.sendHeader(r, method, path, body, nil)
}

// sendHeader is send with header's fields too.
func (f front) sendHeader(r *http.Request, method, path string, body []byte, header http.Header) (int, []byte) {
	u := *r.URL
	u.Path, u.RawPath = "", ""
	p := f.base + path
	if unescaped, err := url.PathUnescape(p); err == nil {
		u.Path, u.RawPath = unescaped, p
	}
	u.RawQuery = ""
	if i := strings.Index(p, "?"); i >= 0 {
		// A path with a query string: tabledata.list's pageToken.
		u.RawQuery = p[i+1:]
		p = p[:i]
		u.Path, u.RawPath = "", ""
		if unescaped, err := url.PathUnescape(p); err == nil {
			u.Path, u.RawPath = unescaped, p
		}
	}
	// A request a server receives always has a body, if an empty one.
	var rd io.Reader = http.NoBody
	if body != nil {
		rd = bytes.NewReader(body)
	}
	// The front's own request runs in UTC, whatever the client query's
	// default_time_zone (timezone.go, #1456), and the jobs it makes are
	// named as the front's (internaljobs.go, #1555).
	req, err := http.NewRequestWithContext(asInternal(inUTC(r.Context())), method, u.String(), rd)
	if err != nil {
		return 0, nil
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range header {
		req.Header[k] = v
	}
	req.Host = r.Host
	req.RemoteAddr = r.RemoteAddr
	req.Proto, req.ProtoMajor, req.ProtoMinor = "HTTP/1.1", 1, 1
	rec := newRecorder()
	f.next.ServeHTTP(rec, req)
	if method == http.MethodPost && path == "/queries" && rec.status == http.StatusOK {
		f.forgetInternalJob(r, rec.body.Bytes())
	}
	return rec.status, rec.body.Bytes()
}

// projectOf returns the project in a base path.
// inProject is f with its base in project rather than its own (#1764): the
// engine reads another project's datasets and tables there.
func (f front) inProject(project string) front {
	f.base = f.base[:strings.LastIndex(f.base, "/")+1] + url.PathEscape(project)
	return f
}

func projectOf(base string) string {
	p := base[strings.LastIndex(base, "/")+1:]
	if u, err := url.PathUnescape(p); err == nil {
		return u
	}
	return p
}

// writeError answers with BigQuery's error body: an ErrorProto list inside
// the standard Google API error.
func writeError(w http.ResponseWriter, code int, reason, message string) {
	status := grpcStatus[code] // errorcodes.go
	writeJSON(w, code, map[string]any{"error": map[string]any{
		"code":    code,
		"message": message,
		"errors":  []map[string]string{{"message": message, "domain": "global", "reason": reason}},
		"status":  status,
	}})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(code)
	_, _ = w.Write(b)
}

// recorder captures a response from next, for a read the front makes or an
// answer it rewrites.
type recorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func newRecorder() *recorder { return &recorder{header: http.Header{}} }

func (r *recorder) Header() http.Header { return r.header }

func (r *recorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.body.Write(b)
}

// copyTo writes the captured response to w as it was.
func (r *recorder) copyTo(w http.ResponseWriter) {
	for k, v := range r.header {
		w.Header()[k] = v
	}
	w.Header().Set("Content-Length", fmt.Sprint(r.body.Len()))
	if r.status == 0 {
		r.status = http.StatusOK
	}
	w.WriteHeader(r.status)
	_, _ = w.Write(r.body.Bytes())
}
