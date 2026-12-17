package iameval

// DLP is Sensitive Data Protection's DLP API v2 table (#2571). Each
// method's permission is the one its REST reference names
// (https://docs.cloud.google.com/sensitive-data-protection/docs/reference/rest/v2,
// re-read 2026-12-16): the content methods (inspect, deidentify, reidentify)
// serviceusage.services.use on the parent; the templates
// dlp.inspectTemplates.VERB and dlp.deidentifyTemplates.VERB on the
// parent (create, list) or the template. infoTypes.list names no
// permission. Google's wording of a denial is UNVERIFIED: its generic
// "The caller does not have permission".
var DLP = &Service{
	Name: "dlp.googleapis.com",
	Types: map[string]string{"deidentifyTemplates": "dlp.googleapis.com/DeidentifyTemplate",
		"inspectTemplates": "dlp.googleapis.com/InspectTemplate"},
	Methods: methodRows("/google.privacy.dlp.v2.DlpService/", map[string]Method{
		"InspectContent":           {Permission: "serviceusage.services.use", Field: "parent"},
		"DeidentifyContent":        {Permission: "serviceusage.services.use", Field: "parent"},
		"ReidentifyContent":        {Permission: "serviceusage.services.use", Field: "parent"},
		"CreateDeidentifyTemplate": {Permission: "dlp.deidentifyTemplates.create", Field: "parent"},
		"GetDeidentifyTemplate":    {Permission: "dlp.deidentifyTemplates.get", Field: "name"},
		"ListDeidentifyTemplates":  {Permission: "dlp.deidentifyTemplates.list", Field: "parent"},
		"UpdateDeidentifyTemplate": {Permission: "dlp.deidentifyTemplates.update", Field: "name"},
		"DeleteDeidentifyTemplate": {Permission: "dlp.deidentifyTemplates.delete", Field: "name"},
		"CreateInspectTemplate":    {Permission: "dlp.inspectTemplates.create", Field: "parent"},
		"GetInspectTemplate":       {Permission: "dlp.inspectTemplates.get", Field: "name"},
		"ListInspectTemplates":     {Permission: "dlp.inspectTemplates.list", Field: "parent"},
		"UpdateInspectTemplate":    {Permission: "dlp.inspectTemplates.update", Field: "name"},
		"DeleteInspectTemplate":    {Permission: "dlp.inspectTemplates.delete", Field: "name"},
	}),
	Deny: func(permission, resource string) error {
		return grpcDenied("The caller does not have permission", permission, resource, true)
	},
}

func init() {
	Services["google.privacy.dlp.v2.DlpService"] = DLP
}
