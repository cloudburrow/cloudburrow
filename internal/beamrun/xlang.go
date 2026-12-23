package beamrun

// Google's Xlang Flex Templates (#2256): the Java templates with a Python
// UDF (GCS_Text_to_BigQuery_Xlang, PubSub_to_BigQuery_Xlang, ...), whose
// @Template is TemplateType.XLANG and whose launcher image is the
// templates-maven-plugin's Dockerfile-template-xlang: Google's Java
// launcher with Python and Apache Beam copied in, and a virtual
// environment with Beam at the path Beam's Java PythonService bootstraps
// one at (bootstrap_beam_venv.py: ~/.apache_beam/cache/venvs/
// py-PYVER-beam-BEAMVER-SHA1(extra packages)), so that the pipeline's
// PythonExternalTransform starts its Python expansion service from it
// rather than pip-installing Beam from PyPI.
//
// Here the launcher image is built locally, with no network, from the
// Python SDK container the job's Python workers run (Python 3.12, Beam
// BeamVersion) and the JDK of the Java SDK container the Java workers
// run; the virtual environment is made with the image's own Beam
// (--system-site-packages). The module's build is mounted as the Java
// launcher's classpath, as for the other provided Flex Templates.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/dockergc"
	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
)

// xlangSuffix ends an Xlang template's launcher image's name (its
// flexContainerName, googlecloud-to-googlecloud-xlang).
const xlangSuffix = "-xlang"

// IsXlang answers whether t is an Xlang template: a Java Flex Template
// whose launcher also has Python.
func (t ProvidedTemplate) IsXlang() bool {
	return t.Flex && t.Language == "JAVA" && strings.HasSuffix(t.Container, xlangSuffix)
}

// xlangVenv is the virtual environment Beam's bootstrap_beam_venv.py
// answers for Python pyVersion and no extra packages (the SHA-1 of "").
func xlangVenv(pyVersion string) string {
	return "/root/.apache_beam/cache/venvs/py-" + pyVersion + "-beam-" + BeamVersion + "-da39a3ee5e6b4b0d3255bfef95601890afd80709"
}

// xlangDockerfile is the Xlang launcher image's Dockerfile.
const xlangDockerfile = `FROM %[2]s AS jdk
FROM %[1]s
COPY --from=jdk /opt/java/openjdk /opt/java/openjdk
ENV JAVA_HOME=/opt/java/openjdk
ENV PATH=/opt/java/openjdk/bin:$PATH
RUN python -m venv --system-site-packages %[3]s && %[3]s/bin/python -c "import apache_beam"
`

// BuildXlangLauncher builds the Xlang templates' launcher image, unless
// it is built, and answers its tag, which names its Dockerfile's hash.
func (p *Provided) BuildXlangLauncher(ctx context.Context) (string, error) {
	p.yamlMu.Lock()
	defer p.yamlMu.Unlock()
	df := fmt.Sprintf(xlangDockerfile, PythonImages[LauncherImage], JavaImages[providedJava], xlangVenv(LauncherImage))
	h := sha256.Sum256([]byte(df))
	tag := "cloudburrow.local/dataflow-templates/xlang-launcher:" + hex.EncodeToString(h[:])[:24]
	// The image is shared by every instance on the machine (its tag is
	// its content's): the instance references it, so another instance's
	// stop keeps it while this one uses it (#2597).
	if err := dockergc.Reference(ctx, p.D.docker, p.D.Instance, tag); err == nil {
		return tag, nil
	}
	for _, img := range []string{PythonImages[LauncherImage], JavaImages[providedJava]} {
		if _, err := p.D.docker(ctx, "image", "inspect", img); err != nil {
			if out, err := p.D.docker(ctx, "pull", "-q", img); err != nil {
				return "", fmt.Errorf("pull %s: %s", img, out)
			}
		}
	}
	dir := filepath.Join(p.Cache, "dataflow-templates")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(dir, "xlang-image-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if err := os.WriteFile(filepath.Join(tmp, "Dockerfile"), []byte(df), 0o644); err != nil {
		return "", err
	}
	args := []string{"build", "--network", "none", "-q", "-t", tag}
	if p.D.Instance != "" {
		args = append(args, "--label", dockergc.InstanceLabel+"="+p.D.Instance)
	}
	args = append(args, tmp)
	p.D.logf("dataflow: building the Xlang templates' launcher image (DataflowTemplates %s)", TemplatesRelease)
	if b, err := hostdocker.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
		return "", fmt.Errorf("build the Xlang templates' launcher image: %v: %s", err, lastLines(string(b), 5))
	}
	if err := dockergc.Reference(ctx, p.D.docker, p.D.Instance, tag); err != nil {
		return "", err
	}
	return tag, nil
}
