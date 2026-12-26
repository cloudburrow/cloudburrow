package archtest

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/token"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Rule: the instance's own clients of its own ports present a credential
// (#3413, #3436). Every service port refuses a call without one the
// instance issued, CloudBurrow's own code included, so a client CloudBurrow
// builds of one of its ports must get its credential the one shared way:
// internal/apiauth's Instance and Agent forms (InstanceDial, InstancePerRPC,
// InstanceTransport, InstanceHTTP, AgentPerRPC, AgentTransport, AsAgent;
// Pod* are their older names), or cmd/cloudburrow's owner forms (ownerDial,
// ownerGRPC, ownerREST, ownerHTTP, ownerHTTPWith), which present the same
// owner token apiauth.UseSelf gives the internal packages.
//
// The test reads every non-test Go file of the module and fails:
//   - a plaintext gRPC client (grpc.NewClient, Dial or DialContext with
//     insecure transport credentials) whose options name no credential:
//     each one that needs none says why in insecureDialAllowed (a front's
//     own emulator upstream, which checks nothing; a user's own backend);
//   - a function that builds a Google client with
//     option.WithoutAuthentication and names no credential: the client
//     reaches a port with none;
//   - the literal "Bearer owner" outside the files that speak to an
//     emulator directly (the emulator's own owner credential, which no port
//     accepts: firestoreadmin.EmulatorAuth sends it after the port has
//     checked the caller's).
//
// What it cannot see:
//   - a plain net/http client (http.Get, &http.Client{}) that calls one of
//     the instance's ports with no credential: a URL is a runtime string;
//   - a URL or address built at runtime that names a port the dial's
//     allow-list reason says is something else;
//   - a credential named but wrong for the call (the owner's where a
//     service agent's or the caller's should be judged): that is the
//     identity rule, which reviews and the IAM enforcement compat tests
//     hold;
//   - subprocesses and scripts: gcloud, bq, kubectl, the shell scripts,
//     and the Python, Node and Java tools in pods and images;
//   - a client built from options passed in from elsewhere (opts...): the
//     caller that builds them is read, not the flow between them.

// credentialRE names a credential option in an expression.
var credentialRE = regexp.MustCompile(`\b(apiauth\.(Instance|Agent|Pod)\w*|owner(Dial|GRPC|REST|HTTP|HTTPWith|PerRPC|TokenSource|Source)\b|withOwner|bearerTransport|WithPerRPCCredentials|PerRPCCredsCallOption|WithTokenSource|WithCredentials|WithAPIKey)`)

// insecureDialAllowed are the plaintext gRPC clients that present no
// credential, by file and target, each with why it needs none.
var insecureDialAllowed = map[string]string{
	// A front's own emulator, in its pod: the emulator checks no
	// credential, and the front's port has checked the caller's.
	"internal/bigqueryfront/storageread.go: grpc.NewClient(upstream)": "the BigQuery Storage Read emulator behind the BigQuery front",
	"internal/bigtablefront/front.go: grpc.NewClient(upstream)":       "the Bigtable emulator behind its front",
	"internal/callfront/datastoredbs.go: grpc.NewClient(d.addr)":      "the Datastore emulator behind its call front",
	"internal/firestoreadmin/transfer.go: grpc.NewClient(a.emulator)": "the Firestore emulator behind its front, as its owner (asOwner)",
	"internal/pubsubfront/front.go: grpc.NewClient(upstream)":         "the Pub/Sub emulator behind its front",
	"internal/queryfront/queryfront.go: grpc.NewClient(addr)":         "the Firestore or Datastore emulator behind its query front",
	"internal/spannerfront/instances.go: grpc.NewClient(emulator)":    "the Spanner emulator behind its front",
	// A user's own server, never one of the instance's ports.
	"internal/prediction/grpcraw.go: grpc.NewClient(gateway)":                         "a user's model server, through the Knative ingress, as Vertex AI calls a custom container",
	"internal/service/dataproc/bridge.go: grpc.NewClient(\"passthrough:///\" + addr)": "a user's Dataproc session's Spark Connect server",
	// Options from the caller.
	"internal/service/storage/cmek.go: grpc.NewClient(addr)": "DialKMS takes its credential from the caller: the storage server's apiauth.InstanceDial",
}

func TestInternalClientsPresentACredential(t *testing.T) {
	dials := map[string][]string{}
	woa := map[string][]string{}
	owner := map[string][]string{}
	for _, p := range packages(t) {
		if !under(p.ImportPath, "cmd") && !under(p.ImportPath, "internal") {
			continue
		}
		if strings.HasSuffix(p.ImportPath, "test") {
			// a test helper package (apiauthtest, grpchttptest)
			continue
		}
		for _, f := range append(append([]string{}, p.GoFiles...), p.CgoFiles...) {
			path := filepath.Join(p.Dir, f)
			fset := token.NewFileSet()
			file := parse(t, fset, path)
			grpcName := importName(file, "google.golang.org/grpc")
			optionName := importName(file, "google.golang.org/api/option")
			at := func(n ast.Node) string { return relFile(path) + ":" + itoa(fset.Position(n.Pos()).Line) }
			ast.Inspect(file, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.BasicLit:
					if n.Kind == token.STRING && strings.Contains(n.Value, "Bearer owner") {
						k := relFile(path) + `: "Bearer owner"`
						owner[k] = append(owner[k], at(n))
					}
				case *ast.CallExpr:
					sel, ok := n.Fun.(*ast.SelectorExpr)
					if !ok || grpcName == "" {
						return true
					}
					if id, ok := sel.X.(*ast.Ident); !ok || id.Name != grpcName {
						return true
					}
					switch sel.Sel.Name {
					case "NewClient", "Dial", "DialContext":
					default:
						return true
					}
					src := exprText(fset, n)
					if !strings.Contains(src, "insecure.") || credentialRE.MatchString(src) {
						return true
					}
					target := ""
					for _, a := range n.Args {
						if s := exprText(fset, a); s != "ctx" {
							target = s
							break
						}
					}
					k := relFile(path) + ": grpc." + sel.Sel.Name + "(" + target + ")"
					dials[k] = append(dials[k], at(n))
				}
				return true
			})
			if optionName == "" {
				continue
			}
			// option.WithoutAuthentication: each function using it names
			// a credential too.
			for _, d := range file.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				uses := false
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "WithoutAuthentication" {
						if id, ok := sel.X.(*ast.Ident); ok && id.Name == optionName {
							uses = true
						}
					}
					return true
				})
				if uses && !credentialRE.MatchString(exprText(fset, fn.Body)) {
					k := relFile(path) + ": " + fn.Name.Name + " uses option.WithoutAuthentication"
					woa[k] = append(woa[k], at(fn))
				}
			}
		}
	}
	compare(t, "a plaintext gRPC client of the instance presents no credential (#3436); give it apiauth.InstanceDial (or AgentPerRPC), or say why it needs none", dials, insecureDialAllowed)
	compare(t, "a Google client built WithoutAuthentication presents no credential (#3436); add apiauth's or the owner's", woa, map[string]string{})
	compare(t, `"Bearer owner" is the emulator's own credential, which no port of the instance accepts (#3436)`, owner, bearerOwnerAllowed)
}

// bearerOwnerAllowed are the files that send the emulator its owner
// credential directly, after the port checked the caller's.
var bearerOwnerAllowed = map[string]string{
	"internal/firestoreadmin/clientauth.go: \"Bearer owner\"": "a server library's call, sent to the emulator as its owner after the port checked its credential",
	"internal/firestoreadmin/transfer.go: \"Bearer owner\"":   "the front's own export and import calls of its emulator (asOwner)",
}

func exprText(fset *token.FileSet, n ast.Node) string {
	var b bytes.Buffer
	_ = format.Node(&b, fset, n)
	return b.String()
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
