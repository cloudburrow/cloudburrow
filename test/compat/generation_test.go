//go:build compat

package compat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/auth"
	"google.golang.org/genai"
)

// EnvLocalAI points at the local generation endpoint.
const EnvLocalAI = "CLOUDBURROW_TEST_LOCALAI"

// localModel is the model a default instance serves. A test that hard-codes it
// is correct here: the point is that the *configured* model is the one that
// answers, and no other.
const localModel = "gemma-4-e2b-it-community"

// instanceTokenProvider is the bearer token the tests inject: one the
// instance issued, which every service port needs (#3413).
//
// It is given explicitly so the official SDK never reaches for the
// machine's Application Default Credentials, which it does by default on
// the Vertex backend, minting a real access token against a real Google
// endpoint even when the base URL is local. That is not hypothetical: it
// happened while this endpoint was being built, on a developer machine
// with gcloud configured, and the harness's environment-variable check did
// not stop it because ADC was on disk rather than in the environment.
type instanceTokenProvider struct{}

func (instanceTokenProvider) Token(ctx context.Context) (*auth.Token, error) {
	tok, err := theInstanceToken(ctx)
	if err != nil {
		return nil, err
	}
	return &auth.Token{Value: tok, Type: "Bearer", Expiry: time.Now().Add(25 * time.Minute)}, nil
}

// genaiClient returns an official SDK client pointed at the local endpoint,
// with credentials that cannot reach Google.
func genaiClient(t *testing.T, h *Harness) *genai.Client {
	t.Helper()
	return genaiClientAt(t, h, EnvLocalAI)
}

// genaiClientAt is genaiClient for the endpoint named by envVar.
func genaiClientAt(t *testing.T, h *Harness, envVar string) *genai.Client {
	t.Helper()
	addr := h.Endpoint(envVar)

	var cl *genai.Client
	var err error
	// Explicit credentials mean DetectDefault should never be called; the
	// wrapper makes sure it could find nothing if it were.
	WithoutADC(t, func() {
		cl, err = genai.NewClient(context.Background(), &genai.ClientConfig{
			Backend:  genai.BackendVertexAI,
			Project:  h.Project(),
			Location: "us-central1",
			Credentials: auth.NewCredentials(&auth.CredentialsOptions{
				TokenProvider: instanceTokenProvider{},
			}),
			HTTPOptions: genai.HTTPOptions{BaseURL: "http://" + addr},
		})
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	return cl
}

// TestGenerateContentThroughTheOfficialSDK is the claim that matters: the
// endpoint is driven by Google's own client, unmodified.
func TestGenerateContentThroughTheOfficialSDK(t *testing.T) {
	h := New(t)
	cl := genaiClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	resp, err := cl.Models.GenerateContent(ctx, localModel,
		genai.Text("Reply with the single word: ready."), nil)
	if err != nil {
		t.Fatalf("GenerateContent: %v", err)
	}

	// Protocol assertions only. What the model said is not asserted beyond
	// being present: asserting its words would make the test a measure of the
	// model's mood.
	if len(resp.Candidates) != 1 {
		t.Fatalf("candidates = %d, want 1", len(resp.Candidates))
	}
	c := resp.Candidates[0]
	if c.Content == nil || len(c.Content.Parts) == 0 {
		t.Fatal("the candidate carries no content")
	}
	if strings.TrimSpace(c.Content.Parts[0].Text) == "" {
		t.Error("the model produced no text")
	}
	if c.FinishReason != genai.FinishReasonStop {
		t.Errorf("finishReason = %q, want STOP", c.FinishReason)
	}
	// The model that ran must be named, so a substitution could not be silent.
	if resp.ModelVersion != localModel {
		t.Errorf("modelVersion = %q, want %q", resp.ModelVersion, localModel)
	}
	t.Logf("model output (not asserted): %q", strings.TrimSpace(c.Content.Parts[0].Text))
}

// TestStreamGenerateContentThroughTheOfficialSDK drives the SSE path with the
// SDK's own iterator, which is the part a hand-rolled client would not catch.
func TestStreamGenerateContentThroughTheOfficialSDK(t *testing.T) {
	h := New(t)
	cl := genaiClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	var events int
	var text strings.Builder
	var finish genai.FinishReason

	for resp, err := range cl.Models.GenerateContentStream(ctx, localModel,
		genai.Text("Count from one to five in words, one per line."), nil) {
		if err != nil {
			t.Fatalf("stream: %v", err)
		}
		events++
		if len(resp.Candidates) == 0 {
			continue
		}
		c := resp.Candidates[0]
		if c.Content != nil {
			for _, p := range c.Content.Parts {
				text.WriteString(p.Text)
			}
		}
		if c.FinishReason != "" {
			finish = c.FinishReason
		}
	}

	if events < 2 {
		t.Errorf("got %d events; a stream that arrives in one piece is not streaming", events)
	}
	if strings.TrimSpace(text.String()) == "" {
		t.Error("the stream carried no text")
	}
	if finish != genai.FinishReasonStop {
		t.Errorf("finishReason = %q, want STOP", finish)
	}
	t.Logf("%d events, %d bytes (content not asserted)", events, text.Len())
}

// TestGenerationNeverUsesApplicationDefaultCredentials is the regression test
// for the leak described above.
//
// It asserts the endpoint saw the injected token. If the SDK had fallen back
// to ADC, a real `ya29.` access token would have arrived instead — at a local
// address, from a developer's own Google account.
func TestGenerationNeverUsesApplicationDefaultCredentials(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvLocalAI)

	seen := make(chan string, 1)
	// A proxy in front of the real endpoint, so the assertion is on what the
	// SDK actually put on the wire rather than on how it was configured.
	proxy := newRecordingProxy(t, addr, seen)

	var cl *genai.Client
	var err error
	WithoutADC(t, func() {
		cl, err = genai.NewClient(context.Background(), &genai.ClientConfig{
			Backend:  genai.BackendVertexAI,
			Project:  h.Project(),
			Location: "us-central1",
			Credentials: auth.NewCredentials(&auth.CredentialsOptions{
				TokenProvider: instanceTokenProvider{},
			}),
			HTTPOptions: genai.HTTPOptions{BaseURL: proxy},
		})
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if _, err := cl.Models.GenerateContent(ctx, localModel, genai.Text("hello"), nil); err != nil {
		t.Fatalf("GenerateContent: %v", err)
	}

	select {
	case got := <-seen:
		want, err := theInstanceToken(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// Neither value is printed: one of them may be a real credential.
		if got != "Bearer "+want {
			t.Fatal("the Authorization header was not the injected token: the SDK used other credentials")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no request reached the proxy")
	}
}

// TestGenerationWithTheExportedCredentials is a user's client as
// docs/generation.md writes it: no credentials given, so the SDK finds the
// file GOOGLE_APPLICATION_CREDENTIALS names, which `cloudburrow env`
// exports, and exchanges it at the instance's own token endpoint (#3413).
func TestGenerationWithTheExportedCredentials(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvLocalAI)
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", credentialsFixture(t))
	var cl *genai.Client
	var err error
	WithoutADC(t, func() {
		cl, err = genai.NewClient(h.Context(), &genai.ClientConfig{
			Backend: genai.BackendVertexAI, Project: h.Project(), Location: "us-central1",
			HTTPOptions: genai.HTTPOptions{BaseURL: "http://" + addr},
		})
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if resp, err := cl.Models.GenerateContent(ctx, localModel, genai.Text("hello"), nil); err != nil || len(resp.Candidates) == 0 {
		t.Fatalf("GenerateContent with the exported credentials: %v", err)
	}
}

// newRecordingProxy forwards to target and reports the Authorization header of
// the first request it sees.
func newRecordingProxy(t *testing.T, target string, seen chan<- string) string {
	t.Helper()
	director := func(r *httputil.ProxyRequest) {
		r.SetURL(&url.URL{Scheme: "http", Host: target})
	}
	var once sync.Once
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { seen <- r.Header.Get("Authorization") })
		(&httputil.ReverseProxy{Rewrite: director}).ServeHTTP(w, r)
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}
