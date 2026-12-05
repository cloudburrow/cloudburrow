package vertexai

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// ResetProject removes what Agent Platform (Vertex AI) runs for project
// ("" every project), as `cloudburrow reset` does (#2401): the Model
// Registry's and Model Garden's endpoints and models, with their deployed
// models' workloads; Workbench instances, with their JupyterLab runtimes
// and data disks; Colab Enterprise's runtimes and runtime templates; and
// (resetRest, #2405) its jobs, pipelines and schedules, datasets, ML
// Metadata, Model Monitoring, Vector Search, Document AI and
// Speech-to-Text state.
func (s *Server) ResetProject(ctx context.Context, project string) error {
	in := func(name string) bool { return project == "" || strings.HasPrefix(name, "projects/"+project+"/") }
	var errs []error
	if err := s.resetRest(ctx, project); err != nil {
		errs = append(errs, err)
	}
	s.mu.RLock()
	garden, reg, nb, wb := s.garden, s.reg, s.nb, s.wb
	s.mu.RUnlock()
	if garden != nil {
		if err := garden.ResetProject(ctx, project); err != nil {
			errs = append(errs, fmt.Errorf("Model Garden: %w", err))
		}
	}
	if reg != nil {
		if err := reg.resetProject(ctx, project); err != nil {
			errs = append(errs, fmt.Errorf("Model Registry: %w", err))
		}
	}
	if wb != nil {
		wb.mu.Lock()
		var gone []*workbenchEntry
		for name, e := range wb.instances {
			if in(name) {
				e.Running = false
				gone = append(gone, e)
				delete(wb.instances, name)
			}
		}
		if len(gone) > 0 {
			wb.save()
		}
		host := wb.host
		wb.mu.Unlock()
		if host != nil {
			for _, e := range gone {
				if err := host.Stop(workbenchKey(e.I.GetName())); err != nil {
					errs = append(errs, fmt.Errorf("stop Workbench instance %s: %w", e.I.GetName(), err))
				}
				if h, ok := host.(JupyterHost); ok {
					if err := h.DeleteDisk(workbenchVolume(e.I)); err != nil {
						errs = append(errs, fmt.Errorf("delete Workbench instance %s's disk: %w", e.I.GetName(), err))
					}
				}
			}
		}
	}
	if nb != nil {
		nb.mu.Lock()
		var gone []string
		for name, e := range nb.runtimes {
			if in(name) {
				e.Running = false
				gone = append(gone, name)
				delete(nb.runtimes, name)
			}
		}
		changed := len(gone) > 0
		for name := range nb.templates {
			if in(name) {
				delete(nb.templates, name)
				changed = true
			}
		}
		if changed {
			nb.save()
		}
		host := nb.host
		nb.mu.Unlock()
		if host != nil {
			for _, name := range gone {
				if err := host.Stop(runtimeKey(name)); err != nil {
					errs = append(errs, fmt.Errorf("stop runtime %s: %w", name, err))
				}
			}
		}
	}
	return errors.Join(errs...)
}
