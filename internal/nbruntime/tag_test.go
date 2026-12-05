package nbruntime

import (
	"archive/tar"
	"io"
	"regexp"
	"strings"
	"testing"
)

// The tag is the build context's hash, and Tar holds the whole context.
func TestTagAndTar(t *testing.T) {
	tag := Tag()
	if !regexp.MustCompile(`^cloudburrow/notebook-runtime:[0-9a-f]{16}$`).MatchString(tag) {
		t.Fatalf("Tag() = %q", tag)
	}
	r, err := Tar()
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(r)
	var names []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
	if strings.Join(names, ",") != "Dockerfile,cloudburrow_colab.py,relay.py,requirements.txt,spark.txt,build-requirements.txt,fetch_gcloud.py,cloudburrow_endpoints.py,jupyter_server_config.py,ipython_kernel_config.py,overrides.json,plugins-aiohttp.patch,apply_patch.py" {
		t.Fatalf("tar holds %v", names)
	}
}
