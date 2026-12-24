package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/cloudburrow/cloudburrow/internal/config"
)

// unaligned undoes `terraform fmt`'s alignment padding, so a test can look
// for `name = value` whatever the longest name in its block is.
func unaligned(hcl string) string {
	hcl = regexp.MustCompile(`(?m)^(\s*[A-Za-z0-9_]+) +=`).ReplaceAllString(hcl, "$1 =")
	return regexp.MustCompile(`(?m)("|null) +# `).ReplaceAllString(hcl, "$1 # ")
}

var hclAttrLine = regexp.MustCompile(`^  ([a-z0-9_]+)( +)= ("(?:[^"\\]|\\.)*"|null)(?:( +)# (\S.*))?$`)

// canonicalHCL reports how body differs from the canonical form `terraform
// fmt` gives the files the wrapper writes (#3326): top-level comments and
// provider blocks of attribute lines; in each block every "=" one column
// past the longest name, one space after it, and the trailing comments of
// each run of commented lines one column past the longest of those lines.
// It is the check CI runs, which has no terraform on the host.
func canonicalHCL(body string) error {
	if !strings.HasSuffix(body, "}\n") || strings.Contains(body, "\n\n") || strings.Contains(body, "\t") {
		return fmt.Errorf("the file must end in one newline after a block, with no blank lines or tabs")
	}
	lines := strings.Split(strings.TrimSuffix(body, "\n"), "\n")
	var block []string // the attribute lines of the open block
	open := false
	closeBlock := func() error {
		width := 0
		for _, l := range block {
			width = max(width, len(hclAttrLine.FindStringSubmatch(l)[1]))
		}
		// prefix is a line up to its value, the column its comment follows.
		prefix := func(l string) (string, string) {
			m := hclAttrLine.FindStringSubmatch(l)
			return "  " + m[1] + m[2] + "= " + m[3], m[5]
		}
		for _, l := range block {
			m := hclAttrLine.FindStringSubmatch(l)
			if len(m[1])+len(m[2]) != width+1 {
				return fmt.Errorf("%q: \"=\" is not one column past the longest name (%d)", l, width)
			}
		}
		for i := 0; i < len(block); {
			if _, c := prefix(block[i]); c == "" {
				i++
				continue
			}
			j, col := i, 0
			for ; j < len(block); j++ {
				p, c := prefix(block[j])
				if c == "" {
					break
				}
				col = max(col, utf8.RuneCountInString(p)+1)
			}
			for ; i < j; i++ {
				p, c := prefix(block[i])
				if block[i] != p+strings.Repeat(" ", col-utf8.RuneCountInString(p))+"# "+c {
					return fmt.Errorf("%q: the comment is not at column %d", block[i], col+1)
				}
			}
		}
		block, open = nil, false
		return nil
	}
	for _, l := range lines {
		switch {
		case strings.TrimRight(l, " ") != l:
			return fmt.Errorf("%q: trailing space", l)
		case open && l == "}":
			if err := closeBlock(); err != nil {
				return err
			}
		case open:
			if !hclAttrLine.MatchString(l) {
				return fmt.Errorf("%q: not a canonical attribute line", l)
			}
			block = append(block, l)
		case strings.HasPrefix(l, "# "):
		case regexp.MustCompile(`^provider "[a-z-]+" \{$`).MatchString(l):
			open = true
		default:
			return fmt.Errorf("%q: not a comment or a provider block", l)
		}
	}
	if open {
		return fmt.Errorf("an unclosed block")
	}
	return nil
}

// TestCanonicalHCLRejectsTheOldForm: the check is not vacuous; it fails the
// files #3326 found.
func TestCanonicalHCLRejectsTheOldForm(t *testing.T) {
	for _, bad := range []string{
		"provider \"google\" {\n  project      = \"p\"\n  access_token = \"x\"\n  storage_custom_endpoint = \"http://x/\"\n}\n",
		"provider \"google\" {\n  a = \"x\" # c\n  bb = \"yy\" # c\n}\n",
		"provider \"google\" {\n  a  = \"x\" # c\n  bb = \"yy\" # c\n}\n",
		"provider \"google\" {\n  a = \"x\" \n}\n",
		"provider \"google\" {\n  a = \"x\"\n}\n\n",
	} {
		if canonicalHCL(bad) == nil {
			t.Errorf("accepted:\n%s", bad)
		}
	}
	good := "# c\nprovider \"google\" {\n  a    = \"x\"\n  bbbb = \"yy\"    # c\n  cc   = \"zzzzz\" # c\n  d    = null\n}\nprovider \"google-beta\" {\n  a = null\n}\n"
	if err := canonicalHCL(good); err != nil {
		t.Errorf("rejected terraform fmt's own output: %v", err)
	}
}

// TestTerraformProviderFilesAreFmtClean (#3326): every file the wrapper
// writes is already in `terraform fmt`'s canonical form, plain and
// override, under every sign-in, with google alone, with google-beta, and
// with both in one file or split between the two, so `fmt -check` on the
// module never reports one. Checked by canonicalHCL always, and by
// terraform itself when it is on PATH.
func TestTerraformProviderFilesAreFmtClean(t *testing.T) {
	tf, _ := exec.LookPath("terraform")
	if tf == "" {
		t.Log("terraform is not on PATH: checking the canonical form in Go only")
	}
	beta := "resource \"google_storage_bucket\" \"b\" {\n  provider = google-beta\n}\n"
	modules := map[string]string{
		"plain":           "",
		"override":        "provider \"google\" {\n  project = \"x\"\n}\n",
		"beta plain":      beta,
		"beta override":   "provider \"google\" {}\nprovider \"google-beta\" {}\n" + beta,
		"beta split":      "provider \"google\" {}\n" + beta,
		"beta split back": "provider \"google-beta\" {}\n" + beta,
		"aliased":         "provider \"google\" {\n  alias = \"eu\"\n}\nprovider \"google-beta\" {\n  alias = \"b\"\n}\n" + beta,
	}
	auths := map[string]terraformAuth{
		"fixture":     terraformFixturePath(config.Default()),
		"token":       {accessToken: "cbl_x"},
		"credentials": {credentials: "/tmp/key.json"},
	}
	configs := map[string]config.Config{"default": config.Default()}
	all := config.Default()
	all.Services = []config.Service{config.ServiceStorage, config.ServicePubSub, config.ServiceTasks, config.ServiceSecrets,
		config.ServiceRun, config.ServiceKMS, config.ServiceBigQuery, config.ServiceSpanner, config.ServiceFirestore,
		config.ServiceBigtable, config.ServiceGKE, config.ServiceCompute, config.ServiceWorkflows, config.ServiceAlloyDB}
	configs["many"] = all
	off := config.Default()
	off.BindAddress = "10.0.0.5"
	configs["off loopback"] = off
	seen := map[string]bool{}
	for cn, cfg := range configs {
		for mn, module := range modules {
			dir := t.TempDir()
			if module != "" {
				if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(module), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for an, auth := range auths {
				files, _ := terraformProviderFilesAuth(cfg, dir, auth)
				if len(files) == 0 {
					t.Fatalf("%s/%s/%s: no files", cn, mn, an)
				}
				for name, body := range files {
					seen[name] = true
					where := cn + "/" + mn + "/" + an + "/" + name
					if err := canonicalHCL(body); err != nil {
						t.Errorf("%s is not canonical: %v\n%s", where, err, body)
					}
					if tf == "" {
						continue
					}
					cmd := exec.Command(tf, "fmt", "-")
					cmd.Stdin = strings.NewReader(body)
					cmd.Env = append(os.Environ(), "CHECKPOINT_DISABLE=1")
					out, err := cmd.Output()
					if err != nil {
						t.Fatalf("%s: terraform fmt -: %v", where, err)
					}
					if string(out) != body {
						t.Errorf("%s: terraform fmt changes it:\n--- written\n%s\n--- fmt\n%s", where, body, out)
					}
				}
			}
		}
	}
	if !seen["cloudburrow_providers.tf"] || !seen["cloudburrow_providers_override.tf"] {
		t.Errorf("not every file was checked: %v", seen)
	}
}

// TestTheWrapperWritesNoProviderFileForFmt (#3326): `fmt`, `version` and
// the other subcommands that load no provider run with no provider file in
// the module (fmt -check exited 3 on the wrapper's own file), and leave
// none; those that do load one still get it.
func TestTheWrapperWritesNoProviderFileForFmt(t *testing.T) {
	bin := t.TempDir()
	// Exit 9 when a provider file is there, 0 when not.
	script := "#!/bin/sh\nfor f in cloudburrow_providers*.tf; do [ -e \"$f\" ] && exit 9; done\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "terraform"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	dir := inModule(t, "variable \"x\" {\n  default = 1\n}\n")
	state := t.TempDir()
	for _, args := range [][]string{{"fmt", "-check"}, {"fmt"}, {"-chdir=.", "fmt", "-check", "-recursive"}, {"version"}, {"-version"}, {"get"}, {}} {
		var stderr strings.Builder
		err := runTerraform(append([]string{"--state-dir", state, "--"}, args...), &strings.Builder{}, &stderr)
		if err != nil {
			t.Errorf("terraform %v: %v (a provider file was in the module)", args, err)
		}
		if strings.Contains(stderr.String(), "no Verified Terraform support") {
			t.Errorf("terraform %v: notes about provider endpoints it does not use:\n%s", args, stderr.String())
		}
		if left, _ := filepath.Glob(filepath.Join(dir, "cloudburrow_providers*")); len(left) != 0 {
			t.Errorf("terraform %v left %v", args, left)
		}
	}
	for _, sub := range []string{"plan", "apply", "validate", "console", "import", "init", "providers", "refresh", "destroy", "test", "state", "output", "show", "graph"} {
		err := runTerraform([]string{"--state-dir", state, "--", sub}, &strings.Builder{}, &strings.Builder{})
		if code := exitCode(err); code != 9 {
			t.Errorf("terraform %s ran without the provider file (returned %v)", sub, err)
		}
		if left, _ := filepath.Glob(filepath.Join(dir, "cloudburrow_providers*")); len(left) != 0 {
			t.Errorf("terraform %s left %v", sub, left)
		}
	}
}
