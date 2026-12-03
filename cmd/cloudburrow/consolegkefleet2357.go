package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/gkehub"
)

// gkeFeaturesProvider is Kubernetes Engine's Feature Manager (#2357 round
// 5): the fleet's features this instance serves, which is Service
// Directory for GKE's, with Enable, Disable and Edit labels, and the
// feature's page with the fleet's members, each with its state in the
// feature and its own page. Every call is the GKE Hub API's
// (gkehub.Server.Call): features.list, create, get, patch and delete,
// memberships.list and get.
type gkeFeaturesProvider struct{ svc *gkeService }

func (gkeFeaturesProvider) ID() string    { return "gkefeatures" }
func (gkeFeaturesProvider) Title() string { return "Feature Manager" }

// gkeFleetNote is what the page says of the fleet.
const gkeFleetNote = "A cluster joins this project's fleet when it is created with Register to the fleet of this project " +
	"(or gcloud container clusters create --fleet-project). Service Directory for GKE then registers the Services each " +
	"namespace's ServiceDirectoryRegistrationPolicy selects."

// gkeHubFeatures are the features drawn, by ID: the one served.
var gkeHubFeatures = map[string]string{gkehub.ServiceDirectory: "Service Directory"}

func (p gkeFeaturesProvider) hub() *gkehub.Server {
	if p.svc == nil {
		return nil
	}
	return p.svc.Hub()
}

func (p gkeFeaturesProvider) features(project string) (map[string]map[string]any, error) {
	out, err := p.hub().Call(http.MethodGet, "projects/"+url.PathEscape(project)+"/locations/global/features", nil)
	if err != nil {
		return nil, sdErr(err)
	}
	got := map[string]map[string]any{}
	rs, _ := out["resources"].([]any)
	for _, r := range rs {
		f, _ := r.(map[string]any)
		name, _ := f["name"].(string)
		got[name[strings.LastIndex(name, "/")+1:]] = f
	}
	return got, nil
}

func gkeFeatureActions(id string, f map[string]any) []console.Action {
	if f == nil {
		return []console.Action{{ID: "enable", Label: "Enable"}}
	}
	labels := map[string]string{}
	if l, ok := f["labels"].(map[string]any); ok {
		for k, v := range l {
			labels[k] = fmt.Sprint(v)
		}
	}
	return []console.Action{
		{ID: "labels", Label: "Edit labels", Submit: "Save", Title: "Edit labels of " + gkeHubFeatures[id],
			Fields: []console.Field{{Name: "labels", Label: "Labels", Type: "map", Default: console.FormatMap(labels), MaxEntries: 64}}},
		{ID: "disable", Label: "Disable", Destructive: true, ConfirmStyle: console.DeleteConfirmClick,
			Confirm: "Disable " + gkeHubFeatures[id] + "? What it registered from the fleet's clusters is withdrawn."},
	}
}

func (p gkeFeaturesProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: []string{"Status", "Members", "Labels"}, Noun: "features", Note: gkeFleetNote}
	if p.hub() == nil {
		return listing, errors.New(gkeNoAPI)
	}
	if project == "" {
		listing.Prompt = "A fleet is a project's. Choose one in the toolbar."
		return listing, nil
	}
	fs, err := p.features(project)
	if err != nil {
		return listing, err
	}
	members := len(p.hub().Members(project, "-"))
	for id, title := range gkeHubFeatures {
		f := fs[id]
		st, labels := "Disabled", "—"
		if f != nil {
			st = "Enabled"
			if l, ok := f["labels"].(map[string]any); ok && len(l) > 0 {
				m := map[string]string{}
				for k, v := range l {
					m[k] = fmt.Sprint(v)
				}
				labels = sdPairs(m)
			}
		}
		listing.Items = append(listing.Items, console.Resource{Name: title, Status: st, Opens: []string{id}, Target: []string{id},
			Fields:  map[string]string{"Status": st, "Members": fmt.Sprint(members), "Labels": labels},
			Actions: gkeFeatureActions(id, f)})
	}
	listing.Total = len(listing.Items)
	return listing, nil
}

// hubText is a GKE Hub JSON string field, or a dash when it is unset.
func hubText(v any) string {
	if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
		return s
	}
	return "—"
}

// memberStates is the feature's state of each membership, by its short
// name (location/membership).
func memberStates(f map[string]any) map[string][2]string {
	out := map[string][2]string{}
	ms, _ := f["membershipStates"].(map[string]any)
	for k, v := range ms {
		parts := strings.Split(k, "/")
		if len(parts) != 6 {
			continue
		}
		st, _ := v.(map[string]any)
		s, _ := st["state"].(map[string]any)
		code, _ := s["code"].(string)
		desc, _ := s["description"].(string)
		out[parts[3]+"/"+parts[5]] = [2]string{code, desc}
	}
	return out
}

func (p gkeFeaturesProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	hub := p.hub()
	if hub == nil {
		return console.Detail{Unavailable: gkeNoAPI}, nil
	}
	if len(path) == 0 || gkeHubFeatures[path[0]] == "" {
		return console.Detail{Unavailable: fmt.Sprintf("only the %s feature is served here", gkehub.ServiceDirectory)}, nil
	}
	id := path[0]
	if len(path) == 3 {
		// A member: memberships.get.
		m, err := hub.Call(http.MethodGet, "projects/"+url.PathEscape(project)+"/locations/"+url.PathEscape(path[1])+"/memberships/"+url.PathEscape(path[2]), nil)
		if err != nil {
			return console.Detail{Unavailable: sdErr(err).Error()}, nil
		}
		link := ""
		if e, ok := m["endpoint"].(map[string]any); ok {
			if g, ok := e["gkeCluster"].(map[string]any); ok {
				link, _ = g["resourceLink"].(string)
			}
		}
		state := ""
		if s, ok := m["state"].(map[string]any); ok {
			state, _ = s["code"].(string)
		}
		props := []console.Property{{Label: "Membership", Value: path[2]}, {Label: "Location", Value: path[1]},
			{Label: "Cluster", Value: vpcDash(strings.TrimPrefix(link, "//container.googleapis.com/"))}, {Label: "State", Value: vpcDash(state)},
			{Label: "Created", Value: hubText(m["createTime"])}, {Label: "Name", Value: hubText(m["name"])}}
		return console.Detail{Title: path[2], Heading: "Fleet member", Sections: []console.Section{
			{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Properties: props}}}}}, nil
	}
	f, err := hub.Call(http.MethodGet, "projects/"+url.PathEscape(project)+"/locations/global/features/"+id, nil)
	enabled := err == nil
	if err != nil && status.Code(err) != codes.NotFound {
		return console.Detail{Unavailable: sdErr(err).Error()}, nil
	}
	ms, err := hub.Call(http.MethodGet, "projects/"+url.PathEscape(project)+"/locations/-/memberships", nil)
	if err != nil {
		return console.Detail{Unavailable: sdErr(err).Error()}, nil
	}
	states := memberStates(f)
	members := console.Listing{Columns: []string{"Location", "Cluster", "Feature state", "Details"}, Noun: "members"}
	rs, _ := ms["resources"].([]any)
	for _, r := range rs {
		m, _ := r.(map[string]any)
		name, _ := m["name"].(string)
		parts := strings.Split(name, "/")
		if len(parts) != 6 {
			continue
		}
		cluster := ""
		if e, ok := m["endpoint"].(map[string]any); ok {
			if g, ok := e["gkeCluster"].(map[string]any); ok {
				cluster, _ = g["resourceLink"].(string)
				cluster = strings.TrimPrefix(cluster, "//container.googleapis.com/")
			}
		}
		st := states[parts[3]+"/"+parts[5]]
		code := st[0]
		if !enabled {
			code = "—"
		} else if code == "" {
			code = "Pending"
		}
		members.Items = append(members.Items, console.Resource{Name: parts[5], Opens: []string{id, parts[3], parts[5]},
			Fields: map[string]string{"Location": parts[3], "Cluster": vpcDash(cluster), "Feature state": code, "Details": vpcDash(st[1])}})
	}
	sort.Slice(members.Items, func(i, j int) bool { return members.Items[i].Name < members.Items[j].Name })
	members.Total = len(members.Items)
	props := []console.Property{{Label: "Feature", Value: gkeHubFeatures[id]}, {Label: "Status", Value: "Disabled"}}
	if enabled {
		props = []console.Property{{Label: "Feature", Value: gkeHubFeatures[id]}, {Label: "Status", Value: "Enabled"},
			{Label: "Name", Value: hubText(f["name"])}, {Label: "Created", Value: hubText(f["createTime"])},
			{Label: "Updated", Value: hubText(f["updateTime"])}}
	}
	return console.Detail{Title: gkeHubFeatures[id], Heading: "Feature details", Sections: []console.Section{
		{ID: "members", Label: "Fleet members", Listing: members, Note: gkeFleetNote},
		{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Properties: props}}},
	}}, nil
}

func (p gkeFeaturesProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if p.hub() == nil || len(path) != 1 || gkeHubFeatures[path[0]] == "" {
		return nil
	}
	fs, err := p.features(project)
	if err != nil {
		return nil
	}
	return gkeFeatureActions(path[0], fs[path[0]])
}

func (p gkeFeaturesProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	hub := p.hub()
	if hub == nil {
		return errors.New(gkeNoAPI)
	}
	if len(path) != 1 || gkeHubFeatures[path[0]] == "" {
		return fmt.Errorf("no such feature %v", path)
	}
	base := "projects/" + url.PathEscape(project) + "/locations/global/features"
	var err error
	switch action {
	case "enable":
		_, err = hub.Call(http.MethodPost, base+"?featureId="+path[0], map[string]any{})
	case "disable":
		_, err = hub.Call(http.MethodDelete, base+"/"+path[0], nil)
	case "labels":
		labels, perr := console.ParseMap(values["labels"])
		if perr != nil {
			return perr
		}
		_, err = hub.Call(http.MethodPatch, base+"/"+path[0]+"?updateMask=labels", map[string]any{"labels": labels})
	default:
		return fmt.Errorf("unknown action %q", action)
	}
	return sdErr(err)
}

var (
	_ console.Driller = gkeFeaturesProvider{}
)
