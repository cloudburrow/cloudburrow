package sparkproc

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/cloudburrow/cloudburrow/internal/dockergc"
	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
)

// NodePython is the Python a cluster image version ships (#2490), which
// its nodes run in place of the Spark image's own (node/Dockerfile).
type NodePython struct {
	// Version is the Python's MAJOR.MINOR, as the image version's page
	// lists it.
	Version string
	// Fetch returns the host path of the Python build for the Docker
	// engine's architecture ("amd64" or "arm64"), fetching and checking
	// it on the first use.
	Fetch func(ctx context.Context, arch string) (string, error)
}

//go:embed node/Dockerfile
var nodeDockerfile []byte

var nodeMu sync.Mutex

// NodeTag is the node image's tag: a hash of the Spark image, the Python
// build's pinned file name and the Dockerfile, so a changed pin or
// Dockerfile is a new image. The file's name, not its path: prefetch
// builds it ahead under the same tag wherever the cache is (#2696).
func NodeTag(sparkImage, python string) string {
	h := sha256.New()
	h.Write([]byte(sparkImage))
	h.Write([]byte{0})
	h.Write([]byte(filepath.Base(python)))
	h.Write([]byte{0})
	h.Write(nodeDockerfile)
	return "cloudburrow/dataproc-node:" + hex.EncodeToString(h.Sum(nil))[:16]
}

// nodeImage builds rt's node image once, sparkImage with the image
// version's Python, labelled for the instance, and returns its tag.
func (d *Docker) nodeImage(ctx context.Context, sparkImage string, py *NodePython) (string, error) {
	nodeMu.Lock()
	defer nodeMu.Unlock()
	arch, err := hostdocker.CommandContext(ctx, "docker", "version", "-f", "{{.Server.Arch}}").Output()
	if err != nil {
		return "", fmt.Errorf("docker version: %v", err)
	}
	path, err := py.Fetch(ctx, strings.TrimSpace(string(arch)))
	if err != nil {
		return "", fmt.Errorf("Python %s for the cluster's nodes: %v", py.Version, err)
	}
	tag := NodeTag(sparkImage, path)
	if err := ensureBuilt(ctx, tag); err != nil {
		return "", err
	}
	// The image is shared by every instance on the machine (its tag is
	// its content's): the instance references it, so another instance's
	// stop keeps it while this one uses it (#2597).
	if err := dockergc.Reference(ctx, hostDocker, d.Instance, tag); err == nil {
		return tag, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	pr, pw := io.Pipe()
	go func() {
		tw := tar.NewWriter(pw)
		err := tw.WriteHeader(&tar.Header{Name: "Dockerfile", Mode: 0o644, Size: int64(len(nodeDockerfile))})
		if err == nil {
			_, err = tw.Write(nodeDockerfile)
		}
		if err == nil {
			err = tw.WriteHeader(&tar.Header{Name: "python.tar.gz", Mode: 0o644, Size: st.Size()})
		}
		if err == nil {
			_, err = io.Copy(tw, f)
		}
		if err == nil {
			err = tw.Close()
		}
		pw.CloseWithError(err)
	}()
	if err := ensureBase(ctx, sparkImage); err != nil {
		return "", err
	}
	args := []string{"build", "--build-arg", "BASE=" + sparkImage, "-t", tag}
	if d.Instance != "" {
		args = append(args, "--label", InstanceLabel+"="+d.Instance)
	}
	cmd := hostdocker.CommandContext(ctx, "docker", append(args, "-")...)
	cmd.Stdin = pr
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err = cmd.Run()
	pr.Close()
	if err != nil {
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		if len(lines) > 15 {
			lines = lines[len(lines)-15:]
		}
		return "", fmt.Errorf("docker build: %v: %s", err, strings.Join(lines, "\n"))
	}
	d.logf("spark: built the node image %s (Python %s) on %s", tag, py.Version, sparkImage)
	if err := dockergc.Reference(ctx, hostDocker, d.Instance, tag); err != nil {
		return "", err
	}
	return tag, nil
}
