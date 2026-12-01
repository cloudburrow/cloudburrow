//go:build browser

package browser

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/chromedp/chromedp"
)

// TestAlloyDBCMEKThroughThePage (#2313), in the sql shard, whose instance
// serves AlloyDB and Cloud KMS: Create cluster's Advanced encryption
// options have Google's two choices, Google-managed encryption key first
// and chosen, the key field ("Select a customer-managed key") shown only
// for Customer-managed encryption key (CMEK); a cluster made there with a
// key of this instance's Cloud KMS has an Overview that names the key and the version in use. The Backups list has
// Google's Encryption column.
func TestAlloyDBCMEKThroughThePage(t *testing.T) {
	needService(t, "alloydb")
	needService(t, "kms")
	project := uniqueProject(t)
	q := "?project=" + project
	ring := "projects/" + project + "/locations/us-central1/keyRings/browser-alloydb"
	key := ring + "/cryptoKeys/k"
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/kms"+q, `{"keyRingId":"browser-alloydb","location":"us-central1"}`); code != http.StatusOK {
		t.Fatalf("create a key ring through the console API = %d: %s", code, body)
	}
	create, _ := json.Marshal(map[string]any{"Path": []string{ring}, "Action": "createkey", "Values": map[string]string{"cryptoKeyId": "k"}})
	if code, body := consoleDo(t, http.MethodPost, "/api/actions/kms"+q, string(create)); code != http.StatusOK {
		t.Fatalf("create a key through the console API = %d: %s", code, body)
	}
	cluster := "projects/" + project + "/locations/us-central1/clusters/browser-cmek"
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{cluster}, "Action": "delete", "Values": map[string]string{}})
		consoleDo(t, http.MethodPost, "/api/actions/alloydb"+q, string(b))
	})

	p := open(t)
	p.navigate("/alloydb/clusters" + q)
	p.clickText("#view button", "Create cluster")
	p.waitFor(`document.getElementById("f-clusterId") !== null`)
	var form struct {
		Options  []string
		Labels   []string
		Checked  string
		KeyShown bool
		KeyLabel string
	}
	read := `(() => { const rs = [...document.querySelectorAll("input[type=radio][name='f-encryption-choice']")];
		const k = document.getElementById("f-kmsKey"); const l = k && document.querySelector("label[for='f-kmsKey']");
		return { Options: rs.map((r) => r.value), Labels: rs.map((r) => (r.closest("label") || r.parentElement).textContent.trim()),
			Checked: (rs.find((r) => r.checked) || {}).value || "", KeyShown: !!k && !k.closest("[hidden]") && k.offsetParent !== null,
			KeyLabel: l ? l.textContent.trim() : "" } })()`
	p.eval(read, &form)
	if strings.Join(form.Options, ",") != "GOOGLE,CMEK" || form.Checked != "GOOGLE" || form.KeyShown ||
		!strings.Contains(strings.Join(form.Labels, "|"), "Google-managed encryption key") ||
		!strings.Contains(strings.Join(form.Labels, "|"), "Customer-managed encryption key (CMEK)") {
		t.Fatalf("Create cluster's encryption = %+v; want Google's two choices, Google-managed chosen, no key field", form)
	}
	p.eval(`(() => { document.querySelector("input[type=radio][name='f-encryption-choice'][value='CMEK']").click(); return true })()`, nil)
	p.waitFor(`(() => { const k = document.getElementById("f-kmsKey"); return !!k && !k.closest("[hidden]") && k.offsetParent !== null })()`)
	p.eval(read, &form)
	if !strings.Contains(form.KeyLabel, "Select a customer-managed key") {
		t.Errorf("the key field is labelled %q", form.KeyLabel)
	}
	p.run(chromedp.SendKeys(chromedp.CSS(`#f-kmsKey`), key))
	p.submitForm(map[string]string{"clusterId": "browser-cmek", "password": "burrow-pw", "instanceId": "primary"}, "clusterId")
	p.waitFor(listedRow("/alloydb/clusters", "browser-cmek"))

	qd := url.Values{"project": {project}, "name": {cluster}}
	code, body := consoleDo(t, http.MethodGet, "/api/detail/alloydb?"+qd.Encode(), "")
	if code != http.StatusOK || !strings.Contains(body, "Customer-managed encryption key (CMEK)") || !strings.Contains(body, key+"/cryptoKeyVersions/1") {
		t.Errorf("the cluster's detail = %d: %s", code, body)
	}
	p.follow(cluster)
	p.waitFor(`document.querySelector("#view").textContent.includes("Encryption key") && document.querySelector("#view").textContent.includes("` + key + `")`)

	p.navigate("/alloydb/backups" + q)
	p.waitFor(`[...document.querySelectorAll("#view thead th")].some((th) => th.textContent.trim() === "Encryption")`)
}
