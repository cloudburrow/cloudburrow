package kafkaconnectimage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/components"
)

// dockerStandIn answers `docker image inspect` from present and turns a
// load into the brokers' image being present.
type dockerStandIn struct {
	present bool
	calls   []string
}

func (d *dockerStandIn) Run(_ context.Context, name string, args ...string) (string, error) {
	call := name + " " + strings.Join(args, " ")
	d.calls = append(d.calls, call)
	switch {
	case strings.HasPrefix(call, "docker image inspect "):
		if d.present {
			return "[]", nil
		}
		return "", errors.New("No such image")
	case strings.HasPrefix(call, "docker load "):
		d.present = true
		return "Loaded image: " + components.ManagedKafkaImage, nil
	}
	return "", errors.New("unexpected: " + call)
}

// A Connect build loads the brokers' image from the offline cache when
// Docker lacks it (#2695), so the build's FROM finds it and nothing is
// pulled; it leaves Docker alone when the image is there, or when nothing
// was prefetched (the build pulls it then, online).
func TestConnectBuildLoadsItsBaseFromTheCache2695(t *testing.T) {
	ctx := context.Background()
	archive := filepath.Join(t.TempDir(), "kafka.tar")
	if err := os.WriteFile(archive, []byte("archive"), 0o644); err != nil {
		t.Fatal(err)
	}

	d := &dockerStandIn{}
	if err := loadBase(ctx, d, archive); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"docker image inspect " + components.ManagedKafkaImage,
		"docker load --quiet --input " + archive,
		"docker image inspect " + components.ManagedKafkaImage,
	}
	if strings.Join(d.calls, "\n") != strings.Join(want, "\n") {
		t.Errorf("Docker lacking the image, loadBase ran\n%s\nwant\n%s", strings.Join(d.calls, "\n"), strings.Join(want, "\n"))
	}

	d = &dockerStandIn{present: true}
	if err := loadBase(ctx, d, archive); err != nil || len(d.calls) != 1 {
		t.Errorf("Docker holding the image, loadBase ran %q (%v), want one inspect", d.calls, err)
	}

	for _, a := range []string{"", filepath.Join(t.TempDir(), "missing.tar")} {
		d = &dockerStandIn{}
		if err := loadBase(ctx, d, a); err != nil {
			t.Fatal(err)
		}
		for _, c := range d.calls {
			if strings.HasPrefix(c, "docker load") {
				t.Errorf("archive %q: loadBase loaded with no cached archive: %q", a, d.calls)
			}
		}
	}
}
