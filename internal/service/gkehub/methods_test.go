package gkehub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// TestUnimplementedMethodsAnswer501: every gkehub method
// tools/coverage/registry.json calls unimplemented answers 501 here, in
// the REST shape of the official client's call, and every one it calls
// implemented does not.
func TestUnimplementedMethodsAnswer501(t *testing.T) {
	b, err := os.ReadFile("../../../tools/coverage/registry.json")
	if err != nil {
		t.Fatal(err)
	}
	var reg map[string]string
	if err := json.Unmarshal(b, &reg); err != nil {
		t.Fatal(err)
	}
	s, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	h := NewRESTHandler(s, nil)
	n := 0
	for m, status := range reg {
		if !strings.HasPrefix(m, "gkehub.") {
			continue
		}
		n++
		parts := strings.Split(strings.TrimPrefix(m, "gkehub."), ".")
		verb := parts[len(parts)-1]
		path := "/gkehub/v1/" + parts[0] + "/p/locations/global"
		colls := parts[2 : len(parts)-1]
		for i, c := range colls {
			path += "/" + c
			if i < len(colls)-1 {
				path += "/x"
			}
		}
		method := http.MethodGet
		switch verb {
		case "list":
		case "create":
			method = http.MethodPost
		case "get":
			path += "/x"
		case "patch":
			method, path = http.MethodPatch, path+"/x"
		case "delete":
			method, path = http.MethodDelete, path+"/x"
		case "listPermitted", "generateMembershipRBACRoleBindingYAML":
			path += ":" + verb
		default:
			method, path = http.MethodPost, path+"/x:"+verb
		}
		if len(colls) == 0 { // locations.list, locations.get
			path = "/gkehub/v1/projects/p/locations"
			if verb == "get" {
				path += "/global"
			}
		}
		code, out := call(t, h, method, path, `{}`)
		if (status == "unimplemented") != (code == http.StatusNotImplemented) {
			t.Errorf("%s (%s %s) = %d, registry says %s", m, method, path, code, status)
		}
		if msg := fmt.Sprint(out["error"]); code == http.StatusNotImplemented && !apierror.NamesMethod(msg, m) {
			t.Errorf("%s answers 501 with %s, which does not name the method (#2623)", m, msg)
		}
	}
	if n < 70 {
		t.Errorf("only %d gkehub methods in the registry", n)
	}
}
