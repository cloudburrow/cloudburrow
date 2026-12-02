package main

// Dataform's Connect with Git through Developer Connect (#2299), as
// Google's console has it (docs.cloud.google.com/dataform/docs/connect-repository,
// read 2026-12-02): in the Link to remote repository pane, under Remote Git
// repository protocol, Developer Connect; then a repository from the
// repository menu, a git repository link of an existing connection, or
// Link new repository, which links one (through a new connection when
// none fits); then "select your remote repository and the default branch",
// the branch from the linked repository's branches (Developer Connect's
// FetchGitRefs). Link saves git_remote_settings.git_repository_link with
// the link's clone URI, so git runs with the link's read-write token.
//
// Every repository here is one of this instance's Secure Source Manager
// repositories: no hosted provider (GitHub, GitLab, Bitbucket) is
// reachable from an instance. Developer Connect and Secure Source Manager
// are read and changed through their official clients on the Run port, as
// an SDK would.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	developerconnect "cloud.google.com/go/developerconnect/apiv1"
	dcpb "cloud.google.com/go/developerconnect/apiv1/developerconnectpb"
	ssmpb "cloud.google.com/go/securesourcemanager/apiv1/securesourcemanagerpb"
	"google.golang.org/api/iterator"

	runadapter "github.com/cloudburrow/cloudburrow/internal/adapter/run"
	"github.com/cloudburrow/cloudburrow/internal/console"
)

const (
	// dataformDevConnect is Connect with Git's Developer Connect choice.
	dataformDevConnect = "developerconnect"
	// dataformDevConnectNeedsRun is why the choice is unavailable.
	dataformDevConnectNeedsRun = "Developer Connect is served on Cloud Run's port: start the instance with --services run (and securesourcemanager) to connect through it."
)

// dataformDevConnectIDRE is Developer Connect's ID rule for connections
// and links.
var dataformDevConnectIDRE = regexp.MustCompile(`^[a-z]([a-z0-9\-]{0,61}[a-z0-9])?$`)

// ssm is Secure Source Manager's console provider over the Run port,
// whose clients this file shares; ok is false without the Run port.
func (p dataformProvider) ssm() (sourceManagerProvider, bool) {
	if p.svc == nil || p.svc.runAddr == nil || p.svc.runAddr() == "" {
		return sourceManagerProvider{}, false
	}
	return sourceManagerProvider{b: runBuildsProvider{runAddr: p.svc.runAddr}}, true
}

// dataformDevConnectChoices are what Developer Connect offers the form:
// the project's git repository links with each one's branches, and for
// Link new repository its connections to Secure Source Manager instances,
// the instances, and the repositories each can link with their branches.
type dataformDevConnectChoices struct {
	links      []*dcpb.GitRepositoryLink
	linkBranch map[string][]string // link name -> branches
	conns      []*dcpb.Connection
	connRepos  map[string][]string // connection -> clone URIs it can link
	instances  []string
	instRepos  map[string][]string // instance -> clone URIs
	repoBranch map[string][]string // clone URI -> branches
	repoName   map[string]string   // clone URI -> repository name
}

func (p dataformProvider) devConnectChoices(ctx context.Context, project string) (dataformDevConnectChoices, error) {
	ch := dataformDevConnectChoices{linkBranch: map[string][]string{}, connRepos: map[string][]string{}, instRepos: map[string][]string{},
		repoBranch: map[string][]string{}, repoName: map[string]string{}}
	sm, ok := p.ssm()
	if !ok {
		return ch, errors.New(dataformDevConnectNeedsRun)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	instances, err := sm.instances(ctx, project)
	if err != nil {
		return ch, err
	}
	for _, in := range instances {
		ch.instances = append(ch.instances, in.GetName())
		repos, err := sm.repositories(ctx, in)
		if err != nil {
			return ch, err
		}
		for _, r := range repos {
			uri := r.GetUris().GetGitHttps()
			ch.instRepos[in.GetName()] = append(ch.instRepos[in.GetName()], uri)
			ch.repoName[uri] = r.GetName()
			ch.repoBranch[uri] = dataformSSMBranches(ctx, r)
		}
	}
	err = sm.withDevConnect(ctx, func(c *developerconnect.Client) error {
		for _, conn := range runadapter.DeveloperConnectConnections(project) {
			if conn.GetSecureSourceManagerInstanceConfig() == nil {
				continue
			}
			ch.conns = append(ch.conns, conn)
			it := c.FetchLinkableGitRepositories(ctx, &dcpb.FetchLinkableGitRepositoriesRequest{Connection: conn.GetName()})
			for {
				r, err := it.Next()
				if err == iterator.Done {
					break
				}
				if err != nil {
					return err
				}
				ch.connRepos[conn.GetName()] = append(ch.connRepos[conn.GetName()], r.GetCloneUri())
			}
			for _, l := range runadapter.DeveloperConnectLinks(conn.GetName()) {
				ch.links = append(ch.links, l)
				var branches []string
				it := c.FetchGitRefs(ctx, &dcpb.FetchGitRefsRequest{GitRepositoryLink: l.GetName(), RefType: dcpb.FetchGitRefsRequest_BRANCH})
				for {
					b, err := it.Next()
					if err != nil {
						// A link whose repository is gone offers no
						// branch: Another branch still names one.
						break
					}
					branches = append(branches, b)
				}
				ch.linkBranch[l.GetName()] = branches
			}
		}
		return nil
	})
	return ch, err
}

// dataformSSMBranches are a Secure Source Manager repository's branches,
// by name.
func dataformSSMBranches(ctx context.Context, r *ssmpb.Repository) []string {
	bs, err := runadapter.SourceManagerBranches(ctx, r.GetName())
	if err != nil {
		return nil
	}
	var out []string
	for _, b := range bs {
		out = append(out, b.Name)
	}
	sort.Strings(out)
	return out
}

// dataformDevConnectFields are the Developer Connect choice's fields,
// shown while it is chosen: link is the repository's link (Edit Git
// connection), branch its default branch.
func (p dataformProvider) dataformDevConnectFields(ctx context.Context, project, link, branch string) ([]console.Field, string) {
	ch, err := p.devConnectChoices(ctx, project)
	if err != nil {
		if _, ok := p.ssm(); !ok {
			return nil, dataformDevConnectNeedsRun
		}
		return []console.Field{{Name: "gitLink", Label: "Repository", Type: "text", ShowWhen: "auth=" + dataformDevConnect, Default: link,
			Help: "Developer Connect cannot be read (" + err.Error() + "): name the git repository link, projects/PROJECT/locations/LOCATION/connections/CONNECTION/gitRepositoryLinks/LINK."},
			{Name: "dcOtherBranch", Label: "Default remote branch name", Type: "text", ShowWhen: "auth=" + dataformDevConnect, Default: branch}}, ""
	}
	show := "auth=" + dataformDevConnect
	newLink := show + "&!gitLink"
	another := map[string]string{"": "Another branch…"}

	// The repository menu: each link, then Link new repository.
	repoOpts, repoLabels := []string{}, map[string]string{"": "Link new repository"}
	for _, l := range ch.links {
		repoOpts = append(repoOpts, l.GetName())
		repoLabels[l.GetName()] = dataformCloneLabel(l.GetCloneUri()) + " (" + lastSegment(strings.SplitN(l.GetName(), "/gitRepositoryLinks/", 2)[0]) + ")"
	}
	if link == "" && len(repoOpts) > 0 {
		link = repoOpts[0]
	}
	repoOpts = append(repoOpts, "")

	// Link new repository: an existing connection, or a new one to an
	// instance.
	connOpts, connLabels := []string{}, map[string]string{"": "Create new connection"}
	for _, c := range ch.conns {
		connOpts = append(connOpts, c.GetName())
		connLabels[c.GetName()] = lastSegment(c.GetName()) + " (" + locationOf(c.GetName()) + ", " + lastSegment(c.GetSecureSourceManagerInstanceConfig().GetInstance()) + ")"
	}
	connOpts = append(connOpts, "")
	instLabels := map[string]string{}
	for _, in := range ch.instances {
		instLabels[in] = lastSegment(in) + " (" + locationOf(in) + ")"
	}
	repoLabelsNew := map[string]string{}
	var linkRepoWhen []console.ConditionalOptions
	for _, c := range ch.conns {
		linkRepoWhen = append(linkRepoWhen, console.ConditionalOptions{When: "linkConnection=" + c.GetName(), Options: ch.connRepos[c.GetName()]})
	}
	for _, in := range ch.instances {
		linkRepoWhen = append(linkRepoWhen, console.ConditionalOptions{When: "linkConnection=&linkInstance=" + in, Options: ch.instRepos[in]})
	}
	for uri := range ch.repoName {
		repoLabelsNew[uri] = dataformCloneLabel(uri)
	}

	// The default branch: the chosen repository's branches, then Another
	// branch.
	var branchWhen []console.ConditionalOptions
	withAnother := func(bs []string, keep string) []string {
		out := append([]string{}, bs...)
		if keep != "" && !slices.Contains(out, keep) {
			out = append(out, keep)
			sort.Strings(out)
		}
		return append(out, "")
	}
	for _, l := range ch.links {
		keep := ""
		if l.GetName() == link {
			keep = branch
		}
		branchWhen = append(branchWhen, console.ConditionalOptions{When: "gitLink=" + l.GetName(), Options: withAnother(ch.linkBranch[l.GetName()], keep)})
	}
	for uri, bs := range ch.repoBranch {
		branchWhen = append(branchWhen, console.ConditionalOptions{When: "gitLink=&linkRepo=" + uri, Options: withAnother(bs, "")})
	}
	sort.Slice(branchWhen, func(i, j int) bool { return branchWhen[i].When < branchWhen[j].When })
	if branch == "" {
		branch = "main"
	}
	instDefault := ""
	if len(ch.instances) > 0 {
		instDefault = ch.instances[0]
	}
	linkHelp := "A Developer Connect git repository link to one of this instance's Secure Source Manager repositories."
	if len(ch.links) == 0 {
		linkHelp = "No repository is linked through Developer Connect yet: Link new repository links one."
	}
	newHelp := "Secure Source Manager repositories this connection's instance has; Link makes their git repository link."
	if len(ch.instances) == 0 {
		newHelp = "This project has no Secure Source Manager instance: create one, and a repository on it, on the Secure Source Manager page."
	}
	return []console.Field{
		{Name: "gitLink", Label: "Repository", Type: "select", ShowWhen: show, Default: link, Options: repoOpts, OptionLabels: repoLabels, Help: linkHelp},
		{Name: "linkConnection", Label: "Connection", Type: "select", ShowWhen: newLink, Options: connOpts, OptionLabels: connLabels, Help: "A connection to a Secure Source Manager instance, or Create new connection."},
		{Name: "connectionId", Label: "Connection name", Type: "text", Required: true, ShowWhen: newLink + "&!linkConnection",
			Pattern: dataformDevConnectIDRE.String(),
			Help:    "Made in the instance's region, which Google requires it to match."},
		{Name: "linkInstance", Label: "Instance", Type: "select", ShowWhen: newLink + "&!linkConnection", Options: ch.instances, OptionLabels: instLabels,
			Default: instDefault},
		{Name: "linkRepo", Label: "Repository to link", Type: "select", Required: true, ShowWhen: newLink, OptionsWhen: linkRepoWhen,
			OptionLabels: repoLabelsNew, Help: newHelp},
		{Name: "dcBranch", Label: "Default remote branch name", Type: "select", ShowWhen: show, Default: branch, OptionsWhen: branchWhen,
			Options: []string{""}, OptionLabels: another, Help: "The linked repository's branches. For one it does not have yet, choose Another branch."},
		{Name: "dcOtherBranch", Label: "Branch name", Type: "text", Required: true, ShowWhen: show + "&!dcBranch",
			Help: "The remote's main development branch, such as main: the first Push to it creates it."},
	}, ""
}

// dataformCloneLabel names a Secure Source Manager clone URI by its
// repository.
func dataformCloneLabel(uri string) string {
	i := strings.LastIndex(uri, "/")
	if i < 0 {
		return uri
	}
	return strings.TrimSuffix(uri[i+1:], ".git") + " — " + uri
}

// devConnectRemote is the link and clone URI Link saves for the
// Developer Connect choice, linking the repository first for Link new
// repository (and making its connection for Create new connection).
func (p dataformProvider) devConnectRemote(ctx context.Context, project string, values map[string]string) (link, uri string, err error) {
	sm, ok := p.ssm()
	if !ok {
		return "", "", errors.New(dataformDevConnectNeedsRun)
	}
	if link = strings.TrimSpace(values["gitLink"]); link != "" {
		err = sm.withDevConnect(ctx, func(c *developerconnect.Client) error {
			l, err := c.GetGitRepositoryLink(ctx, &dcpb.GetGitRepositoryLinkRequest{Name: link})
			if err != nil {
				return err
			}
			uri = l.GetCloneUri()
			return nil
		})
		return link, uri, err
	}
	uri = strings.TrimSpace(values["linkRepo"])
	if uri == "" {
		return "", "", errors.New("choose the repository to link")
	}
	conn := strings.TrimSpace(values["linkConnection"])
	err = sm.withDevConnect(ctx, func(c *developerconnect.Client) error {
		if conn == "" {
			id, inst := strings.TrimSpace(values["connectionId"]), strings.TrimSpace(values["linkInstance"])
			if !dataformDevConnectIDRE.MatchString(id) {
				return fmt.Errorf("connection name %q: lowercase letters, digits and hyphens, starting with a letter, at most 63", id)
			}
			if !strings.Contains(inst, "/instances/") {
				return errors.New("choose the Secure Source Manager instance")
			}
			parent := inst[:strings.Index(inst, "/instances/")]
			op, err := c.CreateConnection(ctx, &dcpb.CreateConnectionRequest{Parent: parent, ConnectionId: id,
				Connection: &dcpb.Connection{ConnectionConfig: &dcpb.Connection_SecureSourceManagerInstanceConfig{
					SecureSourceManagerInstanceConfig: &dcpb.SecureSourceManagerInstanceConfig{Instance: inst}}}})
			if err != nil {
				return err
			}
			made, err := op.Wait(ctx)
			if err != nil {
				return err
			}
			conn = made.GetName()
		}
		id := dataformLinkID(uri, runadapter.DeveloperConnectLinks(conn))
		op, err := c.CreateGitRepositoryLink(ctx, &dcpb.CreateGitRepositoryLinkRequest{Parent: conn, GitRepositoryLinkId: id,
			GitRepositoryLink: &dcpb.GitRepositoryLink{CloneUri: uri}})
		if err != nil {
			return err
		}
		l, err := op.Wait(ctx)
		if err != nil {
			return err
		}
		link = l.GetName()
		return nil
	})
	return link, uri, err
}

// dataformLinkID is a new link's ID: the repository's, as Developer
// Connect's console names a link after its repository, with a number
// after it while the connection has that ID.
func dataformLinkID(uri string, existing []*dcpb.GitRepositoryLink) string {
	base := strings.ToLower(strings.TrimSuffix(uri[strings.LastIndex(uri, "/")+1:], ".git"))
	base = regexp.MustCompile(`[^-a-z0-9]+`).ReplaceAllString(base, "-")
	base = strings.Trim(base, "-")
	if base == "" || base[0] < 'a' || base[0] > 'z' {
		base = "repo-" + base
	}
	if len(base) > 56 {
		base = strings.TrimRight(base[:56], "-")
	}
	taken := map[string]bool{}
	for _, l := range existing {
		taken[lastSegment(l.GetName())] = true
	}
	id := base
	for n := 2; taken[id]; n++ {
		id = fmt.Sprintf("%s-%d", base, n)
	}
	return id
}
