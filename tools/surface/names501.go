package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strings"
)

// A 501 must name the method it refuses (#2623). tools/coverage's
// in-process check (TestTheRegistryMatchesTheServers) holds every gRPC
// server's UNIMPLEMENTED answers to that. The APIs served over HTTP only,
// whose methods are discovery IDs (compute.instances.insert), answer their
// 501s from their own packages, so each has a test there that sends every
// method its table marks unimplemented and fails a 501 whose message does
// not name the method (apierror.NamesMethod). http501Tests names that test
// for each, and -check fails an HTTP-only API with a 501 and no such test,
// or a test that does not call apierror.NamesMethod.
var http501Tests = map[string]string{
	"backupdr":         "internal/service/backupdr/unimplemented2623_test.go TestApplianceMethodsAnswer501NamingThem",
	"cloudidentity":    "internal/service/resourcemanager/groups_test.go TestCloudIdentityUnservedAre501",
	"compute":          "internal/service/compute/methods_test.go TestEveryUnservedMethodIsNotImplemented",
	"dns":              "internal/service/dns/methods_test.go TestEveryUnservedMethodIs501",
	"gkehub":           "internal/service/gkehub/methods_test.go TestUnimplementedMethodsAnswer501",
	"observability":    "internal/service/logging/observability_test.go TestObservabilityReportsAreUnimplemented",
	"runv1":            "internal/adapter/run/v1methods_test.go TestV1EveryUnservedMethodIsNotImplemented",
	"sqladmin":         "internal/service/sqladmin/server_test.go TestEveryUnservedMethodIsNotImplemented",
	"storage":          "internal/service/storage/server_test.go TestStorageEveryUnbuiltMethodIsNotImplemented",
	"workloadidentity": "internal/service/resourcemanager/workloadidentity_test.go TestWorkloadIdentityUnservedAre501",
}

// httpOnlyGRPCNamed are the APIs whose methods carry gRPC names but are
// served as JSON only, out of tools/coverage's in-process gRPC check's
// reach (Cloud Asset Inventory, #2361).
var httpOnlyGRPCNamed = map[string]bool{"cloudasset": true}

// check501Names fails an HTTP-only service answering a 501 that no test
// holds to naming its method.
func check501Names(root string, svcs []Service) []string {
	var problems []string
	keys := map[string]bool{}
	for _, s := range svcs {
		keys[s.Key] = true
		var http501 []string
		for _, r := range s.Rows {
			if r.Status == Status501 && r.Evidence == "unimplemented" && (!strings.Contains(r.Method, "/") || httpOnlyGRPCNamed[s.Key]) {
				http501 = append(http501, r.Method)
			}
		}
		if len(http501) > 0 && http501Tests[s.Key] == "" {
			problems = append(problems, fmt.Sprintf("%s answers 501 over HTTP for %s and more, and no test holds those 501s to naming the method: "+
				"add one that sends each and checks apierror.NamesMethod, and name it in tools/surface's http501Tests", s.Key, http501[0]))
		}
	}
	var names []string
	for k := range http501Tests {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		if !keys[k] {
			problems = append(problems, fmt.Sprintf("tools/surface's http501Tests names %s, which is no service", k))
			continue
		}
		file, fn, _ := strings.Cut(http501Tests[k], " ")
		if err := callsNamesMethod(filepath.Join(root, filepath.FromSlash(file)), fn); err != nil {
			problems = append(problems, fmt.Sprintf("%s's 501 test: %v", k, err))
		}
	}
	return problems
}

// callsNamesMethod checks that the test function fn in file calls
// apierror.NamesMethod.
func callsNamesMethod(file, fn string) error {
	f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
	if err != nil {
		return err
	}
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Name.Name != fn || fd.Recv != nil || fd.Body == nil {
			continue
		}
		found := false
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "NamesMethod" {
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == "apierror" {
					found = true
				}
			}
			return !found
		})
		if !found {
			return fmt.Errorf("%s in %s does not check its 501s with apierror.NamesMethod", fn, file)
		}
		return nil
	}
	return fmt.Errorf("%s has no test %s", file, fn)
}
