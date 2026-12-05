package vertexai

import (
	"context"
	"errors"
	"strings"
)

// The rest of Agent Platform's per-project state, reset with the
// endpoints, Workbench and Colab Enterprise (reset.go) by
// `cloudburrow reset` (#2405): after a reset the project has none of it,
// as a new project has none.
//
// Feature Store (Featurestore, FeatureOnlineStore and FeatureRegistry
// services) is not served, so it keeps no state to reset.

// dropNames deletes m's entries whose names are in the reset, and reports
// how many it deleted.
func dropNames[V any](m map[string]V, in func(string) bool) int {
	n := 0
	for k := range m {
		if in(k) {
			delete(m, k)
			n++
		}
	}
	return n
}

// resetSweeps bounds the sweeps of the jobs: a job a cancelled one
// started meanwhile (a tuning job's trial) is caught by the next.
const resetSweeps = 5

// resetJobs cancels project's jobs and waits for those whose run can be
// waited for, so their containers are gone when it returns; it deletes
// them with the pipelines, schedules, datasets, ML Metadata and Model
// Monitoring state.
func (s *Server) resetJobs(ctx context.Context, project string, in func(string) bool) error {
	s.mu.RLock()
	st := s.nb
	s.mu.RUnlock()
	if st == nil {
		return nil
	}
	for range resetSweeps {
		var done []chan struct{}
		var cancels []context.CancelFunc
		found := 0
		st.mu.Lock()
		for name, e := range st.customJobs {
			if in(name) {
				cancels, done = append(cancels, e.cancel), append(done, e.done)
				delete(st.customJobs, name)
				found++
			}
		}
		for name, e := range st.hpJobs {
			if in(name) {
				cancels, done = append(cancels, e.cancel), append(done, e.done)
				delete(st.hpJobs, name)
				found++
			}
		}
		for name, e := range st.nasJobs {
			if in(name) {
				cancels, done = append(cancels, e.cancel), append(done, e.done)
				delete(st.nasJobs, name)
				found++
			}
		}
		for name, e := range st.batchJobs {
			if in(name) {
				cancels, done = append(cancels, e.cancel), append(done, e.done)
				delete(st.batchJobs, name)
				found++
			}
		}
		for name, e := range st.trainingPipelines {
			if in(name) {
				cancels = append(cancels, e.cancel)
				delete(st.trainingPipelines, name)
				found++
			}
		}
		for name, e := range st.pipelines {
			if in(name) {
				cancels = append(cancels, e.cancel)
				delete(st.pipelines, name)
				found++
			}
		}
		for name, e := range st.jobs {
			if in(name) {
				cancels = append(cancels, e.cancel)
				delete(st.jobs, name)
				found++
			}
		}
		// Schedules start no run after the reset.
		found += dropNames(st.schedules, in)
		dropNames(st.owners, in)
		dropNames(st.pipelineCache, in)
		if mon := st.mon; mon != nil {
			for name, c := range mon.cancels {
				if in(name) && c != nil {
					cancels = append(cancels, c)
					delete(mon.cancels, name)
				}
			}
			found += dropNames(mon.Monitors, in) + dropNames(mon.Jobs, in) + dropNames(mon.MDM, in)
			dropNames(mon.SchedReqs, in)
			dropNames(mon.Logs, in)
			stats := mon.Stats[:0:0]
			for _, x := range mon.Stats {
				if !in(x.Monitor) {
					stats = append(stats, x)
				}
			}
			alerts := mon.Alerts[:0:0]
			for _, x := range mon.Alerts {
				if !in(x.Monitor) {
					alerts = append(alerts, x)
				}
			}
			mdm := mon.MDMStats[:0:0]
			for _, x := range mon.MDMStats {
				if !in(x.Job) {
					mdm = append(mdm, x)
				}
			}
			mon.Stats, mon.Alerts, mon.MDMStats = stats, alerts, mdm
		}
		if ds := st.ds; ds != nil {
			found += dropNames(ds.datasets, in)
			dropNames(ds.items, in)
			dropNames(ds.anns, in)
			dropNames(ds.specs, in)
			dropNames(ds.queries, in)
			dropNames(ds.versions, in)
			dropNames(ds.hashes, in)
			dropNames(ds.snaps, in)
		}
		if md := st.md; md != nil {
			found += dropNames(md.stores, in)
			dropNames(md.artifacts, in)
			dropNames(md.contexts, in)
			dropNames(md.executions, in)
			dropNames(md.schemas, in)
			dropNames(md.events, in)
			dropNames(md.ctxArtifacts, in)
			dropNames(md.ctxExecutions, in)
		}
		if found > 0 {
			st.save()
			st.saveMonitoring()
		}
		st.mu.Unlock()
		for _, c := range cancels {
			if c != nil {
				c()
			}
		}
		for _, d := range done {
			if d == nil {
				continue
			}
			select {
			case <-d:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if found == 0 {
			return nil
		}
	}
	return nil
}

// resetVectorSearch deletes project's indexes and index endpoints, their
// deployed indexes' private endpoints and automated connections with
// them; an index still being created is not added when its import ends.
func (s *Server) resetVectorSearch(in func(string) bool, project string) {
	s.mu.RLock()
	st := s.vs
	s.mu.RUnlock()
	if st == nil {
		return
	}
	var calls []vsAutomationCall
	st.mu.Lock()
	for name, e := range st.endpoints {
		if !in(name) {
			continue
		}
		for _, d := range e.GetDeployedIndexes() {
			if call, ok := st.automationOfLocked(name, d); ok {
				call.consumers = nil
				calls = append(calls, call)
			}
		}
		delete(st.endpoints, name)
		delete(st.probes, name)
	}
	dropNames(st.indexes, in)
	if st.resets == nil {
		st.resets = map[string]uint64{}
	}
	st.epoch++
	st.resets[project] = st.epoch
	st.save()
	st.syncPlanesLocked()
	st.mu.Unlock()
	if len(calls) > 0 {
		s.automate(calls...)
	}
}

// resetSince reports whether project was reset (or every project) after
// epoch; the caller holds st.mu.
func (st *vsStore) resetSince(project string, epoch uint64) bool {
	return st.resets[project] > epoch || st.resets[""] > epoch
}

// resetDocumentsAndSpeech deletes project's Document AI processors (with
// their keys, datasets and trained versions) and Speech-to-Text's
// recognizers, custom classes, phrase sets and location configs.
func (s *Server) resetDocumentsAndSpeech(in func(string) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d := s.docai; d != nil {
		n := dropNames(d.processors, in)
		n += dropNames(d.keys, in)
		if c := dropNames(d.custom, in); c > 0 {
			d.saveCustom()
		}
		if n > 0 {
			d.save()
		}
	}
	if sp := s.speech; sp != nil {
		if sp.v1PhraseSets == nil && sp.v1Classes == nil {
			sp.loadV1Adaptation()
		}
		n := dropNames(sp.recognizers, in) + dropNames(sp.configs, in) + dropNames(sp.sealed, in)
		dropNames(sp.locked, in)
		a := dropNames(sp.classes, in) + dropNames(sp.phraseSets, in)
		v1 := dropNames(sp.v1PhraseSets, in) + dropNames(sp.v1Classes, in)
		if n+a > 0 {
			sp.save()
		}
		if a > 0 {
			sp.saveAdaptation()
		}
		if v1 > 0 {
			sp.saveV1Adaptation()
		}
	}
}

// resetRest is the #2405 part of ResetProject.
func (s *Server) resetRest(ctx context.Context, project string) error {
	in := func(name string) bool { return project == "" || strings.HasPrefix(name, "projects/"+project+"/") }
	err := s.resetJobs(ctx, project, in)
	s.resetVectorSearch(in, project)
	s.resetDocumentsAndSpeech(in)
	return errors.Join(err)
}
