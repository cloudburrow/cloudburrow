package apierror

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
)

// NamesMethod reports whether a 501 / UNIMPLEMENTED message names the
// method it refuses, so that a client learns what was refused, not only
// that something was (#2623). method is a gRPC full name
// (package.Service/Method) or a discovery ID (compute.instances.insert).
//
// A gRPC method is named by its name, Method, as gRPC's own "method Method
// not implemented" does; by its REST name, method, as in
// "migrationJobs.method"; or by its full name. A discovery method is named
// by its ID or by its resource and verb (instances.insert); a method of
// one part past the API (sts.token), by its ID or its verb.
func NamesMethod(msg, method string) bool {
	if svc, name, ok := strings.Cut(method, "/"); ok {
		if name == "" {
			return false
		}
		rest := strings.ToLower(name[:1]) + name[1:]
		return containsWord(msg, name) || containsWord(msg, rest) || strings.Contains(msg, method) || strings.Contains(msg, svc+"."+name)
	}
	if strings.Contains(msg, method) {
		return true
	}
	parts := strings.Split(method, ".")
	switch {
	case len(parts) >= 3:
		return containsWord(msg, strings.Join(parts[len(parts)-2:], "."))
	case len(parts) == 2:
		return containsWord(msg, parts[1])
	}
	return false
}

// containsWord reports whether s holds word bounded by characters that
// cannot continue it, so that Get is not found in GetFoo, nor
// instances.get in instances.getIamPolicy or regionInstances.get.
func containsWord(s, word string) bool {
	for i := 0; ; {
		j := strings.Index(s[i:], word)
		if j < 0 {
			return false
		}
		start, end := i+j, i+j+len(word)
		if (start == 0 || !isIdent(s[start-1])) && (end == len(s) || !isIdent(s[end])) {
			return true
		}
		i = start + 1
	}
}

func isIdent(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// NameMethod returns err with method named at the head of its message when
// err is UNIMPLEMENTED and its message does not name the method already, so
// that every 501 a server answers says which method it refuses; any other
// error, nil included, is returned unchanged.
func NameMethod(err error, method string) error {
	e := From(err)
	if e == nil || e.Code != codes.Unimplemented || method == "" || NamesMethod(e.Message, method) {
		return err
	}
	named := *e
	named.Message = method + ": " + e.Message
	return &named
}

// DiscoveryID is the discovery ID of the REST method a request names, for
// an API whose paths follow Google's resource pattern: path, relative to
// the version (projects/p/locations/l/scopes/s:verb), alternates
// collections and IDs. The verb is the custom method's (":verb"), or else
// the standard method's, from the HTTP method and whether the path ends in
// an ID: list and create on a collection, get, patch, update and delete on
// a resource. api is the ID's first part (gkehub, iam). It is "" for a path
// that is no such method.
func DiscoveryID(api, httpMethod, path string) string {
	verb := ""
	if i := strings.LastIndex(path, ":"); i > strings.LastIndex(path, "/") {
		verb, path = path[i+1:], path[:i]
	}
	segs := strings.Split(strings.Trim(path, "/"), "/")
	if len(segs) == 0 || segs[0] == "" {
		return ""
	}
	var names []string
	for i := 0; i < len(segs); i += 2 {
		names = append(names, segs[i])
	}
	resource := len(segs)%2 == 0
	if verb == "" {
		switch {
		case httpMethod == "GET" && resource:
			verb = "get"
		case httpMethod == "GET":
			verb = "list"
		case httpMethod == "POST" && !resource:
			verb = "create"
		case httpMethod == "PATCH" && resource:
			verb = "patch"
		case httpMethod == "PUT" && resource:
			verb = "update"
		case httpMethod == "DELETE" && resource:
			verb = "delete"
		default:
			return ""
		}
	}
	return api + "." + strings.Join(names, ".") + "." + verb
}

// NamingWriter wraps a ResponseWriter for a request that names method: a
// 501 written through it is held until Finish, which puts the method at
// the head of the JSON error's message when the message does not name it
// already. Any other answer passes straight through.
type NamingWriter struct {
	http.ResponseWriter
	method    string
	holding   bool
	wroteHead bool
	buf       bytes.Buffer
}

// NameUnimplemented returns w wrapped for a request that names method.
// Call Finish when the handler returns.
func NameUnimplemented(w http.ResponseWriter, method string) *NamingWriter {
	return &NamingWriter{ResponseWriter: w, method: method}
}

func (n *NamingWriter) WriteHeader(code int) {
	if code == http.StatusNotImplemented && !n.wroteHead {
		n.holding, n.wroteHead = true, true
		return
	}
	n.wroteHead = true
	n.ResponseWriter.WriteHeader(code)
}

func (n *NamingWriter) Write(b []byte) (int, error) {
	if n.holding {
		return n.buf.Write(b)
	}
	n.wroteHead = true
	return n.ResponseWriter.Write(b)
}

// Flush flushes an answer that is not held.
func (n *NamingWriter) Flush() {
	if f, ok := n.ResponseWriter.(http.Flusher); ok && !n.holding {
		f.Flush()
	}
}

// Finish writes a held 501, its message naming the method.
func (n *NamingWriter) Finish() {
	if !n.holding {
		return
	}
	body := nameInBody(n.buf.Bytes(), n.method)
	n.ResponseWriter.Header().Set("Content-Length", strconv.Itoa(len(body)))
	n.ResponseWriter.WriteHeader(http.StatusNotImplemented)
	_, _ = n.ResponseWriter.Write(body)
}

// nameInBody puts method at the head of a Google JSON error's message, and
// of each errors[] message equal to it, unless it names the method; a body
// that is not such an error is returned as it is.
func nameInBody(body []byte, method string) []byte {
	var m map[string]any
	if json.Unmarshal(body, &m) != nil {
		return body
	}
	e, ok := m["error"].(map[string]any)
	if !ok {
		return body
	}
	msg, _ := e["message"].(string)
	if NamesMethod(msg, method) {
		return body
	}
	e["message"] = method + ": " + msg
	if list, ok := e["errors"].([]any); ok {
		for _, x := range list {
			if d, ok := x.(map[string]any); ok && d["message"] == msg {
				d["message"] = e["message"]
			}
		}
	}
	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return out
}
