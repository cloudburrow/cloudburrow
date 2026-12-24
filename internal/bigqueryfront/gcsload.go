package bigqueryfront

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/apiauth"
)

// A CSV load from Cloud Storage (sourceUris) is read by the front (#944).
//
// The emulator reads such a load's objects itself, from the Cloud Storage
// its STORAGE_EMULATOR_HOST names (the instance's, #919), and loads them
// as it loads an upload, so it takes the first row of each file as a
// header (csvLoad) and ignores the load's CSV options (csvDialect). The
// front cannot change data it does not see, so it reads the objects
// itself, from the same Cloud Storage (the --storage address it is started
// with, never storage.googleapis.com), and sends them to the emulator as
// the data of a multipart upload of the same job, without its sourceUris:
// the path a load from the client takes, whose data the front passes
// through csvStream. BigQuery skips skipLeadingRows rows of each file; so
// does the front, file by file, and the files are loaded as one job, in
// the order of their URIs and, for a wildcard, of their names.
//
// A URI may name one object, or many with one * wildcard in the object
// name, which matches any run of characters: "You can use only one
// wildcard for objects (filenames) within your bucket"
// (https://cloud.google.com/bigquery/docs/batch-loading-data#load-wildcards),
// as the emulator reads it too (its source, importFromGCS). An object that
// does not exist, or a wildcard that matches none, is 404 notFound, and
// nothing is loaded.

// storageReader reads objects from the instance's Cloud Storage JSON API.
type storageReader struct {
	base   string
	client *http.Client
}

func newStorageReader(endpoint string) *storageReader {
	if endpoint == "" {
		return nil
	}
	if !strings.Contains(endpoint, "://") {
		endpoint = "http://" + endpoint
	}
	return &storageReader{base: strings.TrimRight(endpoint, "/"), client: &http.Client{Timeout: 10 * time.Minute,
		Transport: storageRetry{next: apiauth.PodTransport(storageTransport, endpoint)}}} // #3413
}

// gsObject is one object a load reads.
type gsObject struct {
	bucket, name string
}

func (o gsObject) uri() string { return "gs://" + o.bucket + "/" + o.name }

// resolve returns the objects a load's URIs name, in order, or why the
// load cannot read them: a loadDataError.
func (s *storageReader) resolve(ctx context.Context, uris []string) ([]gsObject, error) {
	var out []gsObject
	for _, uri := range uris {
		rest, ok := strings.CutPrefix(uri, "gs://")
		bucket, name, ok2 := strings.Cut(rest, "/")
		if !ok || !ok2 || bucket == "" || name == "" {
			return nil, &loadDataError{code: http.StatusBadRequest, reason: "invalid",
				msg: fmt.Sprintf("Invalid source URI %q: a load reads gs://bucket/object.", uri)}
		}
		switch strings.Count(name, "*") {
		case 0:
			status, err := s.do(ctx, "/storage/v1/b/"+url.PathEscape(bucket)+"/o/"+url.PathEscape(name), nil)
			if err != nil {
				return nil, s.unreachable(uri, err)
			}
			if status != http.StatusOK {
				return nil, notFoundURI(uri, status)
			}
			out = append(out, gsObject{bucket, name})
		case 1:
			prefix, suffix, _ := strings.Cut(name, "*")
			n := len(out)
			token := ""
			for {
				q := url.Values{"prefix": {prefix}}
				if token != "" {
					q.Set("pageToken", token)
				}
				var list struct {
					Items []struct {
						Name string `json:"name"`
					} `json:"items"`
					NextPageToken string `json:"nextPageToken"`
				}
				status, err := s.do(ctx, "/storage/v1/b/"+url.PathEscape(bucket)+"/o?"+q.Encode(), &list)
				if err != nil {
					return nil, s.unreachable(uri, err)
				}
				if status != http.StatusOK {
					return nil, notFoundURI(uri, status)
				}
				for _, it := range list.Items {
					if len(it.Name) >= len(prefix)+len(suffix) && strings.HasSuffix(it.Name, suffix) && !strings.HasSuffix(it.Name, "/") {
						out = append(out, gsObject{bucket, it.Name})
					}
				}
				if token = list.NextPageToken; token == "" {
					break
				}
			}
			if len(out) == n {
				return nil, notFoundURI(uri, http.StatusNotFound)
			}
		default:
			return nil, &loadDataError{code: http.StatusBadRequest, reason: "invalid",
				msg: fmt.Sprintf("Invalid source URI %q: only one * wildcard is supported in a Cloud Storage URI.", uri)}
		}
	}
	return out, nil
}

// do reads path's JSON into v, when v is not nil.
func (s *storageReader) do(ctx context.Context, path string, v any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.base+path, nil)
	if err != nil {
		return 0, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK && v != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(v); err != nil {
			return 0, err
		}
	}
	return resp.StatusCode, nil
}

// open returns o's data.
func (s *storageReader) open(ctx context.Context, o gsObject) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		s.base+"/storage/v1/b/"+url.PathEscape(o.bucket)+"/o/"+url.PathEscape(o.name)+"?alt=media", nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, s.unreachable(o.uri(), err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, notFoundURI(o.uri(), resp.StatusCode)
	}
	return resp.Body, nil
}

func notFoundURI(uri string, status int) error {
	return &loadDataError{code: http.StatusNotFound, reason: "notFound",
		msg: fmt.Sprintf("Not found: URI %s (Cloud Storage answered HTTP %d). Nothing was loaded.", uri, status)}
}

// unreachable is why a read of uri failed when Cloud Storage did not
// answer at all, even after storageRetry's tries: not that the object is
// missing (a 404 notFound says that), but BigQuery's "temporary server
// failure such as a network connection problem", 503 backendError
// (https://cloud.google.com/bigquery/docs/error-messages), which the
// client libraries retry.
func (s *storageReader) unreachable(uri string, err error) error {
	return &loadDataError{code: http.StatusServiceUnavailable, reason: "backendError", msg: fmt.Sprintf("Error while reading "+
		"%s: the instance's Cloud Storage at %s did not answer (%v); is Cloud Storage enabled? Nothing was loaded.", uri, s.base, err)}
}

// storageFailure is the code and message of a failed read of the
// instance's Cloud Storage, said of a statement that ran nothing.
func storageFailure(err error) (int, string) {
	msg := strings.Replace(err.Error(), "Nothing was loaded.", "Nothing was run.", 1)
	if e, ok := err.(*loadDataError); ok {
		return e.code, msg
	}
	return http.StatusInternalServerError, msg
}

// gcsUpload returns a multipart upload of job, a jobs.insert body, without
// its sourceUris, with data as its data: the request r would have been
// had the client sent the data itself.
func (f front) gcsUpload(r *http.Request, job []byte, data io.ReadCloser) (*http.Request, error) {
	var body map[string]any
	dec := json.NewDecoder(bytes.NewReader(job))
	dec.UseNumber()
	if err := dec.Decode(&body); err != nil {
		return nil, err
	}
	if conf, ok := body["configuration"].(map[string]any); ok {
		if load, ok := conf["load"].(map[string]any); ok {
			delete(load, "sourceUris")
		}
	}
	meta, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	rb := make([]byte, 12)
	_, _ = rand.Read(rb)
	boundary := "cloudburrow-" + hex.EncodeToString(rb)
	head := []byte("--" + boundary + "\r\nContent-Type: application/json; charset=UTF-8\r\n\r\n")
	head = append(head, meta...)
	head = append(head, []byte("\r\n--"+boundary+"\r\nContent-Type: application/octet-stream\r\n\r\n")...)
	tail := []byte("\r\n--" + boundary + "--\r\n")
	// The emulator serves uploads only under /upload/bigquery/v2 (its
	// uploadAPIEndpoint), whatever prefix the client's REST path had.
	p := "/upload/bigquery/v2" + strings.TrimPrefix(f.base, "/bigquery/v2") + "/jobs"
	u := *r.URL
	u.Path, u.RawPath = p, ""
	if unescaped, err := url.PathUnescape(p); err == nil {
		u.Path, u.RawPath = unescaped, p
	}
	u.RawQuery = url.Values{"uploadType": {"multipart"}}.Encode()
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, u.String(),
		io.MultiReader(bytes.NewReader(head), data, bytes.NewReader(tail)))
	if err != nil {
		return nil, err
	}
	// Closing the body, as the transport does when it is done with the
	// request, ends the data's stream.
	req.Body = struct {
		io.Reader
		io.Closer
	}{req.Body, data}
	req.Host = r.Host
	req.Proto, req.ProtoMajor, req.ProtoMinor = "HTTP/1.1", 1, 1
	req.RemoteAddr = r.RemoteAddr
	req.Header.Set("Content-Type", "multipart/related; boundary="+boundary)
	req.ContentLength = -1
	return req, nil
}

// objectSizes returns how many objects a load's URIs name and their bytes,
// matched as the emulator matches them when it reads a load from Cloud
// Storage itself (#966): its source, importFromGCS, reads an object named
// with no wildcard, and with one, every object listed under the prefix
// before it whose name ends with the text after it. It reads the objects'
// sizes from the same Cloud Storage, after the load.
func (s *storageReader) objectSizes(ctx context.Context, uris []string) (files, n int64, err error) {
	type object struct {
		Name string      `json:"name"`
		Size json.Number `json:"size"`
	}
	add := func(o object) error {
		size, err := o.Size.Int64()
		if err != nil {
			return err
		}
		files, n = files+1, n+size
		return nil
	}
	for _, uri := range uris {
		bucket, name, ok := strings.Cut(strings.TrimPrefix(uri, "gs://"), "/")
		if !strings.HasPrefix(uri, "gs://") || !ok {
			return 0, 0, fmt.Errorf("invalid URI %q", uri)
		}
		switch strings.Count(name, "*") {
		case 0:
			var o object
			status, err := s.do(ctx, "/storage/v1/b/"+url.PathEscape(bucket)+"/o/"+url.PathEscape(name), &o)
			if err != nil || status != http.StatusOK {
				return 0, 0, fmt.Errorf("object %s: %d %v", uri, status, err)
			}
			if err := add(o); err != nil {
				return 0, 0, err
			}
		case 1:
			prefix, suffix, _ := strings.Cut(name, "*")
			token := ""
			for {
				q := url.Values{"prefix": {prefix}}
				if token != "" {
					q.Set("pageToken", token)
				}
				var list struct {
					Items         []object `json:"items"`
					NextPageToken string   `json:"nextPageToken"`
				}
				status, err := s.do(ctx, "/storage/v1/b/"+url.PathEscape(bucket)+"/o?"+q.Encode(), &list)
				if err != nil || status != http.StatusOK {
					return 0, 0, fmt.Errorf("list %s: %d %v", uri, status, err)
				}
				for _, o := range list.Items {
					if strings.HasSuffix(o.Name, suffix) {
						if err := add(o); err != nil {
							return 0, 0, err
						}
					}
				}
				if token = list.NextPageToken; token == "" {
					break
				}
			}
		default:
			return 0, 0, fmt.Errorf("invalid URI %q", uri)
		}
	}
	return files, n, nil
}

// A load of several objects (#1079). The emulator reads a load from Cloud
// Storage itself one object at a time, each in a transaction of its own,
// and gives only the first the job's writeDisposition (its source,
// importFromGCS): measured through the front with the official Go client,
// a NEWLINE_DELIMITED_JSON load of two objects whose second failed left
// the table with the first object's rows, its own gone under
// WRITE_TRUNCATE and WRITE_TRUNCATE_DATA and kept under WRITE_APPEND.
// BigQuery loads all of a job or none of it. So the front reads every CSV
// and JSON load from Cloud Storage itself (csvLoad, jsonLoad) and sends
// the objects to the emulator as one upload, which it loads in one
// transaction; a Parquet load the front carries out itself
// (parquetload.go). With no Cloud Storage given to the front (--storage),
// a load of several objects names objects there is no Cloud Storage to
// hold, and is answered as BigQuery answers a URI that names none: 404
// notFound, "Not found: URI" (#1457), the answer an instance whose Cloud
// Storage is not enabled gives (storageReader.unreachable); a load of a
// single object is sent on.

// severalObjects reports whether uris can name more than one object:
// more than one URI, or a wildcard.
func severalObjects(uris []string) bool {
	return len(uris) > 1 || len(uris) == 1 && strings.Contains(uris[0], "*")
}

// writeNoStorage answers a load of several objects (severalObjects) made
// with no Cloud Storage given to the front.
func writeNoStorage(w http.ResponseWriter, uris []string) {
	writeError(w, http.StatusNotFound, "notFound", fmt.Sprintf("Not found: URI %s: CloudBurrow was given no Cloud "+
		"Storage to read it from; is Cloud Storage enabled? Nothing was loaded.", uris[0]))
}
