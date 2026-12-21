package main

import (
	"encoding/json"
	"testing"
)

// #3327: the console shows and prefills a service's image as it was
// deployed (myapp:v1), never as the cluster runs it (dev.local/myapp:v1):
// an edit that kept the form's image would otherwise redeploy the
// service with a different reference.
func TestRunConsoleImageIsTheDeployedReference3327(t *testing.T) {
	var s ksvcStatus
	if err := json.Unmarshal([]byte(`{"metadata": {"name": "api"},
		"spec": {"template": {"metadata": {"annotations": {
			"cloudburrow.dev/built-images": "{\"dev.local/myapp:v1\":\"myapp:v1\"}"}},
		"spec": {"containers": [{"image": "dev.local/myapp:v1"}]}}}}`), &s); err != nil {
		t.Fatal(err)
	}
	if got := s.image(); got != "myapp:v1" {
		t.Errorf("listing image = %q; want myapp:v1", got)
	}
	if got := s.resource().Fields["Image"]; got != "myapp:v1" {
		t.Errorf("resource Image = %q; want myapp:v1", got)
	}
	form := runEditForm("api", s.Spec.Template, "")
	if form == nil {
		t.Fatal("no edit form")
	}
	found := false
	for _, f := range form.Fields {
		if f.Name == "image" {
			found = true
			if f.Default != "myapp:v1" {
				t.Errorf("edit form image = %q; want myapp:v1", f.Default)
			}
		}
	}
	if !found {
		t.Error("edit form has no image field")
	}
}
