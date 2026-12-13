package console

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/mailsink"
)

// TestMailPageAttachments (#2771): a message's attached files are listed
// with the path that downloads each, byte for byte.
func TestMailPageAttachments(t *testing.T) {
	c := New("127.0.0.1:0", nil)
	srv := httptest.NewServer(c.Handler())
	t.Cleanup(srv.Close)
	sink := mailsink.New()
	if err := sink.Listen("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sink.Close() })
	c.SetMail(sink)
	pdf := []byte("%PDF-1.4\n%report\n")
	if err := sink.SendWithAttachment(context.Background(), "observability", "r@cloudburrow.localhost", []string{"ops@example.com"}, "Report", "Attached.",
		mailsink.Attachment{Name: "report.pdf", ContentType: "application/pdf", Data: pdf}); err != nil {
		t.Fatal(err)
	}
	id := sink.Messages()[0].ID
	resp, err := http.Get(srv.URL + "/api/mail/" + id)
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Attachments []struct {
			Name, ContentType, Href string
			Size                    int
		} `json:"attachments"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&m)
	resp.Body.Close()
	if len(m.Attachments) != 1 || m.Attachments[0].Name != "report.pdf" || m.Attachments[0].Size != len(pdf) || m.Attachments[0].Href == "" {
		t.Fatalf("attachments = %+v", m.Attachments)
	}
	resp, err = http.Get(srv.URL + m.Attachments[0].Href)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != string(pdf) || resp.Header.Get("Content-Type") != "application/pdf" ||
		resp.Header.Get("Content-Disposition") != `attachment; filename="report.pdf"` {
		t.Errorf("download = %d %q %v", resp.StatusCode, b, resp.Header)
	}
	if resp, _ := http.Get(srv.URL + "/api/mail/" + id + "/attachments/1"); resp.StatusCode != http.StatusNotFound {
		t.Errorf("a missing attachment = %d", resp.StatusCode)
	}
}
