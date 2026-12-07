package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Evidence is what a compat test's code shows about one method, found by
// reading the test and every function of package compat it reaches.
type Evidence string

const (
	// EvidenceCall: the test reaches a call named for the method, such as
	// client.CreateQueue(...) for google.cloud.tasks.v2.CloudTasks/CreateQueue,
	// or svc.ManagedZones.Create(...) for dns.managedZones.create, and drives
	// the official Google SDK of that API.
	EvidenceCall Evidence = "call"
	// EvidenceSDK: the test drives the official Google SDK of the method's
	// API, but through a handwritten client whose calls are not named for
	// the RPC (cloud.google.com/go/storage's NewWriter is storage.objects.insert),
	// so the call itself is pinned by the covers: annotation alone.
	EvidenceSDK Evidence = "sdk"
	// EvidenceNone: the test reaches no official Google SDK of the method's
	// API. A covers: annotation on it is a claim nothing backs, so the method
	// is not tested.
	EvidenceNone Evidence = "none"
)

// officialPrefixes are the import paths of Google's official SDKs and the
// code generated into them: Cloud Client Libraries, the generated REST
// clients, their gRPC stubs, and the Gen AI SDK.
var officialPrefixes = []string{
	"cloud.google.com/go/",
	"google.golang.org/api/",
	"google.golang.org/genproto/googleapis/",
	"google.golang.org/genai",
	"firebase.google.com/go",
}

// helperSuffixes are official packages that are not an API's client: an
// option or error type, an iterator, a date type. Using one alone drives no
// API.
var helperSuffixes = []string{
	"/option", "/googleapi", "/iterator", "/civil", "/compute/metadata", "/transport",
	"/auth", "/auth/credentials", "/apierror", "/rpc/status", "/rpc/code", "/rpc/errdetails",
	"/type/expr", "/type/date", "/type/latlng", "/type/money", "/api/annotations",
}

func isOfficial(path string) bool {
	ok := false
	for _, p := range officialPrefixes {
		if strings.HasPrefix(path, p) || path == strings.TrimSuffix(p, "/") {
			ok = true
		}
	}
	if !ok {
		return false
	}
	for _, s := range helperSuffixes {
		if strings.HasSuffix(path, s) {
			return false
		}
	}
	return true
}

// testCode is what one test function reaches.
type testCode struct {
	// sdks are the official SDK import paths it calls into.
	sdks map[string]bool
	// names are the selector names it calls (x.Foo(...) gives Foo).
	names map[string]bool
	// pairs are the selector chains it calls (x.Keys.Create(...) gives
	// "Keys.Create").
	pairs map[string]bool
	// sdkNames are the names it uses from an official SDK package, such as
	// InsertNetworkRequest from computepb.InsertNetworkRequest.
	sdkNames map[string]bool
	// cli is true when it runs an official Google CLI (gcloud, bq, gsutil),
	// the Google Cloud SDK, or a script using an official SDK for another
	// language.
	cli bool
}

// compatCode is package compat, parsed.
type compatCode struct {
	// roots are the directories a fixture path may be relative to: the
	// repository root and test/compat.
	roots   []string
	fixture map[string]bool
	funcs   map[string][]*ast.FuncDecl // name → declarations (a method name may have several)
	imports map[*ast.FuncDecl]map[string]string
	cache   map[string]*testCode
	// consts are the package's string constants, as EnvKMS.
	consts map[string]string
}

func loadCompat(root string) (*compatCode, error) {
	dir := filepath.Join(root, "test", "compat")
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	c := &compatCode{roots: []string{root, dir}, fixture: map[string]bool{}, funcs: map[string][]*ast.FuncDecl{}, imports: map[*ast.FuncDecl]map[string]string{}, cache: map[string]*testCode{}, consts: map[string]string{}}
	fset := token.NewFileSet()
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		file, err := parser.ParseFile(fset, f, src, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		imps := map[string]string{}
		for _, is := range file.Imports {
			p, _ := strconv.Unquote(is.Path.Value)
			name := ""
			if is.Name != nil {
				name = is.Name.Name
			} else {
				name = defaultImportName(p)
			}
			if name == "_" || name == "." {
				continue
			}
			imps[name] = p
		}
		for _, d := range file.Decls {
			if gd, ok := d.(*ast.GenDecl); ok && gd.Tok == token.CONST {
				for _, sp := range gd.Specs {
					vs := sp.(*ast.ValueSpec)
					for i, n := range vs.Names {
						if i < len(vs.Values) {
							if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
								if v, err := strconv.Unquote(lit.Value); err == nil {
									c.consts[n.Name] = v
								}
							}
						}
					}
				}
			}
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			c.funcs[fn.Name.Name] = append(c.funcs[fn.Name.Name], fn)
			c.imports[fn] = imps
		}
	}
	return c, nil
}

// defaultImportName is the name a package is imported under when the
// import does not rename it: its last path element, less a major version
// suffix and a "go-" prefix or "-go" suffix.
func defaultImportName(path string) string {
	parts := strings.Split(path, "/")
	last := parts[len(parts)-1]
	if len(parts) > 1 && len(last) > 1 && last[0] == 'v' && isDigits(last[1:]) {
		last = parts[len(parts)-2]
	}
	last = strings.TrimPrefix(last, "go-")
	last = strings.TrimSuffix(last, "-go")
	last = strings.TrimSuffix(last, ".go")
	return strings.ReplaceAll(last, "-", "_")
}

func isDigits(s string) bool {
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return s != ""
}

// reach is what the named test function reaches: its body and, transitively,
// every function of the package it calls or refers to. A method call x.m()
// reaches every method m of the package, since which one is a type question
// this reader does not answer; that over-approximates, never misses.
func (c *compatCode) reach(test string) *testCode {
	if tc, ok := c.cache[test]; ok {
		return tc
	}
	tc := &testCode{sdks: map[string]bool{}, names: map[string]bool{}, pairs: map[string]bool{}, sdkNames: map[string]bool{}}
	c.cache[test] = tc
	seen := map[*ast.FuncDecl]bool{}
	var queue []*ast.FuncDecl
	for _, fn := range c.funcs[test] {
		if fn.Recv == nil {
			queue = append(queue, fn)
		}
	}
	for len(queue) > 0 {
		fn := queue[0]
		queue = queue[1:]
		if seen[fn] {
			continue
		}
		seen[fn] = true
		imps := c.imports[fn]
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.BasicLit:
				if n.Kind == token.STRING {
					if v, err := strconv.Unquote(n.Value); err == nil && (runsOfficialCLI(v) || c.officialFixture(v)) {
						tc.cli = true
					}
				}
			case *ast.Ident:
				// A call f(...) or a reference to f, as in t.Run(name, f).
				for _, d := range c.funcs[n.Name] {
					if d.Recv == nil {
						queue = append(queue, d)
					}
				}
			case *ast.SelectorExpr:
				if id, ok := n.X.(*ast.Ident); ok {
					if p, ok := imps[id.Name]; ok {
						if isOfficial(p) {
							tc.sdks[p] = true
							tc.sdkNames[n.Sel.Name] = true
						}
						return false
					}
				}
				tc.names[n.Sel.Name] = true
				if inner, ok := n.X.(*ast.SelectorExpr); ok {
					tc.pairs[inner.Sel.Name+"."+n.Sel.Name] = true
				}
				for _, d := range c.funcs[n.Sel.Name] {
					if d.Recv != nil {
						queue = append(queue, d)
					}
				}
			}
			return true
		})
	}
	return tc
}

// runsOfficialCLI reports whether a string literal starts an official
// Google CLI, the Google Cloud SDK's gcloud, bq or gsutil, or is a script
// importing an official Google SDK for Python or Node.js.
func runsOfficialCLI(s string) bool {
	switch s {
	case "gcloud", "bq", "gsutil":
		return true
	}
	return importsOfficialSDK(s)
}

// officialFixture reports whether a string literal names a testdata
// fixture, a file or directory, that installs or imports an official Google
// SDK for another language: a Python or Node.js program the test runs, as
// in testdata/aiplatformpy (google-cloud-aiplatform).
func (c *compatCode) officialFixture(lit string) bool {
	i := strings.Index(lit, "testdata/")
	if i < 0 {
		return false
	}
	rel := filepath.FromSlash(strings.TrimRight(lit[i:], "/"))
	if v, ok := c.fixture[rel]; ok {
		return v
	}
	found := false
	for _, r := range c.roots {
		path := filepath.Join(r, rel)
		_ = filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error {
			if err != nil || found {
				return filepath.SkipDir
			}
			if d.IsDir() {
				if strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if info, err := d.Info(); err != nil || info.Size() > 1<<20 {
				return nil
			}
			b, err := os.ReadFile(p)
			if err == nil && importsOfficialSDK(string(b)) {
				found = true
			}
			return nil
		})
	}
	c.fixture[rel] = found
	return found
}

// sdkMarkers name an official Google SDK in another language's program or
// its install: a Python package or import, a Node.js package.
var sdkMarkers = []string{
	"google-cloud-", "from google.cloud import", "import google.cloud.", "from google.cloud.",
	"@google-cloud/", "google-genai", "from google import genai", "@google/genai",
}

func importsOfficialSDK(src string) bool {
	for _, m := range sdkMarkers {
		if strings.Contains(src, m) {
			return true
		}
	}
	return false
}

// genericTokens never identify an API: they are in every package path.
var genericTokens = map[string]bool{
	"google": true, "cloud": true, "com": true, "golang": true, "org": true, "api": true, "apis": true,
	"googleapis": true, "genproto": true, "devtools": true, "type": true, "admin": true,
	"projects": true, "locations": true, "v1": true, "v2": true, "v3": true,
}

// apiAliases join an API's name in its proto package or discovery ID to the
// name its SDK's import path uses, where the two differ.
var apiAliases = map[string][]string{
	"aiplatform":             {"genai", "vertexai"},
	"sql":                    {"sqladmin", "cloudsqlconn"},
	"grafeas":                {"containeranalysis"},
	"cloudasset":             {"asset"},
	"clouddms":               {"datamigration"},
	"cloudresourcemanager":   {"resourcemanager"},
	"cloudidentity":          {"cloudidentity"},
	"sts":                    {"sts", "iam", "auth"},
	"tasks":                  {"cloudtasks"},
	"redis":                  {"redis", "memorystore"},
	"cluster":                {"redis"},
	"dataflow":               {"dataflow"},
	"logging":                {"logging"},
	"documentai":             {"documentai"},
	"orgpolicy":              {"orgpolicy"},
	"storagebatchoperations": {"storagebatchoperations"},
	"storagetransfer":        {"storagetransfer"},
	"storageinsights":        {"storageinsights"},
	"firestore":              {"firestore", "datastore"},
	"datastore":              {"datastore", "firestore"},
	"datacatalog":            {"datacatalog"},
	"budgets":                {"billing"},
	"memorystore":            {"memorystore", "valkey"},
	"inventory":              {"kms"},
	"kms":                    {"kms"},
	"publishing":             {"eventarc"},
	"executions":             {"workflows"},
	"securesourcemanager":    {"securesourcemanager"},
}

// mixins are services every API's client serves alongside its own, so any
// official SDK of the method's area may call them.
var mixins = []string{
	"google.cloud.location.Locations/",
	"google.longrunning.Operations/",
	"google.iam.v1.IAMPolicy/",
}

// apiTokens are the words naming a method's API: for
// google.cloud.kms.v1.KeyManagementService/Encrypt, "kms"; for
// dns.managedZones.create, "dns".
func apiTokens(method string) []string {
	var raw []string
	if svc, _, ok := strings.Cut(method, "/"); ok {
		parts := strings.Split(svc, ".")
		raw = parts[:len(parts)-1] // less the service name
	} else {
		raw = []string{strings.Split(method, ".")[0]}
	}
	var out []string
	for _, t := range raw {
		t = strings.ToLower(t)
		if genericTokens[t] || isVersion(t) {
			continue
		}
		out = append(out, t)
		out = append(out, apiAliases[t]...)
	}
	return out
}

func isVersion(s string) bool {
	return len(s) > 1 && s[0] == 'v' && unicode.IsDigit(rune(s[1]))
}

// sdkFor reports whether an official SDK import path is one of the
// method's API: a path element and an API token, one containing the other.
func sdkFor(method, path string) bool {
	for _, m := range mixins {
		if strings.HasPrefix(method, m) {
			return true
		}
	}
	toks := apiTokens(method)
	for _, el := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '.' || r == '-' }) {
		el = strings.ToLower(el)
		if len(el) < 3 || genericTokens[el] || isVersion(el) || strings.HasPrefix(el, "apiv") {
			continue
		}
		el = strings.TrimSuffix(el, "pb")
		for _, t := range toks {
			if len(t) >= 3 && (strings.Contains(el, t) || strings.Contains(t, el)) {
				return true
			}
		}
	}
	return false
}

// callNames are the selector calls that name a method: Encrypt for a gRPC
// method; for a discovery method, its resource and verb (Keys.Create).
func callNames(method string) (name, pair string) {
	if _, m, ok := strings.Cut(method, "/"); ok {
		return m, ""
	}
	parts := strings.Split(method, ".")
	verb := upperFirst(parts[len(parts)-1])
	if len(parts) >= 3 {
		return verb, upperFirst(parts[len(parts)-2]) + "." + verb
	}
	return verb, ""
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// evidenceFor grades what test shows about method.
func (c *compatCode) evidenceFor(test, method string) Evidence {
	tc := c.reach(test)
	sdk := false
	for p := range tc.sdks {
		if sdkFor(method, p) {
			sdk = true
			break
		}
	}
	if !sdk {
		if tc.cli {
			return EvidenceSDK
		}
		return EvidenceNone
	}
	name, pair := callNames(method)
	if pair != "" {
		if tc.pairs[pair] {
			return EvidenceCall
		}
	} else if tc.names[name] {
		return EvidenceCall
	}
	for _, req := range requestTypes(method) {
		if tc.sdkNames[req] {
			return EvidenceCall
		}
	}
	return EvidenceSDK
}

// requestTypes are the request message names an SDK call of the method
// builds: CreateQueueRequest for CloudTasks/CreateQueue; for a discovery
// method, the verb and the singular resource, as the generated Compute
// client names them (compute.networks.insert: InsertNetworkRequest).
func requestTypes(method string) []string {
	if _, m, ok := strings.Cut(method, "/"); ok {
		return []string{m + "Request"}
	}
	parts := strings.Split(method, ".")
	if len(parts) < 3 {
		return nil
	}
	verb, res := upperFirst(parts[len(parts)-1]), upperFirst(parts[len(parts)-2])
	var out []string
	for _, sing := range singulars(res) {
		out = append(out, verb+sing+"Request")
	}
	return out
}

// singulars are the candidate singular forms of a plural resource name.
func singulars(s string) []string {
	out := []string{s}
	switch {
	case strings.HasSuffix(s, "ies"):
		out = append(out, strings.TrimSuffix(s, "ies")+"y")
	case strings.HasSuffix(s, "sses"), strings.HasSuffix(s, "xes"), strings.HasSuffix(s, "ches"), strings.HasSuffix(s, "shes"):
		out = append(out, strings.TrimSuffix(s, "es"))
	}
	if strings.HasSuffix(s, "s") {
		out = append(out, strings.TrimSuffix(s, "s"))
	}
	return out
}
