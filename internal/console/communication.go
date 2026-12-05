package console

// The Communication page (#2480), Google's user preferences page of that
// name (console.cloud.google.com/user-preferences/communication): "Go to
// the Communication page", and "In the row for Cloud SQL, Maintenance
// window, select the radio button under Email to turn it ON"; "Each user
// that needs to receive notifications must opt in separately"
// (sql/docs/postgres/set-maintenance-window, read 2026-12-03). "These
// preferences apply only to your user account for individual projects",
// "By default, any changes you make apply only to the current project",
// and "Changes to notifications are automatically saved"
// (resource-manager/docs/managing-notifications, read 2026-12-03).
//
// CloudBurrow signs no one in, so the page's user is the email address the
// page is given; its notifications go to the local mail sink (the Mail
// page) only.

import (
	"encoding/json"
	"net/http"
	"strings"
)

// CommunicationSource keeps the users opted in to each project's
// notifications: Cloud SQL's maintenance window notifications.
type CommunicationSource interface {
	// MaintenanceNotificationEmails is project's opted-in users.
	MaintenanceNotificationEmails(project string) []string
	// SetMaintenanceNotification opts email in or out on project and
	// returns its opted-in users.
	SetMaintenanceNotification(project, email string, enabled bool) ([]string, error)
}

// SetCommunication attaches the Communication page's preferences.
func (s *Server) SetCommunication(c CommunicationSource) { s.communication = c }

// communicationRow is one notification the page lists.
type communicationRow struct {
	ID          string `json:"id"`
	Product     string `json:"product"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Email       bool   `json:"email"`
}

func (s *Server) communicationWired(w http.ResponseWriter) bool {
	if s.communication == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Cloud SQL is not served on this instance, so it has no notifications to choose"})
		return false
	}
	return true
}

// validEmail is a plain address the control endpoint takes.
func validEmail(e string) bool {
	at := strings.Index(e, "@")
	return at > 0 && at < len(e)-1 && !strings.ContainsAny(e, " \t\r\n<>,;\"")
}

// communicationRows is the page's rows for email on project.
func (s *Server) communicationRows(project, email string) []communicationRow {
	on := false
	for _, e := range s.communication.MaintenanceNotificationEmails(project) {
		if strings.EqualFold(e, email) {
			on = true
		}
	}
	return []communicationRow{{ID: "cloudsql-maintenance-window", Product: "Cloud SQL", Name: "Maintenance window",
		Description: "Upcoming, started, completed and canceled maintenance of the project's Cloud SQL instances that have a maintenance window. Not for read replicas.",
		Email:       on}}
}

// handleCommunication is GET /api/communication?project=&email=: the
// notifications and whether email gets each on project.
func (s *Server) handleCommunication(w http.ResponseWriter, r *http.Request) {
	if !s.communicationWired(w) {
		return
	}
	project, email := r.URL.Query().Get("project"), strings.TrimSpace(r.URL.Query().Get("email"))
	if project == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "choose a project"})
		return
	}
	if email != "" && !validEmail(email) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "enter an email address, such as you@example.com"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"project": project, "email": email, "notifications": s.communicationRows(project, email)})
}

// handleCommunicationSet is POST /api/communication with {"project",
// "email", "id", "email_enabled"}: one notification's email turned on or
// off, saved at once.
func (s *Server) handleCommunicationSet(w http.ResponseWriter, r *http.Request) {
	if !s.communicationWired(w) {
		return
	}
	var body struct {
		Project string `json:"project"`
		Email   string `json:"email"`
		ID      string `json:"id"`
		Enabled *bool  `json:"enabled"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	body.Email = strings.TrimSpace(body.Email)
	switch {
	case body.Project == "":
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "choose a project"})
		return
	case !validEmail(body.Email):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "enter an email address, such as you@example.com"})
		return
	case body.ID != "cloudsql-maintenance-window":
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such notification: " + body.ID})
		return
	case body.Enabled == nil:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "say whether email is on or off (enabled)"})
		return
	}
	if _, err := s.communication.SetMaintenanceNotification(body.Project, body.Email, *body.Enabled); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"project": body.Project, "email": body.Email, "notifications": s.communicationRows(body.Project, body.Email)})
}
