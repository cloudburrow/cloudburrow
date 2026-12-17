// Command cloudsqlmlimages builds the google_ml_integration images Cloud
// SQL for PostgreSQL's servers run (components.CloudSQLMLBuild, #2420,
// #2429), and the Agent Platform integration images Cloud SQL for MySQL's
// run (components.CloudSQLMySQLMLBuild, #2428, #2732), ahead of an
// instance: one for each version, with the tag, Dockerfile and build
// arguments the CLI uses, so an instance that finds one built uses it
// (cloudsqlMLImage references it and loads it into its cluster) instead
// of building it.
//
//	go run ./tools/cloudsqlmlimages -versions POSTGRES_17 -save "$RUNNER_TEMP/cloudsql-ml-17.tar"
//	go run ./tools/cloudsqlmlimages -versions MYSQL_8_4 -save "$RUNNER_TEMP/cloudsql-ml-mysql-8.4.tar"
//
// Google's extensions page lists google_ml_integration on every
// PostgreSQL 12+ instance with no condition, so every such server runs
// its version's image (#2556), as every MySQL 8.0.36+ server runs its
// (#2732: mysql.ml_embedding and mysql.ml_predict_row are on every such
// server, failing without the setting), and the first server of a
// version on an instance would otherwise wait for its build (12 to 30 s
// on an M-series Mac, a minute or more on a cold CI runner). CI builds each version's
// image once a run (ci.yml's cloudsql-ml-images) and the parts whose
// instance serves Cloud SQL load it (.github/actions/load-cloudsql-ml-images).
// The images are built for this machine's Docker platform.
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
)

func main() {
	versions := flag.String("versions", "POSTGRES_12,POSTGRES_13,POSTGRES_14,POSTGRES_15,POSTGRES_16,POSTGRES_17,POSTGRES_18,MYSQL_8_0,MYSQL_8_4,MYSQL_9_7", "comma-separated database versions")
	save := flag.String("save", "", "write the built images to this file with docker save")
	flag.Parse()
	ctx := context.Background()
	var tags []string
	for _, v := range strings.Split(*versions, ",") {
		v = strings.TrimSpace(v)
		tag, args, ok := components.CloudSQLMLBuild(v)
		buildContext := components.CloudSQLMLContext
		if !ok {
			// MySQL's (#2428, #2732).
			tag, args, ok = components.CloudSQLMySQLMLBuild(v)
			buildContext = components.CloudSQLMySQLMLContext
		}
		if !ok {
			fail("%s has no Agent Platform integration image", v)
		}
		tags = append(tags, tag)
		if exec.CommandContext(ctx, "docker", "image", "inspect", tag).Run() == nil {
			fmt.Fprintf(os.Stderr, "%s is built\n", tag)
			continue
		}
		a := []string{"build", "-t", tag}
		for _, x := range args {
			a = append(a, "--build-arg", x)
		}
		tarball, err := buildContext()
		if err != nil {
			fail("the build context of %s: %v", v, err)
		}
		start := time.Now()
		cmd := exec.CommandContext(ctx, "docker", append(a, "-")...)
		cmd.Stdin = bytes.NewReader(tarball)
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		if err := cmd.Run(); err != nil {
			fail("docker build %s: %v", tag, err)
		}
		fmt.Fprintf(os.Stderr, "%s: %s built in %s\n", v, tag, time.Since(start).Round(time.Second))
	}
	if *save != "" {
		cmd := exec.CommandContext(ctx, "docker", append([]string{"save", "-o", *save}, tags...)...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			fail("docker save: %v", err)
		}
	}
	for _, t := range tags {
		fmt.Println(t)
	}
}

func fail(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "cloudsqlmlimages: "+format+"\n", a...)
	os.Exit(1)
}
