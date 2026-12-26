//go:build browser

package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"

	"github.com/cloudburrow/cloudburrow/internal/byoc/awsprov/awsfake"
	"github.com/cloudburrow/cloudburrow/internal/byoc/azureprov/azurefake"
)

// The first-run walk-through of bring your own cloud (#2209): the whole
// no-DevOps flow, in the browser, on a real instance whose clouds are the
// local fakes (test/tools/byocfakes, CLOUDBURROW_BYOC_FAKES) and whose VMs
// boot as the Docker-in-Docker sshd stand-ins. Every click is the user's:
// connect AWS (IAM Identity Center's device sign-in) and Azure (Microsoft's
// sign-in), create a VM in each, move the instance onto the AWS VM, deploy a
// Cloud Run service there, move the instance from AWS to Azure with it,
// scale, stop and start the Azure VM, move the instance back to this
// machine, and delete both VMs, nothing left in either cloud. Nothing
// leaves the machine: the fakes and the stand-ins are local.
//
//	CLOUDBURROW_TEST_BYOC_WALKTHROUGH   the fakes file the instance runs with
//	CLOUDBURROW_TEST_BYOC_INSTANCE_DIR  the instance's state directory (the
//	                                    admin token is read from it after each
//	                                    restart, never printed)
//	CLOUDBURROW_TEST_REMOTE_STANDIN     the stand-in the AWS VM boots as
//	CLOUDBURROW_TEST_REMOTE_STANDIN_2   the stand-in the Azure VM boots as
//	CLOUDBURROW_TEST_CLUSTER            the instance's kind cluster
//	CLOUDBURROW_TEST_BYOC_ARTIFACTS     where a failed run leaves the page's
//	                                    network log, its HTML and a
//	                                    screenshot (default: a directory
//	                                    under the system's temp directory)
const (
	envWalkThrough     = "CLOUDBURROW_TEST_BYOC_WALKTHROUGH"
	envWalkInstanceDir = "CLOUDBURROW_TEST_BYOC_INSTANCE_DIR"
	envStandInA        = "CLOUDBURROW_TEST_REMOTE_STANDIN"
	envStandInB        = "CLOUDBURROW_TEST_REMOTE_STANDIN_2"
	envWalkCluster     = "CLOUDBURROW_TEST_CLUSTER"
	envWalkArtifacts   = "CLOUDBURROW_TEST_BYOC_ARTIFACTS"
)

// walk is the walk-through's state.
type walk struct {
	t                  *testing.T
	p                  *tab
	dir, cluster       string
	standA, standB     string
	fakes              map[string]string
	instance, vmA, vmB string
	// start is when the test began, for its phase lines.
	start time.Time
	// trail is the page's network traffic and the test's own actions,
	// timestamped, in order (under p.mu): what a failed run leaves.
	trail []string
}

// note adds a line to the trail, under the tab's lock.
func (w *walk) note(format string, args ...any) {
	w.p.mu.Lock()
	defer w.p.mu.Unlock()
	w.noteLocked(format, args...)
}

func (w *walk) noteLocked(format string, args ...any) {
	w.trail = append(w.trail, time.Now().Format("15:04:05.000")+" "+fmt.Sprintf(format, args...))
}

// record keeps every request the page makes, its response's status or its
// failure, and each navigation, in the trail; on a failure the trail, the
// page's HTML and a screenshot are written to the artifacts directory.
func (w *walk) record() {
	p := w.p
	listen(p, p.ctx, network.RequestWillBeSent, func(ev network.EventRequestWillBeSent) {
		w.noteLocked("net > %s %s %s", ev.RequestID, ev.Request.Method, ev.Request.URL)
	})
	listen(p, p.ctx, network.ResponseReceived, func(ev network.EventResponseReceived) {
		w.noteLocked("net < %s %d %s", ev.RequestID, ev.Response.Status, ev.Response.URL)
	})
	listen(p, p.ctx, network.LoadingFailed, func(ev network.EventLoadingFailed) {
		w.noteLocked("net ! %s %s canceled=%v", ev.RequestID, ev.ErrorText, ev.Canceled)
	})
	listen(p, p.ctx, page.FrameNavigated, func(ev page.EventFrameNavigated) {
		if ev.Frame.ParentID == "" {
			w.noteLocked("nav %s", ev.Frame.URL)
		}
	})
	w.t.Cleanup(func() {
		if !w.t.Failed() {
			return
		}
		dir := os.Getenv(envWalkArtifacts)
		if dir == "" {
			dir = filepath.Join(os.TempDir(), "cloudburrow-byoc-walkthrough")
		}
		dir = filepath.Join(dir, time.Now().Format("20060102-150405"))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			w.t.Logf("artifacts: %v", err)
			return
		}
		p.mu.Lock()
		trail := strings.Join(w.trail, "\n") + "\n"
		p.mu.Unlock()
		_ = os.WriteFile(filepath.Join(dir, "network.log"), []byte(trail), 0o644)
		if p.ctx.Err() == nil {
			ctx, cancel := context.WithTimeout(p.ctx, 30*time.Second)
			defer cancel()
			var html string
			if _, err := chromedp.Run(ctx, evaluateInto(`location.href + "\n" + document.documentElement.outerHTML`, &html)); err == nil {
				_ = os.WriteFile(filepath.Join(dir, "page.html"), []byte(html), 0o644)
			}
			if png, err := chromedp.Run(ctx, chromedp.FullScreenshot(90)); err == nil {
				_ = os.WriteFile(filepath.Join(dir, "page.png"), png, 0o644)
			}
		}
		w.t.Logf("the failed walk-through's network log, page and screenshot: %s", dir)
	})
}

func (w *walk) token() string {
	w.t.Helper()
	b, err := os.ReadFile(filepath.Join(w.dir, "admin-token"))
	if err != nil {
		w.t.Fatalf("the instance's admin token: %v", err)
	}
	return strings.TrimSpace(string(b))
}

// signIn gives Settings > Compute the instance's current admin token (a
// move restarts the instance, with a new one).
func (w *walk) signIn() {
	p := w.p
	// The console's browser session (#3392), anew: a move restarts the
	// instance's up, whose sessions end with it.
	p.signInConsole(true)
	p.navigate("/settings/compute")
	p.waitFor(`document.getElementById("compute-token") !== null || document.getElementById("compute-aws-card") !== null`)
	var asked bool
	p.eval(`document.getElementById("compute-token") !== null`, &asked)
	if asked {
		p.setField("#compute-token", w.token())
		p.eval(`document.getElementById("compute-token-form").requestSubmit(), true`, nil)
	}
	p.waitFor(`document.getElementById("compute-aws-card") !== null && document.getElementById("compute-azure-card") !== null`)
}

// fake calls the fakes' control endpoint: what the user does on AWS's or
// Microsoft's own page.
func (w *walk) fake(path string) {
	w.t.Helper()
	u := strings.TrimSuffix(w.fakes["open_url"], "/open") + path
	res, err := http.Post(u, "application/json", strings.NewReader("{}"))
	if err != nil {
		w.t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		w.t.Fatalf("%s: %s", path, res.Status)
	}
}

func (w *walk) create(conn, name string) {
	w.t.Helper()
	p := w.p
	p.navigate("/settings/compute/create")
	p.waitFor(`document.getElementById("compute-connection") !== null && document.querySelectorAll("#compute-sizes input[name=compute-size]").length === 4`)
	p.eval(fmt.Sprintf(`(() => { const s = document.getElementById("compute-connection"); s.value = %q; s.dispatchEvent(new Event("change", { bubbles: true })); return true; })()`, conn), nil)
	// The previous connection's sizes and permissions are on the page until
	// this one's arrive: wait for its account in the price, and Create.
	account := conn[strings.Index(conn, "-")+1:]
	p.waitForWithin(fmt.Sprintf(`document.getElementById("compute-permissions-ok") !== null && document.querySelectorAll("#compute-sizes input[name=compute-size]").length === 4 && `+
		`document.getElementById("compute-price-detail").textContent.includes(%q) && !document.getElementById("compute-create-submit").disabled`, account), time.Minute)
	var price string
	p.eval(`document.getElementById("compute-price-hourly").textContent`, &price)
	if !strings.Contains(price, "$") {
		w.t.Errorf("the wizard shows no hourly price before Create for %s: %q", conn, price)
	}
	w.note("test: the form is ready for %s", conn)
	p.setField("#compute-instance", name)
	p.clickExpr(`document.querySelector('#compute-sizes input[value="small"]')`)
	p.setField("#compute-autostop", "60")
	var state string
	p.eval(`JSON.stringify({ disabled: document.getElementById("compute-create-submit").disabled, busy: document.getElementById("compute-create-submit").getAttribute("aria-busy"), `+
		`size: (document.querySelector("#compute-sizes input[name=compute-size]:checked") || {}).value || null, region: document.getElementById("compute-region").value, `+
		`permissions: document.getElementById("compute-permissions").textContent })`, &state)
	w.note("test: click Create for %s: %s", name, state)
	p.run(chromedp.Click(chromedp.CSS(`#compute-create-submit`)))
	p.waitForWithin(`location.pathname === "/settings/compute/operation" && (document.getElementById("compute-op-done") !== null || document.getElementById("compute-op-failed") !== null)`, 3*time.Minute)
	var failed, steps string
	p.eval(`(document.getElementById("compute-op-failed") || {}).textContent || ""`, &failed)
	if failed != "" {
		w.t.Fatalf("Create %s failed: %s", name, failed)
	}
	p.eval(`[...document.querySelectorAll("#compute-events li")].map((li) => li.dataset.step + ":" + li.dataset.status).join(",")`, &steps)
	for _, s := range []string{"permissions:done", "key:done", "vm", "remote:done"} {
		if !strings.Contains(steps, s) {
			w.t.Errorf("Create %s's progress lacks %s: %s", name, s, steps)
		}
	}
}

// moveStatus is the instance's move.json, as the console reads it.
type walkMove struct {
	To          string    `json:"to"`
	Done        bool      `json:"done"`
	Error       string    `json:"error"`
	Interrupted bool      `json:"interrupted"`
	Started     time.Time `json:"started"`
	Steps       []struct {
		Time    time.Time `json:"time"`
		Step    string    `json:"step"`
		Message string    `json:"message"`
	} `json:"steps"`
}

// logSteps logs the steps of the move to "to" that st has and the log has
// not yet shown (from shown), each with how long into the move it came, so
// a part's log says where a move's time went as it goes, even when the
// job is stopped mid-move (main run 49089741994's remotehosts 2/6 to 4/6:
// the first move took 6 to 8 minutes and the log said only when it
// ended). It returns how many it has shown.
func (w *walk) logSteps(to string, st walkMove, shown int) int {
	if st.To != to {
		return shown
	}
	for ; shown < len(st.Steps); shown++ {
		s := st.Steps[shown]
		w.t.Logf("walk-through move to %s: %s at %s of the move (%s into the test): %s",
			to, s.Step, s.Time.Sub(st.Started).Round(time.Second), s.Time.Sub(w.start).Round(time.Second), s.Message)
	}
	return shown
}

func (w *walk) moveFile() walkMove {
	var st walkMove
	if b, err := os.ReadFile(filepath.Join(w.dir, "move.json")); err == nil {
		_ = json.Unmarshal(b, &st)
	}
	return st
}

// awaitMove waits out a move the page started: the instance (and its
// console) stops, its state is carried, and it starts again; then the
// page, signed in again, shows the outcome.
func (w *walk) awaitMove(to, cardSteps string) {
	w.t.Helper()
	// The page shows the progress while the console is up.
	w.p.waitForWithin(fmt.Sprintf(`document.querySelectorAll("#%s li").length > 0`, cardSteps), 2*time.Minute)
	// A move may take up to 40 minutes, but no longer than the test has
	// left (a CI part's go test -timeout, docs/ci.md "No job over 15
	// minutes"), less a minute: a move still running when the part's time
	// is up fails here, with the steps it reached, rather than as go
	// test's timeout panic, which says only where the test waited (CI run
	// 46314075305, remotehosts 3/5).
	deadline := time.Now().Add(40 * time.Minute)
	if d, ok := w.t.Deadline(); ok && d.Add(-time.Minute).Before(deadline) {
		deadline = d.Add(-time.Minute)
	}
	var st walkMove
	shown := 0
	var started time.Time
	for time.Now().Before(deadline) {
		st = w.moveFile()
		if !st.Started.Equal(started) {
			// Another move's file (an earlier one's, until this move
			// writes its own), or this one's first.
			started, shown = st.Started, 0
		}
		shown = w.logSteps(to, st, shown)
		if st.To == to && st.Done {
			break
		}
		time.Sleep(5 * time.Second)
	}
	if !st.Done || st.Error != "" || st.Interrupted {
		var steps []string
		for _, s := range st.Steps {
			steps = append(steps, s.Step)
		}
		w.t.Fatalf("the move to %s did not finish by %s (%s into the test): done %v, error %q, interrupted %v, steps %v",
			to, deadline.Format(time.TimeOnly), time.Since(w.start).Round(time.Second), st.Done, st.Error, st.Interrupted, steps)
	}
	var steps []string
	for _, s := range st.Steps {
		steps = append(steps, s.Step)
	}
	for _, want := range []string{"stop", "connect", "image", "start", "verify", "cleanup", "done"} {
		if !strings.Contains(strings.Join(steps, ","), want) {
			w.t.Errorf("the move to %s lacks step %s: %v", to, want, steps)
		}
	}
	// The console is back: its address answers.
	addr := strings.TrimPrefix(w.p.origin, "http://")
	for i := 0; i < 120; i++ {
		if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
			c.Close()
			break
		}
		time.Sleep(time.Second)
	}
	w.signIn()
	w.p.navigate("/compute-capacity")
	where := "This machine's Docker"
	if to != "local" {
		where = "VM " + to
	}
	w.p.waitForWithin(fmt.Sprintf(`document.getElementById("capacity-instance-where") !== null && document.getElementById("capacity-instance-where").textContent === %q`, where), time.Minute)
}

// nodeOn reports whether the instance's kind node runs in the stand-in
// (or, with "", on this machine's Docker).
func (w *walk) nodeOn(standIn string) bool {
	args := []string{"inspect", "--format", "{{.State.Running}}", w.cluster + "-control-plane"}
	if standIn != "" {
		args = append([]string{"exec", standIn, "docker"}, args...)
	}
	cmd := exec.Command("docker", args...)
	cmd.Env = append(os.Environ(), "DOCKER_HOST=", "DOCKER_CONTEXT=")
	out, err := cmd.Output()
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

// revisionOn waits for service's Cloud Run revision to run on the node in
// the stand-in: its container there. Cloud Run scales an idle revision to
// zero instances, as Google's does with no minimum (the default), so its
// container is gone once it has had no request for a while: in main run
// 49301631734 (remotehosts 4/6), the Azure VM's node started the moved
// revision's pod, Knative scaled it to zero 20 s later, before the move
// was done, and the walk-through, which only looked, waited out its
// timeout. So, while no container runs, the service is requested on the
// node, as a client of it would, which starts one there.
func (w *walk) revisionOn(standIn, service string) bool {
	deadline := time.Now().Add(5 * time.Minute)
	for time.Now().Before(deadline) {
		cmd := exec.Command("docker", "exec", standIn, "docker", "exec", w.cluster+"-control-plane", "crictl", "ps", "--name", "user-container", "-q")
		cmd.Env = append(os.Environ(), "DOCKER_HOST=", "DOCKER_CONTEXT=")
		if out, err := cmd.Output(); err == nil && strings.TrimSpace(string(out)) != "" {
			return true
		}
		cmd = exec.Command("docker", "exec", standIn, "docker", "exec", w.cluster+"-control-plane", "sh", "-c", invokeOnNode, "sh", service)
		cmd.Env = append(os.Environ(), "DOCKER_HOST=", "DOCKER_CONTEXT=")
		out, err := cmd.CombinedOutput()
		w.t.Logf("requesting %s on the node in %s: %s %v", service, standIn, strings.TrimSpace(string(out)), err)
		time.Sleep(5 * time.Second)
	}
	return false
}

// invokeOnNode, run by sh in a kind node with a Cloud Run service's name
// ($1), requests the service through the node's ingress (Knative's
// Kourier gateway, internal/components IngressService), by its Knative
// Service's host: the Cloud Run service's name and a suffix. It prints the
// HTTP status.
const invokeOnNode = `set -e
k="kubectl --kubeconfig /etc/kubernetes/admin.conf"
url=$($k get ksvc -A -o jsonpath='{range .items[*]}{.status.url}{"\n"}{end}' | grep -m1 "^http://$1-" || true)
[ -n "$url" ] || { echo "no Knative service for $1"; exit 1; }
ip=$($k -n kourier-system get svc kourier -o jsonpath='{.spec.clusterIP}')
curl -s -m 30 -o /dev/null -w '%{http_code}' -H "Host: ${url#http://}" "http://$ip/"`

// clickWhenEnabled clicks the button id once it is enabled, where it
// stays: clickExpr aims twice and clicks only a point that still reaches
// the button. chromedp.Click aimed once, and a click aimed as the
// instance's finished move was drawn above the cards landed on nothing
// (#3351, remotehosts 4/6 in main run 50920441413).
func (w *walk) clickWhenEnabled(id string) {
	w.t.Helper()
	w.p.waitForWithin(fmt.Sprintf(`document.getElementById(%q) !== null && !document.getElementById(%q).disabled`, id, id), 2*time.Minute)
	w.p.clickExpr(fmt.Sprintf(`document.getElementById(%q)`, id))
}

func (w *walk) confirm() {
	w.t.Helper()
	w.p.waitFor(`document.querySelector(".modal button[type=submit]") !== null`)
	w.p.run(chromedp.Click(chromedp.CSS(`.modal button[type=submit]`)))
}

func (w *walk) waitState(vm, state string) {
	w.t.Helper()
	w.p.waitForWithin(fmt.Sprintf(`document.getElementById("capacity-%s-state") !== null && document.getElementById("capacity-%s-state").textContent === %q`, vm, vm, state), 3*time.Minute)
}

// newWalk is each walk-through phase's start: the instance the phase runs
// on (an instance of its own, scripts/remote-compute-shard.sh walkthrough),
// still on this machine's Docker, and its console open, recorded.
func newWalk(t *testing.T) *walk {
	t.Helper()
	fakesPath := os.Getenv(envWalkThrough)
	if fakesPath == "" {
		t.Skipf("%s names no fakes file: the walk-through needs an instance started with CLOUDBURROW_BYOC_FAKES and the stand-ins", envWalkThrough)
	}
	w := &walk{t: t, dir: os.Getenv(envWalkInstanceDir), cluster: os.Getenv(envWalkCluster), standA: os.Getenv(envStandInA), standB: os.Getenv(envStandInB), start: time.Now()}
	if w.dir == "" || w.cluster == "" || w.standA == "" || w.standB == "" {
		t.Fatalf("%s, %s, %s and %s must all be set", envWalkInstanceDir, envWalkCluster, envStandInA, envStandInB)
	}
	b, err := os.ReadFile(fakesPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &w.fakes); err != nil {
		t.Fatal(err)
	}
	w.instance = filepath.Base(w.dir)
	w.vmA, w.vmB = w.instance+"-aws", w.instance+"-az"
	// Each move restarts the instance's up, which makes a new admin token:
	// the console's sign-ins (#3392) read the instance's file each time,
	// as `cloudburrow console` does, not the token the walk started with.
	useAdminTokenFrom(t, func() string {
		b, _ := os.ReadFile(filepath.Join(w.dir, "admin-token"))
		return strings.TrimSpace(string(b))
	})
	if !w.nodeOn("") {
		t.Fatalf("the instance's node %s-control-plane is not on this machine's Docker to start from", w.cluster)
	}
	w.p = openWithin(t, 150*time.Minute)
	w.record()
	// The console restarts with each move; the page's requests during it
	// fail, as the page says.
	w.p.expected = append(w.p.expected, "Failed to fetch", "ERR_CONNECTION_REFUSED", "ERR_EMPTY_RESPONSE", "401", "503")
	t.Cleanup(w.p.forgive)
	return w
}

// phase logs how long the phase has taken so far, at each step, so a
// part's time can be read from its log (docs/ci.md, "No job over 15
// minutes").
func (w *walk) phase(step string) {
	w.t.Logf("walk-through %s at %s", step, time.Since(w.start).Round(time.Second))
}

// connectAWS connects AWS through IAM Identity Center's device sign-in, in
// the browser.
func (w *walk) connectAWS() {
	w.t.Helper()
	p := w.p
	w.signIn()
	p.setField("#compute-aws-start-url", "https://d-1234567890.awsapps.com/start")
	p.setField("#compute-aws-sso-region", "us-east-1")
	p.run(chromedp.Click(chromedp.CSS(`#compute-aws-signin`)))
	p.waitFor(`document.getElementById("compute-aws-code") !== null && document.getElementById("compute-aws-code").textContent.length > 0`)
	w.fake("/approve") // the user confirms the code on AWS's page
	p.waitForWithin(`document.getElementById("compute-aws-choose-form") !== null`, time.Minute)
	p.run(chromedp.Click(chromedp.CSS(`#compute-aws-choose`)))
	// Connect redraws the page. The connection may be listed already (a
	// walk-through run again on the same instance): the choice form gone
	// is the redraw, which would otherwise replace the Azure button under
	// the next click.
	p.waitFor(`document.getElementById("compute-aws-choose-form") === null && document.querySelector('#compute-aws-connections [data-connection="aws-` + awsfake.DefaultAccount + `"]') !== null`)
}

// connectAzure connects Azure through Microsoft's sign-in, in the browser.
func (w *walk) connectAzure() {
	w.t.Helper()
	p := w.p
	p.run(chromedp.Click(chromedp.CSS(`#compute-azure-signin`)))
	p.waitForWithin(`document.getElementById("compute-azure-choose-form") !== null`, time.Minute)
	p.clickExpr(`document.querySelector('#compute-azure-choose-form input[value="` + azurefake.Subscription2 + `"]')`)
	p.run(chromedp.Click(chromedp.CSS(`#compute-azure-choose`)))
	p.waitFor(`document.getElementById("compute-azure-choose-form") === null && document.querySelector('#compute-azure-connections [data-connection="azure-` + azurefake.Subscription2 + `"]') !== null`)
}

// connectAndCreate is steps 1 and 2: connect AWS and Azure, and create a
// VM in each, the price shown first.
func (w *walk) connectAndCreate() {
	w.t.Helper()
	w.connectAWS()
	w.connectAzure()
	w.phase("connected")
	w.create("aws-"+awsfake.DefaultAccount, w.vmA)
	w.create("azure-"+azurefake.Subscription2, w.vmB)
	w.phase("created both VMs")
}

// moveFromHere is step 3: move the instance from this machine onto vm,
// whose stand-in standIn then runs its node alone.
func (w *walk) moveFromHere(vm, standIn string) {
	w.t.Helper()
	p := w.p
	p.navigate("/compute-capacity")
	p.waitFor(`document.getElementById("capacity-instance-where") !== null && document.getElementById("capacity-instance-where").textContent === "This machine's Docker"`)
	w.clickWhenEnabled("capacity-" + vm + "-move")
	w.confirm()
	w.awaitMove(vm, "capacity-"+vm+"-move-steps")
	if !w.nodeOn(standIn) || w.nodeOn("") {
		w.t.Fatalf("after the move to %s the node is not on its stand-in alone", vm)
	}
	w.phase("moved to " + vm)
}

// deployService is step 4: a Cloud Run service, deployed from the console,
// runs on the AWS VM. It returns the service's project and name.
func (w *walk) deployService() (project, service string) {
	w.t.Helper()
	p := w.p
	project = uniqueProject(w.t)
	service = fmt.Sprintf("walk-%d", time.Now().UnixNano()%1e6)
	p.navigate("/run/create?project=" + project)
	p.waitFor(`document.querySelector("#view #f-image") !== null && document.querySelector("#view #f-name") !== null`)
	// The image field starts with the page's example; it is replaced.
	p.setField("#view #f-image", sampleImage)
	p.setField("#view #f-name", service)
	p.clickText("#view .is-radio label", "Allow public access")
	p.clickText(`#view button[type="submit"]`, "Create")
	p.waitForWithin(`location.pathname === "/run" || [...document.querySelectorAll("#view .form-error")].some((e) => !e.hidden && e.textContent)`, 6*time.Minute)
	var runErr string
	p.eval(`location.pathname === "/run" ? "" : [...document.querySelectorAll("#view .form-error")].map((e) => e.textContent).join("; ")`, &runErr)
	if runErr != "" {
		w.t.Fatalf("Create the Cloud Run service %s on the AWS VM: %s", service, runErr)
	}
	p.waitForWithin(fmt.Sprintf(`[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes(%q))`, service), time.Minute)
	if !w.revisionOn(w.standA, service) {
		w.t.Fatal("the Cloud Run revision's container is not on the AWS VM's node")
	}
	w.phase("deployed " + service)
	return project, service
}

// moveBack is step 7: back to this machine from vm, whose stand-in no
// longer runs the node.
func (w *walk) moveBack(standIn string) {
	w.t.Helper()
	w.p.navigate("/compute-capacity")
	w.clickWhenEnabled("capacity-instance-move-back")
	w.confirm()
	w.awaitMove("local", "capacity-instance-move-steps")
	if !w.nodeOn("") || w.nodeOn(standIn) {
		w.t.Fatal("after the move back the node is not on this machine's Docker alone")
	}
	w.phase("moved back")
}

// deleteVMs is step 8: delete the VMs; nothing tagged is left in either
// cloud.
func (w *walk) deleteVMs(vms ...string) {
	w.t.Helper()
	p := w.p
	for _, vm := range vms {
		// The page draws the instance's finished move with the cards, so
		// Delete does not move once drawn (#3351); its dialog opens, or the
		// card says why not, which the test reports.
		w.clickWhenEnabled("capacity-" + vm + "-delete")
		cardError := fmt.Sprintf(`document.getElementById("capacity-%s-error")`, vm)
		p.waitFor(fmt.Sprintf(`document.getElementById("confirm-input") !== null || (%s !== null && !%s.hidden)`, cardError, cardError))
		var refused string
		p.eval(fmt.Sprintf(`document.getElementById("confirm-input") !== null ? "" : %s.textContent`, cardError), &refused)
		if refused != "" {
			w.t.Fatalf("Delete %s opened no dialog: %s", vm, refused)
		}
		p.setField("#confirm-input", vm)
		w.confirm()
		p.waitForWithin(fmt.Sprintf(`document.getElementById("capacity-%s") === null`, vm), 3*time.Minute)
	}
	res, err := http.Get(w.fakes["live_url"])
	if err != nil {
		w.t.Fatal(err)
	}
	var live []string
	_ = json.NewDecoder(res.Body).Decode(&live)
	res.Body.Close()
	for _, l := range live {
		if strings.Contains(l, "instance") || strings.Contains(strings.ToLower(l), "virtualmachines") {
			w.t.Errorf("left in a cloud after Delete: %s", l)
		}
	}
	w.phase("deleted the VMs")
}

// The walk-through is four tests, each on an instance of its own, so that
// none runs past what a CI part may take (docs/ci.md, "No job over 15
// minutes"; together they took 975 s as one test, and the move across
// clouds with the service deployed first ran past a part's 11m55s in CI
// run 46314075305). Every step of the flow
// above is in one of them, with every check it made:
//
//   - TestByocFirstRunWalkThrough: connect both clouds, create a VM in
//     each, move onto the AWS VM, deploy a Cloud Run service there, move
//     back to this machine, and delete both VMs, nothing left in either
//     cloud.
//   - TestByocWalkThroughMovesAcrossClouds: connect, create, move onto
//     the AWS VM, then from it to the Azure VM.
//   - TestByocWalkThroughCarriesAServiceAcrossClouds: the same, with a
//     Cloud Run service deployed on the AWS VM first, which the move
//     carries to the Azure VM, on an instance that serves Cloud Run alone
//     (scripts/remote-compute-shard.sh walk_up_flags, #2958).
//   - TestByocWalkThroughOnTheAzureVM: the instance on the Azure VM, which
//     is scaled, stopped and started, cannot be deleted from under it, and
//     whose page is checked for WCAG and the keyboard; then back to this
//     machine and both VMs deleted.

// TestByocFirstRunWalkThrough is the walk-through's first test: connect,
// create, move onto AWS, deploy, move back, delete.
func TestByocFirstRunWalkThrough(t *testing.T) {
	w := newWalk(t)
	w.connectAndCreate()
	w.moveFromHere(w.vmA, w.standA)
	project, service := w.deployService()
	w.moveBack(w.standA)
	// The service the walk-through deployed goes too, as the VMs do below:
	// an instance the walk-through runs on again (-count) would otherwise
	// carry, and restart after each move, every earlier run's service.
	if code, body := consoleDo(t, http.MethodDelete, "/api/resources/run?project="+project+"&name="+service, ""); code != http.StatusOK {
		t.Errorf("delete the Cloud Run service %s: %d %s", service, code, body)
	}
	w.deleteVMs(w.vmA, w.vmB)
}

// moveAcross is step 5: from the AWS VM to the Azure VM, across clouds;
// the dialog says what stays on the AWS VM, and the Azure VM's stand-in
// then runs the node alone.
func (w *walk) moveAcross() {
	w.t.Helper()
	p := w.p
	p.navigate("/compute-capacity")
	// The AWS VM's card draws the move just made onto it (its steps)
	// after the page loads, which moves the Azure VM's button down: a
	// click aimed before that lands on nothing (remotehosts 4/5, CI run
	// 46333822489). The click is aimed again until the dialog opens.
	id := "capacity-" + w.vmB + "-move"
	for try := 1; ; try++ {
		p.waitForWithin(fmt.Sprintf(`document.getElementById(%q) !== null && !document.getElementById(%q).disabled`, id, id), 2*time.Minute)
		p.clickExpr(fmt.Sprintf(`document.getElementById(%q)`, id))
		open := false
		for end := time.Now().Add(10 * time.Second); !open && time.Now().Before(end); time.Sleep(250 * time.Millisecond) {
			p.eval(`document.querySelector(".modal") !== null`, &open)
		}
		if open || try == 3 {
			break
		}
	}
	var detail string
	p.waitFor(`document.querySelector(".modal") !== null`)
	p.eval(`document.querySelector(".modal").textContent`, &detail)
	if !strings.Contains(detail, "stops on "+w.vmA) || !strings.Contains(detail, "Nothing is removed from "+w.vmA) {
		w.t.Errorf("the VM-to-VM move's dialog reads %q", detail)
	}
	w.confirm()
	w.awaitMove(w.vmB, "capacity-"+w.vmB+"-move-steps")
	if !w.nodeOn(w.standB) || w.nodeOn(w.standA) {
		w.t.Fatal("after the move to the Azure VM the node is not on its stand-in alone")
	}
	w.phase("moved to " + w.vmB)
}

// TestByocWalkThroughMovesAcrossClouds is step 5 alone: onto the AWS VM,
// then from it to the Azure VM, across clouds. The instance is left on the
// Azure VM, which the job deletes with the instance's stand-ins.
func TestByocWalkThroughMovesAcrossClouds(t *testing.T) {
	w := newWalk(t)
	w.connectAndCreate()
	w.moveFromHere(w.vmA, w.standA)
	w.moveAcross()
}

// TestByocWalkThroughCarriesAServiceAcrossClouds is step 5 with step 4
// before it: a Cloud Run service deployed on the AWS VM moves with the
// instance to the Azure VM, where its revision runs again and the page
// still lists it. The instance is left on the Azure VM, as above.
//
// Its instance serves Cloud Run alone (#2958): with the default services
// each move carried their images in the node's volume, 2.3 GiB at about
// two minutes a copy, and the test, with two moves, ran past its CI part's
// 15 minutes (main runs 49135698956, 49301631734 and 49362052346). Every
// move and check is the same; a move restarts the instance with the
// services it was started with, and TestByocWalkThroughMovesAcrossClouds
// carries an instance of the default services across clouds.
func TestByocWalkThroughCarriesAServiceAcrossClouds(t *testing.T) {
	w := newWalk(t)
	p := w.p
	w.connectAndCreate()
	w.moveFromHere(w.vmA, w.standA)
	project, service := w.deployService()
	w.moveAcross()
	if !w.revisionOn(w.standB, service) {
		t.Fatal("the Cloud Run revision did not come back on the Azure VM's node")
	}
	p.navigate("/run?project=" + project)
	p.waitForWithin(fmt.Sprintf(`[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes(%q))`, service), time.Minute)
	w.phase("carried " + service + " to " + w.vmB)
}

// TestByocWalkThroughOnTheAzureVM is steps 6 to 8 on the Azure VM: the
// instance moved onto it (from this machine), the VM scaled, the price
// difference shown, stopped and started; it cannot be deleted from under
// the instance; WCAG and the keyboard on its page; then back to this
// machine, and both VMs deleted, nothing left in either cloud.
func TestByocWalkThroughOnTheAzureVM(t *testing.T) {
	w := newWalk(t)
	p := w.p
	w.connectAndCreate()
	w.moveFromHere(w.vmB, w.standB)

	// 6. Scale the Azure VM, the price difference shown; stop and start it.
	p.navigate("/compute-capacity")
	sizeID := "capacity-" + w.vmB + "-size"
	p.waitForWithin(fmt.Sprintf(`document.getElementById(%q) !== null && !document.getElementById(%q).disabled`, sizeID, sizeID), time.Minute)
	p.run(chromedp.Focus(chromedp.CSS("#"+sizeID)), chromedp.KeyEvent(kb.ArrowRight))
	var value string
	p.eval(fmt.Sprintf(`document.getElementById(%q).textContent`, sizeID+"-value"), &value)
	if !strings.Contains(value, "Medium") || !strings.Contains(value, "+$") {
		t.Errorf("the slider at Medium reads %q; want the size and the price difference", value)
	}
	w.clickWhenEnabled("capacity-" + w.vmB + "-resize")
	p.waitForWithin(fmt.Sprintf(`document.getElementById("capacity-%s-type") && document.getElementById("capacity-%s-type").textContent === "Standard_D16s_v5"`, w.vmB, w.vmB), 3*time.Minute)
	w.clickWhenEnabled("capacity-" + w.vmB + "-stop")
	w.waitState(w.vmB, "Stopped")
	w.clickWhenEnabled("capacity-" + w.vmB + "-start")
	w.waitState(w.vmB, "Running")
	w.phase("scaled, stopped and started " + w.vmB)

	// 6b. The VM the instance runs on cannot be deleted from under it: the
	// API refuses a plain Delete, and the page offers only "Delete VM and
	// this instance's data", typed, which is cancelled here.
	req, _ := http.NewRequest(http.MethodDelete, w.p.origin+"/api/compute/machines/"+w.vmB, nil)
	req.Header.Set("Authorization", "Bearer "+w.token())
	if res, err := http.DefaultClient.Do(req); err != nil {
		t.Fatal(err)
	} else {
		var body map[string]string
		_ = json.NewDecoder(res.Body).Decode(&body)
		res.Body.Close()
		if res.StatusCode != http.StatusConflict || body["in_use_by"] != w.instance || !strings.Contains(body["error"], "Move "+w.instance+" off it first") {
			t.Fatalf("a plain Delete of the VM the instance runs on = %d %v", res.StatusCode, body)
		}
	}
	p.navigate("/compute-capacity")
	p.waitForWithin(fmt.Sprintf(`document.getElementById("capacity-%s-in-use") !== null && !document.getElementById("capacity-%s-delete").disabled`, w.vmB, w.vmB), time.Minute)
	var label string
	p.eval(fmt.Sprintf(`document.getElementById("capacity-%s-delete").textContent`, w.vmB), &label)
	if label != "Delete VM and this instance's data" {
		t.Errorf("the in-use VM's Delete reads %q", label)
	}
	p.run(chromedp.Click(chromedp.CSS("#capacity-" + w.vmB + "-delete")))
	p.waitFor(`document.getElementById("confirm-input") !== null`)
	var dialog string
	p.eval(`document.querySelector(".modal").textContent`, &dialog)
	for _, want := range []string{"Delete " + w.vmB + " and " + w.instance + "'s data", "move " + w.instance + " off the VM first", "Type " + w.vmB} {
		if !strings.Contains(dialog, want) {
			t.Errorf("the delete-with-data dialog lacks %q: %s", want, dialog)
		}
	}
	p.run(chromedp.KeyEvent(kb.Escape))
	p.waitFor(`document.getElementById("confirm-input") === null`)
	if !w.nodeOn(w.standB) {
		t.Fatal("the cancelled dialog touched the instance's node")
	}

	t.Run("WCAG", func(t *testing.T) {
		p.navigate("/compute-capacity")
		p.waitFor(`document.getElementById("capacity-instance-move-back") !== null`)
		for _, u := range p.unnamedControls() {
			t.Errorf("an unnamed %s", u)
		}
		for _, c := range p.contrastFailures() {
			t.Errorf("%s", c)
		}
		p.run(chromedp.Click(chromedp.CSS(`#capacity-instance-move-back`)))
		p.waitFor(`document.querySelector(".modal form[data-confirm=confirm]") !== null`)
		for _, u := range p.unnamedControls() {
			t.Errorf("the Move back dialog: an unnamed %s", u)
		}
		p.run(chromedp.KeyEvent(kb.Escape))
		p.waitFor(`document.querySelector(".modal form[data-confirm=confirm]") === null`)
		// The dialog's opening animation is off, so its colours are final.
		p.run(reducedMotion())
		p.run(chromedp.Click(chromedp.CSS("#capacity-" + w.vmB + "-delete")))
		p.waitFor(`document.getElementById("confirm-input") !== null && [document.querySelector(".modal"), ...document.querySelectorAll(".modal *")].every((e) => getComputedStyle(e).opacity === "1")`)
		p.waitFor(settled)
		for _, u := range p.unnamedControls() {
			t.Errorf("the Delete VM and this instance's data dialog: an unnamed %s", u)
		}
		for _, c := range p.contrastFailures() {
			t.Errorf("the Delete VM and this instance's data dialog: %s", c)
		}
		p.run(chromedp.KeyEvent(kb.Escape))
		p.waitFor(`document.getElementById("confirm-input") === null`)
	})
	t.Run("keyboard", func(t *testing.T) {
		p.run(reducedMotion())
		p.navigate("/compute-capacity")
		p.waitFor(`document.getElementById("capacity-instance-move-back") !== null`)
		for _, f := range p.keyboardFailures() {
			t.Errorf("Compute capacity: %s", f)
		}
		// Move back opens by keyboard with focus on Cancel.
		p.tabTo(`a.id === "capacity-instance-move-back"`)
		p.run(chromedp.KeyEvent(kb.Enter))
		p.waitFor(`document.querySelector(".modal form[data-confirm=confirm]") !== null && document.activeElement.textContent === "Cancel"`)
		p.run(chromedp.KeyEvent(kb.Enter))
		p.waitFor(`document.querySelector(".modal form[data-confirm=confirm]") === null`)
	})

	w.moveBack(w.standB)
	w.deleteVMs(w.vmA, w.vmB)
}
