package vertexai

// Google Cloud Pipeline Components' VertexNotificationEmailOp (#2362,
// round 3): GCPC's own executor only raises "The notification email
// component is supported only on Vertex Pipelines."; on Agent Platform
// Pipelines the service sends the email. Here it goes to the instance's
// local mail sink (internal/mailsink, the console's Mail page), never off
// the machine.
//
// Documented ("Configure email notifications",
// https://docs.cloud.google.com/vertex-ai/docs/pipelines/email-notifications,
// read 2026-12-02): the task is a dsl.ExitHandler's exit task, given the
// exit handler's PipelineTaskFinalStatus; recipients are "up to three email
// addresses"; the email is from "Google Notifications
// <notify-noreply@google.com>", its subject `Vertex Pipelines job
// "PIPELINE_NAME" task "TASK_NAME"`, and it says the task "ended with the
// following state: {status}" (SUCCEEDED, FAILED or CANCELLED), then the
// Project, Pipeline name, Pipeline job ID and Start time, and "To view this
// pipeline job in Cloud Console, use the following link: {console_link}".
//
// UNVERIFIED (Google does not document them; re-read 2026-12-02 on that
// page): the error a fourth recipient gets (here the task fails naming the
// limit); which task TASK_NAME names (here the exit handler's, as the
// final status names it); the start time's format (RFC 3339, UTC); the
// blank lines between the parts. The link is this instance's console page
// of the run.

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// SetConsoleBase sets the web console's origin, which a pipeline's
// notification email links into.
func (s *Server) SetConsoleBase(base string) {
	s.mu.Lock()
	s.consoleBase = strings.TrimSuffix(base, "/")
	s.mu.Unlock()
}

// pipelineNotificationSender is the documented From of the email's
// address (the sink takes a bare address, so without "Google
// Notifications"); the sink never relays it.
const pipelineNotificationSender = "notify-noreply@google.com"

// maxNotificationRecipients is the documented limit.
const maxNotificationRecipients = 3

func (g *gcpcRun) notificationEmail(ctx context.Context) error {
	var to []string
	if v := g.ins.params["recipients"]; v != nil {
		for _, e := range v.GetListValue().GetValues() {
			to = append(to, e.GetStringValue())
		}
	}
	if len(to) == 0 {
		return fmt.Errorf("VertexNotificationEmailOp's recipients are empty: give up to %d email addresses", maxNotificationRecipients)
	}
	if len(to) > maxNotificationRecipients {
		return fmt.Errorf("VertexNotificationEmailOp's recipients are %d email addresses: a notification is sent to up to %d", len(to), maxNotificationRecipients)
	}
	if err := checkEmails("recipients", to); err != nil {
		return err
	}
	st := g.ins.params["pipeline_task_final_status"].GetStructValue().GetFields()
	state := st["state"].GetStringValue()
	task := st["pipelineTaskName"].GetStringValue()
	pipeline := g.r.k.PipelineInfo.Name
	subject := "Vertex Pipelines job \"" + pipeline + "\" task \"" + task + "\""
	_, location, _ := parseParent("parent", g.r.parent)
	link := "/agent-platform/pipelines/" + url.PathEscape(g.r.jobID) + "?project=" + url.QueryEscape(g.r.project) + "&region=" + url.QueryEscape(location)
	g.r.s.mu.RLock()
	base := g.r.s.consoleBase
	g.r.s.mu.RUnlock()
	if base != "" {
		link = base + link
	}
	body := strings.Join([]string{
		"Hello Agent Platform Customer,",
		"",
		"Vertex Pipelines job \"" + pipeline + "\" task \"" + task + "\" ended with the following state: " + state + ".",
		"",
		"Additional details:",
		"- Project: " + g.r.project,
		"- Pipeline name: " + pipeline,
		"- Pipeline job ID: " + g.r.jobID,
		"- Start time: " + g.r.started.UTC().Format(time.RFC3339),
		"",
		"To view this pipeline job in Cloud Console, use the following link: " + link,
		"",
		"Sincerely,",
		"The Google Cloud AI Team",
	}, "\n")
	n := g.r.s.notifier()
	if n == nil {
		return fmt.Errorf("VertexNotificationEmailOp sends its email to this instance's mail sink, which is not running")
	}
	n.SendEmail(ctx, g.r.project, "pipelines", pipelineNotificationSender, to, subject, body)
	return nil
}
