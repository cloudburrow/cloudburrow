package mailsink

import (
	"bytes"
	"context"
	"testing"
)

// TestSinkKeepsAttachments (#2771): SendWithAttachment sends multipart/mixed
// with the text first, and the sink keeps the text and the attached file,
// byte for byte.
func TestSinkKeepsAttachments(t *testing.T) {
	s := New()
	if err := s.Listen("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	data := bytes.Repeat([]byte{0x89, 'P', 'N', 'G', 0, 1, 2, 255}, 100)
	if err := s.SendWithAttachment(context.Background(), "observability", "reports-noreply@cloudburrow.localhost", []string{"a@example.com", "b@example.com"},
		"Weekly report", "Your report is attached.\nLine two.", Attachment{Name: "weekly.png", ContentType: "image/png", Data: data}); err != nil {
		t.Fatal(err)
	}
	msgs := s.Messages()
	if len(msgs) != 1 {
		t.Fatalf("messages = %d", len(msgs))
	}
	m := msgs[0]
	if m.Source != "observability" || m.Subject != "Weekly report" || len(m.To) != 2 || m.Text != "Your report is attached.\nLine two." {
		t.Errorf("message = %s %q %v %q", m.Source, m.Subject, m.To, m.Text)
	}
	if len(m.Attachments) != 1 || m.Attachments[0].Name != "weekly.png" || m.Attachments[0].ContentType != "image/png" ||
		m.Attachments[0].Size != len(data) || !bytes.Equal(m.Attachments[0].Data, data) {
		t.Errorf("attachments = %d", len(m.Attachments))
	}
	if err := s.Send(context.Background(), "x", "a@b.c", []string{"c@example.com"}, "plain", "t"); err != nil {
		t.Fatal(err)
	}
	if got := s.Messages()[0]; got.Attachments != nil {
		t.Errorf("a plain message has attachments %+v", got.Attachments)
	}
}
