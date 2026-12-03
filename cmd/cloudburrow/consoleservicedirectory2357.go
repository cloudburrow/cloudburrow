package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/resource"
	"github.com/cloudburrow/cloudburrow/internal/service/servicedirectory"
)

// Service Directory (#2357): Network services' Service Directory pages, as
// service-directory/docs/configuring-service-directory (read 2026-12-01)
// draws them. There are two tabs: Services
// (/net-services/service-directory/services, with Register Service:
// Region, Namespace, Service name and annotations) and Namespaces
// (/net-services/service-directory/namespaces, with Create namespace:
// Region and Namespace name). A service's page lists its endpoints and has
// Add endpoint (Endpoint name, IP address, Port and annotations). Each of
// them can be deleted. A namespace's and a service's pages have
// Permissions tabs, for their IAM policies.
//
// Paths are [region, namespace] for a namespace, [region, namespace,
// service] for a service, and [region, namespace, service, endpoint] for
// an endpoint's row. Both tabs open the same pages. The lists' columns,
// and the namespace page's services list, are UNVERIFIED (re-read 2026-12-02:
// https://docs.cloud.google.com/service-directory/docs/configuring-service-directory,
// which names only Create namespace, Register Service, Add endpoint and
// Delete).

const serviceDirectoryNote = "Services are resolved through the API's ResolveService and, from the VMs and Kubernetes Engine pods of a " +
	"private Cloud DNS zone's networks, through the zone a namespace is bound to (A, AAAA and SRV records). The IAM policies are stored, " +
	"and enforced only when the instance enforces IAM."

const serviceDirectoryPermissionsLink = compatibilityDoc + "service-directory--googlecloudservicedirectoryv1"

type sdScreen struct{ computeScreen }

func (p sdScreen) sd() *servicedirectory.Server {
	if p.svc == nil {
		return nil
	}
	return p.svc.serviceDirectory
}

// sdPath is the resource name at a console path.
func sdPath(project string, path []string) string {
	n := "projects/" + project + "/locations/" + path[0] + "/namespaces/" + path[1]
	if len(path) > 2 {
		n += "/services/" + path[2]
	}
	if len(path) > 3 {
		n += "/endpoints/" + path[3]
	}
	return n
}

// sdSplit is a namespace's, service's or endpoint's console path.
func sdSplit(name string) []string {
	p := strings.Split(name, "/")
	out := []string{p[3], p[5]}
	if len(p) > 7 {
		out = append(out, p[7])
	}
	if len(p) > 9 {
		out = append(out, p[9])
	}
	return out
}

// sdErr is a Service Directory error as the page shows it: its message.
func sdErr(err error) error {
	if err == nil {
		return nil
	}
	if s, ok := status.FromError(err); ok {
		return errors.New(s.Message())
	}
	return err
}

func sdPairs(m map[string]string) string {
	if len(m) == 0 {
		return "—"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []string
	for _, k := range keys {
		out = append(out, k+": "+m[k])
	}
	return strings.Join(out, ", ")
}

func sdRegionField() console.Field {
	return console.Field{Name: "region", Label: "Region", Type: "select", Required: true, Default: "us-central1",
		Options: servicedirectory.Locations()}
}

func sdAnnotationsField(def map[string]string) console.Field {
	return console.Field{Name: "annotations", Label: "Annotations", Type: "map", Default: console.FormatMap(def),
		Help: "Key and value pairs, at most 2,000 characters in all for a service and 512 for an endpoint. A key is an optional DNS subdomain prefix and /, then a name of at most 63 characters."}
}

func sdMap(values map[string]string, name string) (map[string]string, error) {
	m, err := console.ParseMap(values[name])
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return m, nil
}

func sdNamespaceDelete(id string) console.Action {
	return console.Action{ID: "delete", Label: "Delete", Destructive: true, ConfirmStyle: console.DeleteConfirmClick,
		Confirm: "Delete namespace " + id + "? Its services and their endpoints are deleted with it."}
}

func sdServiceDelete(id string) console.Action {
	return console.Action{ID: "delete", Label: "Delete", Destructive: true, ConfirmStyle: console.DeleteConfirmClick,
		Confirm: "Delete service " + id + "? Its endpoints are deleted with it."}
}

func sdEndpointDelete(id string) console.Action {
	return console.Action{ID: "delete", Label: "Delete", Destructive: true, ConfirmStyle: console.DeleteConfirmClick,
		Confirm: "Delete endpoint " + id + "?"}
}

// sdEndpointFields are Add endpoint's (networks: the project's VPC
// networks, offered as the endpoint's Network) or, for e, Edit's, where
// the network, which cannot change, is shown and not offered.
func sdEndpointFields(e *servicedirectory.Endpoint, networks []string) []console.Field {
	name, addr, port := console.Field{Name: "name", Label: "Endpoint name", Type: "text", Required: true, Pattern: computeNamePattern,
		Help: "Lowercase letters, numbers and hyphens, starting with a letter and not ending with a hyphen; at most 63 characters."},
		console.Field{Name: "address", Label: "IP address", Type: "text", Help: "An IPv4 or IPv6 address, without a port or brackets."},
		console.Field{Name: "port", Label: "Port", Type: "text", Default: "0", Pattern: `^[0-9]{1,5}$`, Help: "0 to 65535."}
	var annotations map[string]string
	if e != nil {
		addr.Default, port.Default, annotations = e.Address, strconv.Itoa(int(e.Port)), e.Annotations
		return []console.Field{addr, port, sdAnnotationsField(annotations)}
	}
	// Google's Add endpoint's optional VPC network (#2357 round 2): the
	// network the endpoint is in, which needs
	// servicedirectory.networks.attach and cannot change afterwards.
	network := console.Field{Name: "network", Label: "Network", Type: "select", Options: append([]string{""}, networks...),
		OptionLabels: map[string]string{"": "None"},
		Help:         "Optional: the VPC network of the endpoint's address. It cannot be changed after the endpoint is created."}
	return []console.Field{name, addr, port, network, sdAnnotationsField(nil)}
}

func sdAddEndpoint(networks []string) console.Action {
	return console.Action{ID: "addendpoint", Label: "Add endpoint", Submit: "Create", Title: "Add endpoint", Fields: sdEndpointFields(nil, networks)}
}

func sdEndpointEdit(e *servicedirectory.Endpoint) console.Action {
	return console.Action{ID: "edit", Label: "Edit", Submit: "Save", Title: "Edit endpoint " + sdSplit(e.Name)[3], Fields: sdEndpointFields(e, nil)}
}

// sdEndpointActions are an endpoint's row actions: none for one a
// forwarding rule registered, which only the rule changes.
func sdEndpointActions(e *servicedirectory.Endpoint) []console.Action {
	if strings.HasPrefix(e.Owner, servicedirectory.GKEOwnerPrefix) {
		return sdGKEActions(sdEndpointEdit(e), sdEndpointDelete(sdSplit(e.Name)[3]))
	}
	if e.Owner != "" {
		return nil
	}
	return []console.Action{sdEndpointEdit(e), sdEndpointDelete(sdSplit(e.Name)[3])}
}

// sdGKENote is why what Service Directory for GKE registered (#2357
// round 5) cannot be changed here: "You can not modify the Service
// Directory entities registered using this integration".
const sdGKENote = "Registered by Service Directory for GKE: change the GKE Service it was imported from, and the change propagates here."

// sdGKEActions are actions offered disabled with sdGKENote.
func sdGKEActions(actions ...console.Action) []console.Action {
	for i := range actions {
		actions[i].Unavailable = sdGKENote
	}
	return actions
}

// sdGKEService is whether Service Directory for GKE registered v.
func sdGKEService(v *servicedirectory.Service) bool {
	return v.Owner == servicedirectory.GKEOwnerPrefix
}

func sdServiceEdit(v *servicedirectory.Service) console.Action {
	return console.Action{ID: "edit", Label: "Edit", Submit: "Save", Title: "Edit service " + sdSplit(v.Name)[2],
		Fields: []console.Field{sdAnnotationsField(v.Annotations)}}
}

func sdNamespaceEdit(n *servicedirectory.Namespace) console.Action {
	return console.Action{ID: "edit", Label: "Edit labels", Submit: "Save", Title: "Edit namespace " + sdSplit(n.Name)[1],
		Fields: []console.Field{{Name: "labels", Label: "Labels", Type: "map", Default: console.FormatMap(n.Labels), MaxEntries: servicedirectory.MaxLabels}}}
}

func sdServiceRow(sd *servicedirectory.Server, v *servicedirectory.Service) console.Resource {
	path := sdSplit(v.Name)
	eps, _ := sd.ListEndpoints(v.Name)
	return console.Resource{Name: path[2], Opens: path, Target: path,
		Fields:  map[string]string{"Namespace": path[1], "Region": path[0], "Endpoints": strconv.Itoa(len(eps)), "Annotations": sdPairs(v.Annotations)},
		Actions: sdServiceRowActions(v, path[2])}
}

func sdServiceRowActions(v *servicedirectory.Service, id string) []console.Action {
	if sdGKEService(v) {
		return sdGKEActions(sdServiceDelete(id))
	}
	return []console.Action{sdServiceDelete(id)}
}

// ---- Services tab ----

type serviceDirectoryServicesProvider struct{ sdScreen }

func (serviceDirectoryServicesProvider) ID() string    { return "netservices-sd-services" }
func (serviceDirectoryServicesProvider) Title() string { return "Service Directory" }

func (p serviceDirectoryServicesProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: []string{"Namespace", "Region", "Endpoints", "Annotations"}, Noun: "services", Note: serviceDirectoryNote}
	sd := p.sd()
	if sd == nil {
		return listing, errors.New(computeNotStarted)
	}
	if project == "" {
		listing.Prompt = "Services are listed per project. Choose one in the toolbar."
		return listing, nil
	}
	for _, n := range sd.AllNamespaces(project) {
		svcs, err := sd.ListServices(n.Name)
		if err != nil {
			return listing, sdErr(err)
		}
		for _, v := range svcs {
			listing.Items = append(listing.Items, sdServiceRow(sd, v))
		}
	}
	listing.Total = len(listing.Items)
	return listing, nil
}

func (serviceDirectoryServicesProvider) CreateOnPage() bool  { return true }
func (serviceDirectoryServicesProvider) CreateTitle() string { return "Register service" }

func (p serviceDirectoryServicesProvider) CreateForm() (string, []console.Field) {
	return "Register service", p.serviceFields(nil)
}

// CreateSubmit is Register service's page's Create.
func (serviceDirectoryServicesProvider) CreateSubmit() string { return "Create" }

func (p serviceDirectoryServicesProvider) CreateFormFor(ctx context.Context, project string) []console.Field {
	if p.sd() == nil || project == "" {
		return p.serviceFields(nil)
	}
	var names []string
	for _, n := range p.sd().AllNamespaces(project) {
		names = append(names, n.Name)
	}
	return p.serviceFields(names)
}

// serviceFields are Register Service's: the namespace a choice of the
// project's (each named with its region), or typed as region/namespace
// when the project's are not known.
func (serviceDirectoryServicesProvider) serviceFields(namespaces []string) []console.Field {
	ns := console.Field{Name: "namespace", Label: "Namespace", Type: "select", Required: true, Options: namespaces,
		OptionLabels: map[string]string{}, Help: "Create a namespace first on the Namespaces tab if the region has none."}
	for _, n := range namespaces {
		p := sdSplit(n)
		ns.OptionLabels[n] = p[1] + " (" + p[0] + ")"
	}
	if namespaces == nil {
		ns.Type, ns.Help = "text", "The namespace as REGION/NAMESPACE, such as us-central1/shop."
	}
	return []console.Field{ns,
		{Name: "name", Label: "Service name", Type: "text", Required: true, Pattern: computeNamePattern,
			Help: "Lowercase letters, numbers and hyphens, starting with a letter and not ending with a hyphen; at most 63 characters."},
		sdAnnotationsField(nil)}
}

func (p serviceDirectoryServicesProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	sd := p.sd()
	if sd == nil {
		return "", errors.New(computeNotStarted)
	}
	ns := strings.TrimSpace(values["namespace"])
	if !strings.HasPrefix(ns, "projects/") {
		parts := strings.Split(ns, "/")
		if len(parts) != 2 {
			return "", fmt.Errorf("namespace %q: name it as REGION/NAMESPACE", ns)
		}
		ns = sdPath(project, parts)
	}
	ann, err := sdMap(values, "annotations")
	if err != nil {
		return "", err
	}
	v, err := sd.CreateService(ns, strings.TrimSpace(values["name"]), &servicedirectory.Service{Annotations: ann})
	if err != nil {
		return "", sdErr(err)
	}
	return sdSplit(v.Name)[2], nil
}

func (p serviceDirectoryServicesProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	return p.detail(project, path)
}

func (p serviceDirectoryServicesProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	return p.detailActions(project, path)
}

func (p serviceDirectoryServicesProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	return p.actAt(project, path, action, values)
}

// ---- Namespaces tab ----

type serviceDirectoryNamespacesProvider struct{ sdScreen }

func (serviceDirectoryNamespacesProvider) ID() string    { return "netservices-sd-namespaces" }
func (serviceDirectoryNamespacesProvider) Title() string { return "Service Directory namespaces" }

func (p serviceDirectoryNamespacesProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: []string{"Region", "Services", "Endpoints", "Labels"}, Noun: "namespaces", Note: serviceDirectoryNote}
	sd := p.sd()
	if sd == nil {
		return listing, errors.New(computeNotStarted)
	}
	if project == "" {
		listing.Prompt = "Namespaces are listed per project. Choose one in the toolbar."
		return listing, nil
	}
	for _, n := range sd.AllNamespaces(project) {
		path := sdSplit(n.Name)
		svcs, eps := sd.Counts(n.Name)
		listing.Items = append(listing.Items, console.Resource{Name: path[1], Opens: path, Target: path,
			Fields:  map[string]string{"Region": path[0], "Services": strconv.Itoa(svcs), "Endpoints": strconv.Itoa(eps), "Labels": sdPairs(n.Labels)},
			Actions: []console.Action{sdNamespaceDelete(path[1])}})
	}
	listing.Total = len(listing.Items)
	return listing, nil
}

func (serviceDirectoryNamespacesProvider) CreateForm() (string, []console.Field) {
	return "Create namespace", []console.Field{sdRegionField(),
		{Name: "name", Label: "Namespace name", Type: "text", Required: true, Pattern: computeNamePattern,
			Help: "Lowercase letters, numbers and hyphens, starting with a letter and not ending with a hyphen; at most 63 characters."}}
}

func (serviceDirectoryNamespacesProvider) CreateTitle() string { return "Create namespace" }

func (p serviceDirectoryNamespacesProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	sd := p.sd()
	if sd == nil {
		return "", errors.New(computeNotStarted)
	}
	n, err := sd.CreateNamespace("projects/"+project+"/locations/"+strings.TrimSpace(values["region"]), strings.TrimSpace(values["name"]), nil)
	if err != nil {
		return "", sdErr(err)
	}
	return sdSplit(n.Name)[1], nil
}

func (p serviceDirectoryNamespacesProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	return p.detail(project, path)
}

func (p serviceDirectoryNamespacesProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	return p.detailActions(project, path)
}

func (p serviceDirectoryNamespacesProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	return p.actAt(project, path, action, values)
}

// ---- the pages both tabs open ----

func (p sdScreen) detail(project string, path []string) (console.Detail, error) {
	sd := p.sd()
	if sd == nil {
		return console.Detail{Unavailable: computeNotStarted}, nil
	}
	switch len(path) {
	case 2:
		n, err := sd.GetNamespace(sdPath(project, path))
		if err != nil {
			return console.Detail{Unavailable: sdErr(err).Error()}, nil
		}
		services := console.Listing{Columns: []string{"Namespace", "Region", "Endpoints", "Annotations"}, Noun: "services"}
		svcs, _ := sd.ListServices(n.Name)
		for _, v := range svcs {
			services.Items = append(services.Items, sdServiceRow(sd, v))
		}
		services.Total = len(services.Items)
		props := []console.Property{{Label: "Namespace name", Value: path[1]}, {Label: "Region", Value: path[0]},
			{Label: "Labels", Value: sdPairs(n.Labels)}, {Label: "UID", Value: n.UID}, {Label: "Name", Value: n.Name}}
		return console.Detail{Title: path[1], Heading: "Namespace details", Sections: []console.Section{
			{ID: "services", Label: "Services", Listing: services, Note: serviceDirectoryNote},
			{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Properties: props}}},
		}}, nil
	case 3:
		v, err := sd.GetService(sdPath(project, path))
		if err != nil {
			return console.Detail{Unavailable: sdErr(err).Error()}, nil
		}
		endpoints := console.Listing{Columns: []string{"IP address", "Port", "Network", "Annotations"}, Noun: "endpoints"}
		eps, _ := sd.ListEndpoints(v.Name)
		for _, e := range eps {
			ep := sdSplit(e.Name)
			endpoints.Items = append(endpoints.Items, console.Resource{Name: ep[3], Target: ep,
				Fields: map[string]string{"IP address": vpcDash(e.Address), "Port": strconv.Itoa(int(e.Port)), "Network": vpcDash(e.Network),
					"Annotations": sdPairs(e.Annotations)},
				Actions: sdEndpointActions(e)})
		}
		endpoints.Total = len(endpoints.Items)
		props := []console.Property{{Label: "Service name", Value: path[2]}, {Label: "Namespace", Value: path[1]}, {Label: "Region", Value: path[0]},
			{Label: "Annotations", Value: sdPairs(v.Annotations)}, {Label: "UID", Value: v.UID}, {Label: "Name", Value: v.Name}}
		add := []console.Action{sdAddEndpoint(p.networkNames(context.Background(), project))}
		if sdGKEService(v) {
			add = sdGKEActions(add...)
		}
		return console.Detail{Title: path[2], Heading: "Service details", Sections: []console.Section{
			{ID: "endpoints", Label: "Endpoints", Listing: endpoints, Note: serviceDirectoryNote, Actions: add},
			{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Properties: props}}},
		}}, nil
	}
	return console.Detail{Unavailable: fmt.Sprintf("a namespace is addressed by its region and name, a service by its namespace's and its own, not %v", path)}, nil
}

func (p sdScreen) detailActions(project string, path []string) []console.Action {
	sd := p.sd()
	if sd == nil {
		return nil
	}
	switch len(path) {
	case 2:
		n, err := sd.GetNamespace(sdPath(project, path))
		if err != nil {
			return nil
		}
		del := sdNamespaceDelete(path[1])
		del.Leaves = true
		return []console.Action{sdNamespaceEdit(n), del}
	case 3:
		v, err := sd.GetService(sdPath(project, path))
		if err != nil {
			return nil
		}
		del := sdServiceDelete(path[2])
		del.Leaves = true
		out := []console.Action{sdAddEndpoint(p.networkNames(context.Background(), project)), sdServiceEdit(v), del}
		if sdGKEService(v) {
			return sdGKEActions(out...)
		}
		return out
	case 4:
		e, err := sd.GetEndpoint(sdPath(project, path))
		if err != nil {
			return nil
		}
		return sdEndpointActions(e)
	}
	return nil
}

func (p sdScreen) actAt(project string, path []string, action string, values map[string]string) error {
	sd := p.sd()
	if sd == nil {
		return errors.New(computeNotStarted)
	}
	if len(path) < 2 || len(path) > 4 {
		return fmt.Errorf("%s is not available here", action)
	}
	name := sdPath(project, path)
	switch {
	case action == "delete" && len(path) == 2:
		return sdErr(sd.DeleteNamespace(name))
	case action == "delete" && len(path) == 3:
		return sdErr(sd.DeleteService(name))
	case action == "delete" && len(path) == 4:
		return sdErr(sd.DeleteEndpoint(name))
	case action == "edit" && len(path) == 2:
		l, err := sdMap(values, "labels")
		if err != nil {
			return err
		}
		_, err = sd.UpdateNamespace(&servicedirectory.Namespace{Name: name, Labels: l}, []string{"labels"})
		return sdErr(err)
	case action == "edit" && len(path) == 3:
		a, err := sdMap(values, "annotations")
		if err != nil {
			return err
		}
		_, err = sd.UpdateService(&servicedirectory.Service{Name: name, Annotations: a}, []string{"annotations"})
		return sdErr(err)
	case (action == "edit" && len(path) == 4) || (action == "addendpoint" && len(path) == 3):
		a, err := sdMap(values, "annotations")
		if err != nil {
			return err
		}
		port, err := strconv.Atoi(strings.TrimSpace(values["port"]))
		if err != nil && strings.TrimSpace(values["port"]) != "" {
			return fmt.Errorf("port %q is not a number", values["port"])
		}
		e := &servicedirectory.Endpoint{Name: name, Address: strings.TrimSpace(values["address"]), Port: int32(port), Annotations: a}
		if n := strings.TrimSpace(values["network"]); n != "" && action == "addendpoint" {
			// Service Directory names a network by its project's number.
			e.Network = "projects/" + strconv.FormatInt(resource.ProjectNumber(project), 10) + "/locations/global/networks/" + n
		}
		if action == "addendpoint" {
			_, err = sd.CreateEndpoint(name, strings.TrimSpace(values["name"]), e)
		} else {
			_, err = sd.UpdateEndpoint(e, []string{"address", "port", "annotations"})
		}
		return sdErr(err)
	}
	return fmt.Errorf("%s is not available here", action)
}

// ---- Permissions ----

func (sdScreen) PolicyOn(_ context.Context, path []string) *console.PolicyTarget {
	switch len(path) {
	case 2:
		return &console.PolicyTarget{Link: serviceDirectoryPermissionsLink, RoleHelp: roleHelp("Service Directory", "roles/servicedirectory.viewer")}
	case 3:
		return &console.PolicyTarget{Link: serviceDirectoryPermissionsLink, RoleHelp: roleHelp("Service Directory", "roles/servicedirectory.editor")}
	}
	return nil
}

func (p sdScreen) GetPolicy(ctx context.Context, project string, path []string) (console.Policy, error) {
	if p.sd() == nil {
		return console.Policy{}, errors.New(computeNotStarted)
	}
	return getProtoPolicy(ctx, p.sd().V1API(), sdPath(project, path))
}

func (p sdScreen) SetPolicy(ctx context.Context, project string, path []string, pol console.Policy) error {
	if p.sd() == nil {
		return errors.New(computeNotStarted)
	}
	return setProtoPolicy(ctx, p.sd().V1API(), sdPath(project, path), pol)
}

func (p sdScreen) TestPermissions(ctx context.Context, project string, path []string, perms []string) ([]string, error) {
	if p.sd() == nil {
		return nil, errors.New(computeNotStarted)
	}
	return testProtoPermissions(ctx, p.sd().V1API(), sdPath(project, path), perms)
}

var (
	_ console.PolicyEditor = serviceDirectoryServicesProvider{}
	_ console.PolicyEditor = serviceDirectoryNamespacesProvider{}
	_ console.PathActor    = serviceDirectoryServicesProvider{}
	_ console.Driller      = serviceDirectoryNamespacesProvider{}
	_ console.PageCreator  = serviceDirectoryServicesProvider{}
	_ console.Creator      = serviceDirectoryNamespacesProvider{}
)
