package beamrun

// The yaml module's templates (#2266 round 5): DataflowTemplates' yaml/
// module, Beam YAML pipelines (yaml/src/main/yaml/NAME.yaml, Jinja
// templates of a pipeline) that Google ships in one Python launcher
// image, gcr.io/dataflow-templates/pipeline-yaml (their @Template's
// flexContainerName). Google's templates-maven-plugin builds it from
// Dockerfile-template-yaml: the module's main.py, the pipelines and their
// options/ files in /template, beside yaml-templates-index, a JSON map
// of each template's lowercased name to its pipeline's file
// (TemplatesStageMojo.prepareYamlTemplateFiles). main.py picks the
// pipeline by the goog-dataflow-provided-template-name label the job is
// launched with, renders it with the launch's parameters, merges the
// options files' parameters in and runs it with Beam YAML's main.
//
// Here the image is built on Yaml_Template's launcher (yaml.go), which
// has the same Beam, the JDK Beam's Java expansion services run with and
// the virtual environment Beam YAML's Python providers clone, with
// /template replaced by the yaml module's files. Its Java providers'
// expansion services are mounted at Beam's jar cache, as Yaml_Template's
// are, for the transforms the template's pipeline names (YAMLJarsFor);
// main.py's cache_provider_artifacts lists the other providers' jars by
// their Maven Central URL without fetching them.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/dockergc"
	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
)

const (
	// PipelineYAMLModule is the DataflowTemplates module the YAML
	// templates are built in; PipelineYAMLContainer their launcher
	// image's name (flexContainerName).
	PipelineYAMLModule    = "yaml"
	PipelineYAMLContainer = "pipeline-yaml"
	// pipelineYAMLIndex is the launcher's index file
	// (DockerfileGenerator.PYTHON_LAUNCHER_YAML_INDEX).
	pipelineYAMLIndex = "yaml-templates-index"
)

// pipelineYAMLDockerfile is the launcher image's Dockerfile: Yaml_Template's
// launcher with the yaml module's files as /template.
const pipelineYAMLDockerfile = `FROM %s
RUN rm -rf /template && mkdir -p /template
COPY template/ /template/
ENV FLEX_TEMPLATE_PYTHON_PY_FILE=main.py
WORKDIR /template
`

// yamlNameRE is an indented name: line.
var yamlNameRE = regexp.MustCompile(`^[ \t]+name:\s*['"]?([A-Za-z0-9_]+)['"]?\s*$`)

// yamlTemplateName is a YAML template file's template name: the first
// name: in its top-level template: section, or "" for a file without one
// (an options file).
func yamlTemplateName(b []byte) string {
	in := false
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimRight(l, "\r")
		switch {
		case l == "template:" || strings.HasPrefix(l, "template: "):
			in = true
		case in && l != "" && l[0] != ' ' && l[0] != '\t' && l[0] != '#':
			return ""
		case in:
			if m := yamlNameRE.FindStringSubmatch(l); m != nil {
				return m[1]
			}
		}
	}
	return ""
}

// PipelineYAMLIndex maps each YAML template in classes (the yaml module's
// build classes: its src/main/yaml files) by its lowercased name to its
// pipeline's file name, as yaml-templates-index does.
func PipelineYAMLIndex(classes string) (map[string]string, error) {
	files, err := filepath.Glob(filepath.Join(classes, "*.yaml"))
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		if n := yamlTemplateName(b); n != "" {
			out[strings.ToLower(n)] = filepath.Base(f)
		}
	}
	return out, nil
}

// PipelineYAMLText is the YAML template name's pipeline file (its Jinja
// template), from its module's build at dir.
func PipelineYAMLText(dir, name string) (string, error) {
	classes := filepath.Join(dir, "classes")
	idx, err := PipelineYAMLIndex(classes)
	if err != nil {
		return "", err
	}
	f, ok := idx[strings.ToLower(name)]
	if !ok {
		return "", fmt.Errorf("the DataflowTemplates %s %s build has no pipeline for %s", TemplatesRelease, PipelineYAMLModule, name)
	}
	b, err := os.ReadFile(filepath.Join(classes, f))
	return string(b), err
}

// BuildPipelineYAMLLauncher builds the yaml module's launcher image
// (pipelineYAMLDockerfile), unless it is built, and answers its tag: the
// module's build, Yaml_Template's launcher, and the image.
func (p *Provided) BuildPipelineYAMLLauncher(ctx context.Context) (string, error) {
	var name string
	for _, n := range moduleNames(PipelineYAMLModule) {
		name = n
		break
	}
	t, ok, err := p.Template(ctx, name)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("the DataflowTemplates %s build has no %s", TemplatesRelease, name)
	}
	base, err := p.BuildYAMLLauncher(ctx)
	if err != nil {
		return "", err
	}
	classes := filepath.Join(p.Dir(t.Module), "classes")
	dir := filepath.Join(p.Cache, "dataflow-templates", TemplatesRelease+"-"+PipelineYAMLContainer+"-launcher")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(dir, "image-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	h := sha256.New()
	write := func(rel string, b []byte) error {
		path := filepath.Join(tmp, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		fmt.Fprintf(h, "%s %d\n", rel, len(b))
		h.Write(b)
		return os.WriteFile(path, b, 0o644)
	}
	if err := write("Dockerfile", fmt.Appendf(nil, pipelineYAMLDockerfile, base.Image)); err != nil {
		return "", err
	}
	idx, err := PipelineYAMLIndex(classes)
	if err != nil {
		return "", err
	}
	if len(idx) == 0 {
		return "", fmt.Errorf("the DataflowTemplates %s %s build has no YAML templates", TemplatesRelease, PipelineYAMLModule)
	}
	// The template's files (Dockerfile-template-yaml's filesToCopy, the
	// union over the container's templates): main.py, its requirements,
	// every pipeline, the options files and the index.
	var files []string
	for _, f := range idx {
		files = append(files, f)
	}
	opts, err := filepath.Glob(filepath.Join(classes, "options", "*.yaml"))
	if err != nil {
		return "", err
	}
	for _, o := range opts {
		files = append(files, "options/"+filepath.Base(o))
	}
	files = append(files, "main.py", "requirements.txt")
	sort.Strings(files)
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(classes, filepath.FromSlash(f)))
		if err != nil {
			return "", fmt.Errorf("the DataflowTemplates %s %s build: %v", TemplatesRelease, PipelineYAMLModule, err)
		}
		if err := write("template/"+f, b); err != nil {
			return "", err
		}
	}
	ib, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return "", err
	}
	if err := write("template/"+pipelineYAMLIndex, ib); err != nil {
		return "", err
	}
	tag := "cloudburrow.local/dataflow-templates/" + PipelineYAMLContainer + ":" + hex.EncodeToString(h.Sum(nil))[:24]
	// The image is shared by every instance on the machine (its tag is
	// its content's): the instance references it, so another instance's
	// stop keeps it while this one uses it (#2597).
	if err := dockergc.Reference(ctx, p.D.docker, p.D.Instance, tag); err == nil {
		return tag, nil
	}
	args := []string{"build", "--network", "none", "-q", "-t", tag}
	if p.D.Instance != "" {
		args = append(args, "--label", dockergc.InstanceLabel+"="+p.D.Instance)
	}
	args = append(args, tmp)
	p.D.logf("dataflow: building the launcher image %s (DataflowTemplates %s)", PipelineYAMLContainer, TemplatesRelease)
	if b, err := hostdocker.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
		return "", fmt.Errorf("build the %s launcher image: %v: %s", PipelineYAMLContainer, err, lastLines(string(b), 5))
	}
	if err := dockergc.Reference(ctx, p.D.docker, p.D.Instance, tag); err != nil {
		return "", err
	}
	return tag, nil
}
