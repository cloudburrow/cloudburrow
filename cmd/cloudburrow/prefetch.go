package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"text/tabwriter"
	"time"

	runadapter "github.com/cloudburrow/cloudburrow/internal/adapter/run"
	"github.com/cloudburrow/cloudburrow/internal/beamrun"
	"github.com/cloudburrow/cloudburrow/internal/bigqueryimage"
	"github.com/cloudburrow/cloudburrow/internal/buildpacks"
	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/dockergc"
	"github.com/cloudburrow/cloudburrow/internal/httpfetch"
	"github.com/cloudburrow/cloudburrow/internal/images"
	"github.com/cloudburrow/cloudburrow/internal/kafkaconnectimage"
	"github.com/cloudburrow/cloudburrow/internal/osvscan"
	"github.com/cloudburrow/cloudburrow/internal/prefetch"
	"github.com/cloudburrow/cloudburrow/internal/spannerimage"
	"github.com/cloudburrow/cloudburrow/internal/sparkproc"
	"github.com/cloudburrow/cloudburrow/internal/storageimage"
	"github.com/cloudburrow/cloudburrow/internal/terminal"
	"github.com/cloudburrow/cloudburrow/internal/tfconvert"
	"github.com/cloudburrow/cloudburrow/internal/version"
)

// offlinePlan is what `up` with this configuration downloads (#604): the
// node image, the storage image this CLI builds, the enabled backends'
// images, Knative's YAMLs when Cloud Run is enabled, and the console
// terminal's image when the console is (#824), which is optional: `up
// --offline` starts without it, and the terminal then cannot.
func offlinePlan(ctx context.Context, cfg config.Config, r prefetch.Runner) prefetch.Plan {
	plan := prefetch.Plan{NodeImage: cfg.Cluster.NodeImage, Images: map[string][]string{}}
	comps := components.NewLifecycleComponent(cfg.KubeconfigPath(), cfg, io.Discard)
	for _, b := range comps.Backends() {
		if b.Name == "storage" {
			continue // built by this CLI, below
		}
		if b.Image != "" && !images.IsLocal(b.Image) {
			plan.Images[b.Image] = append(plan.Images[b.Image], b.Name)
		}
	}
	// The Cloud SQL Auth Proxy a Cloud SQL volume runs beside a revision
	// (#1346), pulled by the node as a backend's image is.
	if serviceEnabled(cfg, config.ServiceRun) && sqlAdminEnabled(cfg) {
		plan.Images[runadapter.CloudSQLProxyImage] = append(plan.Images[runadapter.CloudSQLProxyImage], "cloud-sql-proxy")
	}
	// The managed connection pooler (#2141, #2386): PgBouncer beside a
	// pooled Cloud SQL for PostgreSQL or AlloyDB instance, of any version,
	// the default's too. Stored with the backends and imported before
	// anything starts, as the Auth Proxy is: as an on-demand image of the
	// postgres group, a pooled instance's node waited for it, and behind
	// CI's egress block it came only from the run's node-images-postgres
	// artifact, which main run 49089741994's sqlreplicas 8/21 could not
	// download (HTTP 403 from the API): TestCloudSQLManagedConnectionPooling's
	// instance never served (ImagePullBackOff).
	if serviceEnabled(cfg, config.ServiceCloudSQL) || serviceEnabled(cfg, config.ServiceAlloyDB) {
		plan.Images[components.PgBouncerImage] = append(plan.Images[components.PgBouncerImage], "pooler")
	}
	// Every Memorystore server image a resource can ask for (#2695): each
	// Redis and Valkey version's, and each line's previous maintenance
	// release (#2446), which a self-service maintenance moves from.
	// Optional, as up starts nothing of them, and imported in the
	// background, or by the server that runs one first
	// (memorystoreReleases), so the node pulls nothing.
	if serviceEnabled(cfg, config.ServiceMemorystore) {
		plan.Releases = append(plan.Releases, components.OnDemandNodeImages()["memorystore"]...)
	}
	// Managed Service for Apache Kafka's brokers (#2695): every cluster's
	// run the pinned apache/kafka, and Managed Kafka Connect's workers'
	// image is built from it. Not optional: up imports it into the nodes
	// before anything starts, as a backend's, and a Connect build loads
	// it into Docker from the cache (connectBaseArchive).
	if serviceEnabled(cfg, config.ServiceManagedKafka) {
		plan.Images[components.ManagedKafkaImage] = append(plan.Images[components.ManagedKafkaImage], "managedkafka")
	}
	// gcsfuse, which mounts a Cloud Storage volume's bucket (#1474).
	if serviceEnabled(cfg, config.ServiceRun) && serviceEnabled(cfg, config.ServiceStorage) {
		plan.Images[runadapter.GCSFuseImage] = append(plan.Images[runadapter.GCSFuseImage], "gcsfuse")
	}
	plan.Arch = daemonArch(ctx, r)
	// The images a resource asks for (#2696): optional, stored as
	// `prefetch --on-demand` chooses, and imported by `up` into the node
	// (or Docker) that asks for one, as it asks (onDemandImports).
	plan.OnDemand, plan.OnDemandHost = onDemandGroups(cfg, plan.Arch)
	// Google's builders, what they run and the runtimes they install are
	// linux/amd64 only (#2696); the build registry is the host's own.
	plan.OnDemandHostPlatform = map[string]string{}
	for _, ref := range append(buildpacks.Images(), buildpacks.RuntimeImageRefs()...) {
		plan.OnDemandHostPlatform[ref] = buildpacks.BuilderPlatform
	}
	// Zeppelin 0.10.1 (Dataproc 2.1 to 2.3's ZEPPELIN component) is too,
	// and runs under emulation on arm64 (#2759): kept as linux/amd64's.
	plan.OnDemandHostPlatform[dataprocZeppelinImage] = sparkproc.ZeppelinPlatform
	// MySQL 5.7's and 5.6's servers and XtraBackup 2.4 are linux/amd64
	// only, and an arm64 node runs them through binfmt_misc (#2768).
	plan.OnDemandNodePlatform = components.NodeImagePlatforms
	if needsStorageImage(cfg) {
		plan.Storage = true
		if bin, err := storageimage.Binary(plan.Arch); err == nil {
			plan.StorageImage = storageimage.Tag(bin)
		}
	}
	if serviceEnabled(cfg, config.ServiceBigQuery) {
		plan.BigQuery = true
		if tag, err := bigqueryimage.TagFor(plan.Arch); err == nil {
			plan.BigQueryImage = tag
		}
	}
	// The patched Spanner emulator this CLI embeds (#2029) is built, not
	// pulled; without one, Images keeps Google's image, which up runs.
	if serviceEnabled(cfg, config.ServiceSpanner) {
		if tag, err := spannerimage.TagFor(plan.Arch); err == nil {
			plan.SpannerImage = tag
			if refs := plan.Images[components.SpannerImage]; len(refs) == 1 && refs[0] == "spanner" {
				delete(plan.Images, components.SpannerImage)
			}
		}
	}
	if comps.NeedsKnative() {
		for _, m := range components.KnativeManifests() {
			plan.Knative = append(plan.Knative, prefetch.KnativeManifest{Name: m.Name, URL: m.URL, SHA256: m.SHA256})
		}
		ms := components.MetricsServerManifest()
		plan.Knative = append(plan.Knative, prefetch.KnativeManifest{Name: ms.Name, URL: ms.URL, SHA256: ms.SHA256})
		plan.Images[components.MetricsServerImage] = append(plan.Images[components.MetricsServerImage], "run")
	}
	if cfg.Endpoints.Console >= 0 {
		plan.Terminal = terminal.Image
	}
	return plan
}

// connectBaseArchive is the offline cache's archive of the brokers' image
// for a node of arch, which a Managed Kafka Connect build loads into
// Docker (#2695), or "" when the cache has none. The cache keeps an
// image under its platform's directory (images/linux-<arch>/, #2641) or,
// written before that, in images/ itself: the platform's is taken first.
func connectBaseArchive(stateDir, arch string) string {
	flat := prefetch.Cache{Dir: prefetch.CacheDir(stateDir)}.Path(prefetch.Artifact{Kind: prefetch.NodeImage, Ref: components.ManagedKafkaImage})
	for _, p := range []string{filepath.Join(filepath.Dir(flat), "linux-"+arch, filepath.Base(flat)), flat} {
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			return p
		}
	}
	return ""
}

// daemonArch is the Docker daemon's architecture, which is a kind node's.
// It falls back to this machine's when the daemon does not answer; the
// storage image's tag then names that architecture, which is right on
// every host where Docker runs natively or in a VM of the same kind.
func daemonArch(ctx context.Context, r prefetch.Runner) string {
	if out, err := r.Run(ctx, "docker", "version", "--format", "{{.Server.Arch}}"); err == nil {
		if a := strings.TrimSpace(out); a != "" {
			return a
		}
	}
	return runtime.GOARCH
}

// runPrefetch implements `cloudburrow prefetch`: it stores in the state
// directory everything `up` with the same flags would download.
func runPrefetch(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	args, tensorflow := takeFlag(args, "tensorflow-converter")
	args, keepImages := takeFlag(args, "keep-images")
	args, scanning, ecosystems := takeScanningFlag(args)
	onDemand, onDemandSet, args, err := splitFlag(args, "on-demand", false)
	if err != nil {
		return err
	}
	wantOnDemand, err := parseOnDemand(onDemand, onDemandSet)
	if err != nil {
		return err
	}
	dpVersions, dpVersionsSet, args, err := splitFlag(args, "dataproc-versions", false)
	if err != nil {
		return err
	}
	keepVersions, err := parseDataprocVersions(dpVersions, dpVersionsSet)
	if err != nil {
		return err
	}
	templates, templatesSet, args, err := splitFlag(args, "dataflow-templates", false)
	if err != nil {
		return err
	}
	modules, err := parseTemplateModules(templates, templatesSet)
	if err != nil {
		return err
	}
	cfg, err := config.Load(config.Options{Args: args, Output: stderr})
	if err != nil {
		return err
	}
	if tensorflow && !tfConverterEnabled(cfg) {
		return errors.New("--tensorflow-converter: the TensorFlow converter serves BigQuery ML, which this configuration does not enable")
	}
	// On the instance's compute host, when it has one (--compute, or what
	// its up recorded; #2209, #2641): from here every docker and kind this
	// process runs reaches the host's Docker, as up's do, so the plan is
	// for that Docker's architecture, the images are pulled or built there
	// and stored here, and the host's images are left in it (below). Its
	// up then pulls nothing: it loads and imports the rest from the cache.
	compute, err := connectCompute(ctx, cfg, stdout, false)
	if err != nil {
		return err
	}
	defer compute.Close()
	r := prefetch.ExecRunner{}
	plan := offlinePlan(ctx, cfg, r)
	if plan.Storage && plan.StorageImage == "" {
		return fmt.Errorf("the builtin storage image: %w", storageimage.ErrNotEmbedded)
	}
	if plan.BigQuery && plan.BigQueryImage == "" {
		return fmt.Errorf("the BigQuery emulator image: %w", bigqueryimage.ErrNotEmbedded)
	}
	// Without the patched Spanner emulator the plan stores Google's image,
	// which up would then run: said, not silent (#2392).
	if serviceEnabled(cfg, config.ServiceSpanner) && plan.SpannerImage == "" {
		_, why := spannerimage.TagFor(plan.Arch)
		fmt.Fprint(stderr, spannerFallbackWarning(plan.Arch, why))
	}
	if skipped := chooseOnDemand(&plan, wantOnDemand); len(skipped) > 0 {
		fmt.Fprintf(stdout, "not storing the on-demand images of %s (add --on-demand=%s to store them)\n",
			strings.Join(skipped, ", "), strings.Join(append([]string{"default"}, skipped...), ","))
	}
	// Only the Dataproc versions asked for (#2759): the whole group needs
	// about 70 GB while it is stored.
	if !keepDataprocGroup(&plan, cfg, keepVersions) && dpVersionsSet {
		return errors.New("--dataproc-versions: the dataproc group is not stored: enable dataproc and add --on-demand=dataproc")
	}
	// Keyed by the Docker's architecture (#2641): the images are for it.
	cache := prefetch.Cache{Dir: prefetch.CacheDir(cfg.StateDir), Arch: plan.Arch}
	fmt.Fprintf(stdout, "prefetching into %s for services %s\n", cache.Dir, servicesList(cfg))
	p := &prefetch.Prefetcher{
		Cache:  cache,
		Runner: r,
		Fetch:  components.FetchManifest,
		BuildStorage: func(ctx context.Context) (string, error) {
			return storageimage.Build(ctx, images.ExecRunner{}, plan.Arch, cfg.Name)
		},
		BuildBigQuery: func(ctx context.Context) (string, error) {
			return bigqueryimage.Build(ctx, images.ExecRunner{}, plan.Arch, cfg.Name)
		},
		BuildSpanner: func(ctx context.Context) (string, error) {
			return spannerimage.Build(ctx, images.ExecRunner{}, plan.Arch, cfg.Name)
		},
		BuildOnDemand: newOnDemandBuilder(cfg, plan.Arch, keepVersions, stdout).build,
		Node:          throwawayNode(cfg.Cluster.NodeImage),
		Platform:      "linux/" + plan.Arch,
		Out:           stdout,
		// Each image this run pulls or builds into Docker leaves it once
		// archived (#2759), unless --keep-images: up loads it from the
		// cache, so the machine holds it once. A compute host keeps
		// them: they are loaded back into its Docker below.
		DropImages: !keepImages && compute == nil,
		DropLast:   dataprocBaseImages(keepVersions),
		// The instance whose reference tags (dockergc.RefTag) this run's
		// builds make: the one each made is removed with its image.
		RefInstance: cfg.Name,
	}
	stored, err := p.Run(ctx, plan)
	if err != nil {
		return err
	}
	printStored(stdout, stored)
	if compute != nil {
		// What the host's Docker itself runs (the kind node image and the
		// images this CLI builds), loaded there from the cache when it
		// lacks them: an image already cached was not pulled or built on
		// the host by this run. The nodes' images go into the nodes once
		// up has made them, from the cache as well.
		l := &prefetch.Loader{Cache: cache, Runner: r, Out: stdout}
		if err := l.LoadHost(ctx, cache.Artifacts(plan)); err != nil {
			return fmt.Errorf("compute host %s: %w", compute.record.Target, err)
		}
		fmt.Fprintf(stdout, "The kind node image and the images this CLI builds are in %s's Docker; up imports the cluster's images into its nodes from the cache.\n",
			compute.record.Target)
	}
	// Managed Kafka Connect's plugins, which the workers' image is built
	// from on the first Connect cluster: stored where the build looks
	// first, so CI's managedkafka parts (instance-images) and an offline
	// machine fetch none of them.
	if serviceEnabled(cfg, config.ServiceManagedKafka) {
		dir := kafkaconnectimage.CacheDir(cache.Dir)
		o := kafkaconnectimage.FetchOptions{Options: httpfetch.Options{Logf: func(f string, a ...any) { fmt.Fprintf(stdout, f, a...) }}}
		if _, err := kafkaconnectimage.Fetch(ctx, dir, o); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Managed Kafka Connect's %d plugin downloads are in %s\n", len(kafkaconnectimage.Downloads()), dir)
	}
	if scanning {
		if !serviceEnabled(cfg, config.ServiceRun) {
			return errors.New("--vulnerability-scanning: Artifact Registry's scanning is served with Cloud Run, which this configuration does not enable")
		}
		fetcher := osvscan.Fetcher{Logf: func(f string, a ...any) { fmt.Fprintf(stdout, f, a...) }, Mirrors: osvMirrors(os.Getenv("CLOUDBURROW_OSV_MIRROR"))}
		n, err := fetcher.Prefetch(ctx, osvscan.Dir(cache.Dir), ecosystems...)
		if err != nil {
			return fmt.Errorf("vulnerability scanning: %w", err)
		}
		fmt.Fprintf(stdout, "OSV-Scanner %s and the OSV database of %s are in %s (%d bytes downloaded); Artifact Registry's scanning needs no network.\n",
			osvscan.Version, osvscan.SnapshotDate, osvscan.Dir(cache.Dir).DBDir(), n)
	}
	if len(modules) > 0 {
		if !serviceEnabled(cfg, config.ServiceDataflow) || !serviceEnabled(cfg, config.ServiceStorage) {
			return errors.New("--dataflow-templates: Google-provided templates are served with dataflow and storage, which this configuration does not enable both of")
		}
		// Asked for only: each module's Maven build takes minutes to an
		// hour and hundreds of MB. Built where a launch looks, the state
		// directory, so `up --offline` launches it with no network
		// (#2696).
		p := &beamrun.Provided{D: &beamrun.Docker{Logf: func(f string, a ...any) { fmt.Fprintf(stdout, f+"\n", a...) }},
			Cache: cfg.StateDir}
		for _, m := range modules {
			if err := p.BuildModule(ctx, m); err != nil {
				return fmt.Errorf("--dataflow-templates: %w", err)
			}
			// Every Beam expansion service a YAML template's pipeline
			// may need, which a launch would otherwise fetch (#2696).
			if err := p.StageModuleJars(ctx, m); err != nil {
				return fmt.Errorf("--dataflow-templates: %s: %w", m, err)
			}
			fmt.Fprintf(stdout, "Google-provided templates of DataflowTemplates %s are built in %s\n", m, p.Dir(m))
		}
	}
	if tensorflow {
		// Asked for only: the converter image is 2.3 GB, which `up`
		// otherwise builds on the first CREATE MODEL … TENSORFLOW
		// (#1775). Built into the host's Docker, where the converter runs
		// it, not into the cache.
		engine := tfConverterEngine(stdout)
		bctx, cancel := context.WithTimeout(ctx, tfconvert.BuildTimeout)
		defer cancel()
		if err := engine.Build(bctx); err != nil {
			return fmt.Errorf("the TensorFlow converter image: %w", err)
		}
		fmt.Fprintf(stdout, "TensorFlow converter image %s is in Docker; BigQuery ML's TENSORFLOW imports need no network.\n", engine.Image)
	}
	return nil
}

// osvMirrors are the release download bases the scanner and its database
// are fetched from before upstream (#1917): CLOUDBURROW_OSV_MIRROR's
// comma-separated bases when it is set (an organisation's own copy of a
// release's assets, or "none" for upstream only), else this CLI's own
// release and the latest one.
func osvMirrors(env string) []string {
	env = strings.TrimSpace(env)
	if env == "" {
		return osvscan.DefaultMirrors(version.Get().Version)
	}
	var m []string
	for _, b := range strings.Split(env, ",") {
		if b = strings.TrimSpace(b); b != "" && b != "none" {
			m = append(m, b)
		}
	}
	return m
}

// takeFlag removes a boolean flag (-name, --name, -name=true or
// --name=false) from args, which config.Load would refuse, and reports
// whether it was set.
func takeFlag(args []string, name string) ([]string, bool) {
	var out []string
	set := false
	for i, a := range args {
		if a == "--" {
			out = append(out, args[i:]...)
			break
		}
		f := strings.TrimLeft(a, "-")
		if !strings.HasPrefix(a, "-") || (f != name && !strings.HasPrefix(f, name+"=")) {
			out = append(out, a)
			continue
		}
		set = f == name || f == name+"=true"
	}
	return out, set
}

// throwawayNode starts a kind cluster of its own, under a name no instance
// uses and with a kubeconfig in a temporary directory, for prefetch to pull
// node images with; stop deletes it.
func throwawayNode(nodeImage string) func(ctx context.Context) (string, func(), error) {
	return func(ctx context.Context) (string, func(), error) {
		suffix := make([]byte, 4)
		if _, err := rand.Read(suffix); err != nil {
			return "", nil, err
		}
		dir, err := os.MkdirTemp("", "cloudburrow-prefetch-")
		if err != nil {
			return "", nil, err
		}
		name := "cloudburrow-prefetch-" + hex.EncodeToString(suffix)
		c, err := cluster.New(cluster.Options{Name: name, NodeImage: nodeImage, Kubeconfig: filepath.Join(dir, "kubeconfig")})
		if err != nil {
			_ = os.RemoveAll(dir)
			return "", nil, err
		}
		stop := func() {
			// Not the caller's context: an interrupted prefetch still
			// removes its cluster.
			dctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			_ = c.Delete(dctx)
			_ = os.RemoveAll(dir)
		}
		if _, err := c.Ensure(ctx, ""); err != nil {
			stop()
			return "", nil, describeClusterError(err)
		}
		nodes, err := (&images.Loader{ClusterName: name, Runner: images.ExecRunner{}}).Nodes(ctx)
		if err != nil {
			stop()
			return "", nil, err
		}
		return nodes[0], stop, nil
	}
}

func servicesList(cfg config.Config) string {
	var names []string
	for _, s := range cfg.EnabledServices() {
		names = append(names, string(s))
	}
	return strings.Join(names, ",")
}

// printStored lists what the cache holds for this configuration, with sizes,
// so what is copied to an air-gapped machine is known.
func printStored(w io.Writer, stored []prefetch.Stored) {
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SIZE\tKIND\tARTIFACT\tFOR")
	var total int64
	for _, s := range stored {
		total += s.Bytes
		note := s.What
		if s.Unpinned {
			note += " (named by tag in the pinned YAML, not by digest)"
		}
		if !s.Fresh {
			note += " (already cached)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", mib(s.Bytes), s.Kind, s.Ref, note)
	}
	_ = tw.Flush()
	fmt.Fprintf(w, "\n%d artifacts, %s in total. Copy the state directory to use them offline: `cloudburrow up --offline`.\n",
		len(stored), mib(total))
}

func mib(b int64) string {
	return fmt.Sprintf("%.1f MiB", float64(b)/(1<<20))
}

// offlineFlag takes up's -offline from the arguments.
func offlineFlag(args []string) (bool, []string, error) {
	v, found, rest, err := splitFlag(args, "offline", true)
	if err != nil || !found {
		return false, rest, err
	}
	switch v {
	case "true", "1", "":
		return true, rest, nil
	case "false", "0":
		return false, rest, nil
	}
	return false, nil, fmt.Errorf("invalid -offline %q", v)
}

// offlineCache is how `up` uses the cache: the plan, and the artifacts it
// resolves to.
type offlineCache struct {
	cache   prefetch.Cache
	plan    prefetch.Plan
	arts    []prefetch.Artifact
	offline bool
	runner  prefetch.Runner
	out     io.Writer
	// nodes imports into the cluster; set by up.
	nodes *images.Loader
	// loads records the images loaded into Docker from the cache, which
	// the instance's stop and delete remove (#2913); set by up.
	loads *dockergc.Loads
}

// newOfflineCache resolves the plan against the cache. With offline set it
// refuses, before anything is created, when an artifact is missing.
func newOfflineCache(ctx context.Context, cfg config.Config, offline bool, r prefetch.Runner, out io.Writer) (*offlineCache, error) {
	plan := offlinePlan(ctx, cfg, r)
	// The images for the Docker's architecture alone (#2641): an older
	// cache's are filed under their own platforms first, so an archive
	// prefetched where Docker was of another architecture is never loaded
	// here, and `up --offline` names it rather than start with it.
	cache := prefetch.Cache{Dir: prefetch.CacheDir(cfg.StateDir), Arch: plan.Arch}
	if err := cache.Migrate(out); err != nil {
		return nil, fmt.Errorf("the offline cache: %w", err)
	}
	oc := &offlineCache{cache: cache, plan: plan, arts: cache.Artifacts(plan), offline: offline, runner: r, out: out}
	if offline {
		if a, missing := cache.FirstMissing(oc.arts); missing {
			return nil, fmt.Errorf("up --offline: %w", cache.MissingError(a))
		}
	}
	return oc, nil
}

// use makes the installer read Knative's YAMLs from the cache, and points
// the node import at the instance's cluster.
func (o *offlineCache) use(comps *components.LifecycleComponent, cfg config.Config) {
	comps.Installer().Fetch = o.cache.Fetcher(o.plan, components.FetchManifest, o.offline)
	o.nodes = &images.Loader{ClusterName: cfg.ClusterName(), Runner: images.ExecRunner{}}
	o.loads = dockergc.LoadsIn(cfg.InstanceDir())
}

func (o *offlineCache) loader() *prefetch.Loader {
	return &prefetch.Loader{Cache: o.cache, Runner: o.runner, Nodes: o.nodes, Out: o.out, Record: o.loads}
}

// offlineHostComponent loads the cached node and storage images into
// Docker before the cluster is created, so kind finds the node image and
// the storage image is not rebuilt from a base it would have to pull.
type offlineHostComponent struct{ c *offlineCache }

func (h offlineHostComponent) Name() string { return "offline-cache-host" }
func (h offlineHostComponent) Start(ctx context.Context) error {
	return h.c.loader().LoadHost(ctx, h.c.arts)
}
func (h offlineHostComponent) Stop(context.Context) error { return nil }

// offlineNodesComponent imports the cached backend and Knative images into
// the cluster's nodes before anything that runs them is applied.
type offlineNodesComponent struct{ c *offlineCache }

func (n offlineNodesComponent) Name() string { return "offline-cache-nodes" }
func (n offlineNodesComponent) Start(ctx context.Context) error {
	if n.c.nodes == nil {
		return errors.New("offline cache: no cluster to import into")
	}
	return n.c.loader().LoadNodes(ctx, n.c.arts)
}
func (n offlineNodesComponent) Stop(context.Context) error { return nil }

// takeScanningFlag removes --vulnerability-scanning, alone or with
// =Ecosystem,Ecosystem, from args (#1912).
func takeScanningFlag(args []string) ([]string, bool, []string) {
	var out, ecosystems []string
	set := false
	for i, a := range args {
		if a == "--" {
			out = append(out, args[i:]...)
			break
		}
		name, value, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if strings.HasPrefix(a, "-") && name == "vulnerability-scanning" {
			set = true
			if hasValue {
				for _, e := range strings.Split(value, ",") {
					if e = strings.TrimSpace(e); e != "" {
						ecosystems = append(ecosystems, e)
					}
				}
			}
			continue
		}
		out = append(out, a)
	}
	return out, set, ecosystems
}
