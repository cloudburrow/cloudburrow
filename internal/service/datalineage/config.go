package datalineage

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"regexp"

	cmpb "cloud.google.com/go/datacatalog/lineage/configmanagement/apiv1/configmanagementpb"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// The Config Management service keeps one Config per project, folder and
// organization, named {container}/locations/global/config (the proto's
// formats all name global). A container whose config was never updated
// has the default: no ingestion rules, so "the system default value is
// used". An etag guards updates: "If an etag is not provided in the call
// to UpdateConfig, then the existing config, if any, will be overwritten";
// a stale one is refused ABORTED, as AIP-154 has it. UNVERIFIED: the
// status of a stale etag, and whether another location is refused.
// Docs re-read 2026-12-16, still unanswered: https://docs.cloud.google.com/dataplex/docs/reference/data-lineage/rest

var configRE = regexp.MustCompile(`^(projects|folders|organizations)/([^/]+)/locations/([^/]+)/config$`)

// configManagement serves ConfigManagementService over the server's
// records.
type configManagement struct {
	cmpb.UnimplementedConfigManagementServiceServer
	s *Server
}

func (s *Server) checkConfigName(field, name string) (string, error) {
	m := configRE.FindStringSubmatch(name)
	if m == nil {
		return "", apierror.InvalidArgument("%s %q must be projects/{project}/locations/global/config, folders/{folder}/locations/global/config or organizations/{organization}/locations/global/config", field, name)
	}
	if m[3] != "global" {
		return "", apierror.InvalidArgument("%s %q: the config's location is global", field, name)
	}
	if m[1] == "projects" {
		n, err := s.projectNumber(m[2], m[3])
		if err != nil {
			return "", err
		}
		return "projects/" + n + "/locations/global/config", nil
	}
	return name, nil
}

// configEtag is a digest of the config's content.
func configEtag(c *cmpb.Config) string {
	b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(&cmpb.Config{Name: c.GetName(), Ingestion: c.GetIngestion()})
	h := sha256.Sum256(b)
	return base64.RawURLEncoding.EncodeToString(h[:12])
}

// config is the stored or default config; the caller holds mu.
func (s *Server) config(name string) *cmpb.Config {
	if c, ok := s.configs[name]; ok {
		return clone(c)
	}
	c := &cmpb.Config{Name: name}
	c.Etag = configEtag(c)
	return c
}

func (c *configManagement) GetConfig(_ context.Context, req *cmpb.GetConfigRequest) (*cmpb.Config, error) {
	name, err := c.s.checkConfigName("name", req.GetName())
	if err != nil {
		return nil, err
	}
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	return c.s.config(name), nil
}

func (c *configManagement) UpdateConfig(_ context.Context, req *cmpb.UpdateConfigRequest) (*cmpb.Config, error) {
	in := req.GetConfig()
	if in == nil {
		return nil, apierror.InvalidArgument("config is required")
	}
	name, err := c.s.checkConfigName("config.name", in.GetName())
	if err != nil {
		return nil, err
	}
	for i, r := range in.GetIngestion().GetRules() {
		sel := r.GetIntegrationSelector()
		if sel == nil || sel.GetIntegration() == cmpb.Config_Ingestion_IngestionRule_IntegrationSelector_INTEGRATION_UNSPECIFIED {
			return nil, apierror.InvalidArgument("config.ingestion.rules[%d].integration_selector.integration is required", i)
		}
		if _, ok := cmpb.Config_Ingestion_IngestionRule_IntegrationSelector_Integration_name[int32(sel.GetIntegration())]; !ok {
			return nil, apierror.InvalidArgument("config.ingestion.rules[%d].integration_selector.integration %d is not an Integration", i, sel.GetIntegration())
		}
		if r.GetLineageEnablement() == nil {
			return nil, apierror.InvalidArgument("config.ingestion.rules[%d].lineage_enablement is required", i)
		}
	}
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	cur := c.s.config(name)
	if in.GetEtag() != "" && in.GetEtag() != cur.GetEtag() {
		return nil, apierror.Aborted("config %s has changed since etag %q was read; read it again and retry", name, in.GetEtag())
	}
	out := &cmpb.Config{Name: name, Ingestion: clone(in).GetIngestion()}
	out.Etag = configEtag(out)
	c.s.configs[out.GetName()] = out
	if err := c.s.save(); err != nil {
		return nil, apierror.Wrap(err)
	}
	return clone(out), nil
}
