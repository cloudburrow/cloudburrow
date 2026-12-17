//go:build compat

package compat

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	dlp "cloud.google.com/go/dlp/apiv2"
	pb "cloud.google.com/go/dlp/apiv2/dlppb"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// dlpClients are the official dlp/apiv2 clients over gRPC and JSON on the
// Resource Manager port (#2571).
func dlpClients(t *testing.T, h *Harness) map[string]*dlp.Client {
	t.Helper()
	ep := h.Endpoint(EnvResourceManager)
	g, err := dlp.NewClient(h.Context(), rmOptionsAt(ep)...)
	if err != nil {
		t.Fatal(err)
	}
	r, err := dlp.NewRESTClient(h.Context(), option.WithEndpoint("http://"+ep), option.WithoutAuthentication(), option.WithHTTPClient(&http.Client{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close(); _ = r.Close() })
	return map[string]*dlp.Client{"grpc": g, "rest": r}
}

func dlpReplaceWithInfoType() *pb.PrimitiveTransformation {
	return &pb.PrimitiveTransformation{Transformation: &pb.PrimitiveTransformation_ReplaceWithInfoTypeConfig{ReplaceWithInfoTypeConfig: &pb.ReplaceWithInfoTypeConfig{}}}
}

// covers: google.privacy.dlp.v2.DlpService/CreateDeidentifyTemplate, google.privacy.dlp.v2.DlpService/GetDeidentifyTemplate, google.privacy.dlp.v2.DlpService/ListDeidentifyTemplates, google.privacy.dlp.v2.DlpService/UpdateDeidentifyTemplate, google.privacy.dlp.v2.DlpService/DeleteDeidentifyTemplate, google.privacy.dlp.v2.DlpService/CreateInspectTemplate, google.privacy.dlp.v2.DlpService/GetInspectTemplate, google.privacy.dlp.v2.DlpService/ListInspectTemplates, google.privacy.dlp.v2.DlpService/UpdateInspectTemplate, google.privacy.dlp.v2.DlpService/DeleteInspectTemplate
//
// TestDLPTemplates (#2571), with cloud.google.com/go/dlp over gRPC and
// JSON: de-identification and inspection templates created (with and
// without an ID, at projects/P and at projects/P/locations/global, which
// name the same template), read, listed in order and by page, updated by
// mask and deleted; a duplicate, a bad ID, an unknown infoType and an
// undetected built-in one refused.
func TestDLPTemplates(t *testing.T) {
	h := New(t)
	for transport, c := range dlpClients(t, h) {
		t.Run(transport, func(t *testing.T) {
			ctx := h.Context()
			parent := fmt.Sprintf("projects/dlp-tpl-%s-%d", transport, time.Now().UnixNano()%1e6)
			cfg := &pb.DeidentifyConfig{Transformation: &pb.DeidentifyConfig_InfoTypeTransformations{InfoTypeTransformations: &pb.InfoTypeTransformations{
				Transformations: []*pb.InfoTypeTransformations_InfoTypeTransformation{{PrimitiveTransformation: dlpReplaceWithInfoType()}}}}}
			d, err := c.CreateDeidentifyTemplate(ctx, &pb.CreateDeidentifyTemplateRequest{Parent: parent + "/locations/global", TemplateId: "masker",
				DeidentifyTemplate: &pb.DeidentifyTemplate{DisplayName: "B masker", Description: "first", DeidentifyConfig: cfg}})
			if err != nil {
				t.Fatal(err)
			}
			if d.GetName() != parent+"/locations/global/deidentifyTemplates/masker" || d.GetCreateTime() == nil {
				t.Fatalf("created %v", d)
			}
			if _, err := c.CreateDeidentifyTemplate(ctx, &pb.CreateDeidentifyTemplateRequest{Parent: parent, TemplateId: "masker",
				DeidentifyTemplate: &pb.DeidentifyTemplate{DeidentifyConfig: cfg}}); quotaCode(err) != codes.AlreadyExists {
				t.Fatalf("the same ID at projects/P = %v, want ALREADY_EXISTS", err)
			}
			gen, err := c.CreateDeidentifyTemplate(ctx, &pb.CreateDeidentifyTemplateRequest{Parent: parent,
				DeidentifyTemplate: &pb.DeidentifyTemplate{DisplayName: "A generated", DeidentifyConfig: cfg}})
			if err != nil || !strings.HasPrefix(gen.GetName(), parent+"/deidentifyTemplates/") {
				t.Fatalf("generated ID: %v, %v", gen, err)
			}
			if _, err := c.CreateDeidentifyTemplate(ctx, &pb.CreateDeidentifyTemplateRequest{Parent: parent, TemplateId: "no spaces",
				DeidentifyTemplate: &pb.DeidentifyTemplate{DeidentifyConfig: cfg}}); quotaCode(err) != codes.InvalidArgument {
				t.Fatalf("bad ID = %v", err)
			}
			got, err := c.GetDeidentifyTemplate(ctx, &pb.GetDeidentifyTemplateRequest{Name: parent + "/deidentifyTemplates/masker"})
			if err != nil || got.GetDescription() != "first" || got.GetDeidentifyConfig().GetInfoTypeTransformations() == nil {
				t.Fatalf("get = %v, %v", got, err)
			}
			var order []string
			it := c.ListDeidentifyTemplates(ctx, &pb.ListDeidentifyTemplatesRequest{Parent: parent, OrderBy: "display_name desc", PageSize: 1})
			for {
				tpl, err := it.Next()
				if err == iterator.Done {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				order = append(order, tpl.GetDisplayName())
			}
			if strings.Join(order, ",") != "B masker,A generated" {
				t.Fatalf("listed %v", order)
			}
			up, err := c.UpdateDeidentifyTemplate(ctx, &pb.UpdateDeidentifyTemplateRequest{Name: d.GetName(),
				DeidentifyTemplate: &pb.DeidentifyTemplate{Description: "second"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
			if err != nil || up.GetDescription() != "second" || up.GetDisplayName() != "B masker" {
				t.Fatalf("update = %v, %v", up, err)
			}
			if err := c.DeleteDeidentifyTemplate(ctx, &pb.DeleteDeidentifyTemplateRequest{Name: d.GetName()}); err != nil {
				t.Fatal(err)
			}
			if _, err := c.GetDeidentifyTemplate(ctx, &pb.GetDeidentifyTemplateRequest{Name: d.GetName()}); quotaCode(err) != codes.NotFound {
				t.Fatalf("get after delete = %v", err)
			}

			icfg := &pb.InspectConfig{InfoTypes: []*pb.InfoType{{Name: "EMAIL_ADDRESS"}}, MinLikelihood: pb.Likelihood_LIKELY}
			if _, err := c.CreateInspectTemplate(ctx, &pb.CreateInspectTemplateRequest{Parent: parent, InspectTemplate: &pb.InspectTemplate{
				InspectConfig: &pb.InspectConfig{InfoTypes: []*pb.InfoType{{Name: "NOT_AN_INFOTYPE"}}}}}); quotaCode(err) != codes.InvalidArgument {
				t.Fatalf("unknown infoType = %v", err)
			}
			if _, err := c.CreateInspectTemplate(ctx, &pb.CreateInspectTemplateRequest{Parent: parent, InspectTemplate: &pb.InspectTemplate{
				InspectConfig: &pb.InspectConfig{InfoTypes: []*pb.InfoType{{Name: "PERSON_NAME"}}}}}); quotaCode(err) != codes.Unimplemented {
				t.Fatalf("undetected built-in infoType = %v, want UNIMPLEMENTED", err)
			}
			in, err := c.CreateInspectTemplate(ctx, &pb.CreateInspectTemplateRequest{Parent: parent, TemplateId: "emails",
				InspectTemplate: &pb.InspectTemplate{DisplayName: "Emails", InspectConfig: icfg}})
			if err != nil || in.GetName() != parent+"/inspectTemplates/emails" {
				t.Fatalf("inspect template = %v, %v", in, err)
			}
			ig, err := c.GetInspectTemplate(ctx, &pb.GetInspectTemplateRequest{Name: parent + "/locations/global/inspectTemplates/emails"})
			if err != nil || ig.GetInspectConfig().GetMinLikelihood() != pb.Likelihood_LIKELY {
				t.Fatalf("get inspect template = %v, %v", ig, err)
			}
			n := 0
			iit := c.ListInspectTemplates(ctx, &pb.ListInspectTemplatesRequest{Parent: parent})
			for {
				_, err := iit.Next()
				if err == iterator.Done {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				n++
			}
			if n != 1 {
				t.Fatalf("%d inspect templates listed", n)
			}
			iu, err := c.UpdateInspectTemplate(ctx, &pb.UpdateInspectTemplateRequest{Name: in.GetName(), InspectTemplate: &pb.InspectTemplate{DisplayName: "Mail"},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"display_name"}}})
			if err != nil || iu.GetDisplayName() != "Mail" || len(iu.GetInspectConfig().GetInfoTypes()) != 1 {
				t.Fatalf("update inspect template = %v, %v", iu, err)
			}
			if err := c.DeleteInspectTemplate(ctx, &pb.DeleteInspectTemplateRequest{Name: in.GetName()}); err != nil {
				t.Fatal(err)
			}
			_ = c.DeleteDeidentifyTemplate(ctx, &pb.DeleteDeidentifyTemplateRequest{Name: gen.GetName()})
		})
	}
}

// covers: google.privacy.dlp.v2.DlpService/InspectContent, google.privacy.dlp.v2.DlpService/DeidentifyContent, google.privacy.dlp.v2.DlpService/ReidentifyContent, google.privacy.dlp.v2.DlpService/ListInfoTypes
//
// TestDLPContent (#2571), with cloud.google.com/go/dlp over gRPC and JSON:
// text inspected for built-in and custom infoTypes, with quotes and byte
// ranges; a table de-identified with record transformations (a crypto
// hash, masking, bucketing, a suppression) and with templates; text
// de-identified with a deterministic, surrogate-tagged encryption and
// format-preserving encryption, and re-identified back; the detected
// infoTypes listed; image redaction 501.
func TestDLPContent(t *testing.T) {
	h := New(t)
	for transport, c := range dlpClients(t, h) {
		t.Run(transport, func(t *testing.T) {
			ctx := h.Context()
			parent := fmt.Sprintf("projects/dlp-content-%s-%d", transport, time.Now().UnixNano()%1e6)
			text := "Write to jo@example.com, card 4111-1111-1111-1111, badge E-1234."
			r, err := c.InspectContent(ctx, &pb.InspectContentRequest{Parent: parent, Item: &pb.ContentItem{DataItem: &pb.ContentItem_Value{Value: text}},
				InspectConfig: &pb.InspectConfig{IncludeQuote: true, InfoTypes: []*pb.InfoType{{Name: "EMAIL_ADDRESS"}, {Name: "CREDIT_CARD_NUMBER"}},
					CustomInfoTypes: []*pb.CustomInfoType{{InfoType: &pb.InfoType{Name: "BADGE"},
						Type: &pb.CustomInfoType_Regex_{Regex: &pb.CustomInfoType_Regex{Pattern: `E-\d{4}`}}}}}})
			if err != nil {
				t.Fatal(err)
			}
			var found []string
			for _, f := range r.GetResult().GetFindings() {
				found = append(found, f.GetInfoType().GetName()+"="+f.GetQuote())
			}
			if got := strings.Join(found, ","); got != "EMAIL_ADDRESS=jo@example.com,CREDIT_CARD_NUMBER=4111-1111-1111-1111,BADGE=E-1234" {
				t.Fatalf("findings %s", got)
			}
			if br := r.GetResult().GetFindings()[0].GetLocation().GetByteRange(); br.GetStart() != 9 || br.GetEnd() != 23 {
				t.Errorf("byte range %v", br)
			}

			// Record transformations on a table, from a template.
			key := &pb.CryptoKey{Source: &pb.CryptoKey_Unwrapped{Unwrapped: &pb.UnwrappedCryptoKey{Key: []byte("0123456789abcdef0123456789abcdef")}}}
			rec := &pb.DeidentifyConfig{Transformation: &pb.DeidentifyConfig_RecordTransformations{RecordTransformations: &pb.RecordTransformations{
				FieldTransformations: []*pb.FieldTransformation{
					{Fields: []*pb.FieldId{{Name: "name"}}, Transformation: &pb.FieldTransformation_PrimitiveTransformation{PrimitiveTransformation: &pb.PrimitiveTransformation{
						Transformation: &pb.PrimitiveTransformation_CryptoHashConfig{CryptoHashConfig: &pb.CryptoHashConfig{CryptoKey: key}}}}},
					{Fields: []*pb.FieldId{{Name: "card"}}, Transformation: &pb.FieldTransformation_PrimitiveTransformation{PrimitiveTransformation: &pb.PrimitiveTransformation{
						Transformation: &pb.PrimitiveTransformation_CharacterMaskConfig{CharacterMaskConfig: &pb.CharacterMaskConfig{NumberToMask: -4,
							CharactersToIgnore: []*pb.CharsToIgnore{{Characters: &pb.CharsToIgnore_CharactersToSkip{CharactersToSkip: "-"}}}}}}}},
					{Fields: []*pb.FieldId{{Name: "age"}}, Transformation: &pb.FieldTransformation_PrimitiveTransformation{PrimitiveTransformation: &pb.PrimitiveTransformation{
						Transformation: &pb.PrimitiveTransformation_FixedSizeBucketingConfig{FixedSizeBucketingConfig: &pb.FixedSizeBucketingConfig{
							LowerBound: &pb.Value{Type: &pb.Value_IntegerValue{IntegerValue: 10}}, UpperBound: &pb.Value{Type: &pb.Value_IntegerValue{IntegerValue: 89}}, BucketSize: 10}}}}},
					{Fields: []*pb.FieldId{{Name: "notes"}}, Transformation: &pb.FieldTransformation_InfoTypeTransformations{InfoTypeTransformations: &pb.InfoTypeTransformations{
						Transformations: []*pb.InfoTypeTransformations_InfoTypeTransformation{{PrimitiveTransformation: dlpReplaceWithInfoType()}}}}},
				},
				RecordSuppressions: []*pb.RecordSuppression{{Condition: &pb.RecordCondition{Expressions: &pb.RecordCondition_Expressions{
					Type: &pb.RecordCondition_Expressions_Conditions{Conditions: &pb.RecordCondition_Conditions{Conditions: []*pb.RecordCondition_Condition{
						{Field: &pb.FieldId{Name: "age"}, Operator: pb.RelationalOperator_LESS_THAN, Value: &pb.Value{Type: &pb.Value_IntegerValue{IntegerValue: 18}}}}}}}}}},
			}}}
			tpl, err := c.CreateDeidentifyTemplate(ctx, &pb.CreateDeidentifyTemplateRequest{Parent: parent, TemplateId: "records",
				DeidentifyTemplate: &pb.DeidentifyTemplate{DeidentifyConfig: rec}})
			if err != nil {
				t.Fatal(err)
			}
			itpl, err := c.CreateInspectTemplate(ctx, &pb.CreateInspectTemplateRequest{Parent: parent, TemplateId: "emails",
				InspectTemplate: &pb.InspectTemplate{InspectConfig: &pb.InspectConfig{InfoTypes: []*pb.InfoType{{Name: "EMAIL_ADDRESS"}}}}})
			if err != nil {
				t.Fatal(err)
			}
			s := func(v string) *pb.Value { return &pb.Value{Type: &pb.Value_StringValue{StringValue: v}} }
			n := func(v int64) *pb.Value { return &pb.Value{Type: &pb.Value_IntegerValue{IntegerValue: v}} }
			table := &pb.Table{Headers: []*pb.FieldId{{Name: "name"}, {Name: "card"}, {Name: "age"}, {Name: "notes"}}, Rows: []*pb.Table_Row{
				{Values: []*pb.Value{s("Ann"), s("4111-1111-1111-1111"), n(34), s("mail ann@example.com")}},
				{Values: []*pb.Value{s("Kid"), s("5555-5555-5555-4444"), n(9), s("")}},
			}}
			dr, err := c.DeidentifyContent(ctx, &pb.DeidentifyContentRequest{Parent: parent, DeidentifyTemplateName: tpl.GetName(),
				InspectTemplateName: itpl.GetName(), Item: &pb.ContentItem{DataItem: &pb.ContentItem_Table{Table: table}}})
			if err != nil {
				t.Fatal(err)
			}
			rows := dr.GetItem().GetTable().GetRows()
			if len(rows) != 1 {
				t.Fatalf("rows %v: the row under 18 was not suppressed", rows)
			}
			v := rows[0].GetValues()
			if h := v[0].GetStringValue(); len(h) != 44 || h == "Ann" {
				t.Errorf("hashed name %q", h)
			}
			if v[1].GetStringValue() != "****-****-****-1111" || v[2].GetStringValue() != "30-40" || v[3].GetStringValue() != "mail [EMAIL_ADDRESS]" {
				t.Errorf("row %v", v)
			}
			if len(dr.GetOverview().GetTransformationSummaries()) == 0 {
				t.Errorf("no transformation summaries")
			}

			// Reversible pseudonymization: de-identified, then re-identified.
			det := &pb.PrimitiveTransformation{Transformation: &pb.PrimitiveTransformation_CryptoDeterministicConfig{CryptoDeterministicConfig: &pb.CryptoDeterministicConfig{
				CryptoKey: key, SurrogateInfoType: &pb.InfoType{Name: "MAIL_TOKEN"}}}}
			fpe := &pb.PrimitiveTransformation{Transformation: &pb.PrimitiveTransformation_CryptoReplaceFfxFpeConfig{CryptoReplaceFfxFpeConfig: &pb.CryptoReplaceFfxFpeConfig{
				CryptoKey: &pb.CryptoKey{Source: &pb.CryptoKey_Unwrapped{Unwrapped: &pb.UnwrappedCryptoKey{Key: []byte("0123456789abcdef")}}},
				Alphabet:  &pb.CryptoReplaceFfxFpeConfig_CommonAlphabet{CommonAlphabet: pb.CryptoReplaceFfxFpeConfig_NUMERIC}, SurrogateInfoType: &pb.InfoType{Name: "SSN_TOKEN"}}}}
			rev := &pb.DeidentifyConfig{Transformation: &pb.DeidentifyConfig_InfoTypeTransformations{InfoTypeTransformations: &pb.InfoTypeTransformations{
				Transformations: []*pb.InfoTypeTransformations_InfoTypeTransformation{
					{InfoTypes: []*pb.InfoType{{Name: "EMAIL_ADDRESS"}, {Name: "MAIL_TOKEN"}}, PrimitiveTransformation: det},
					{InfoTypes: []*pb.InfoType{{Name: "US_SOCIAL_SECURITY_NUMBER"}, {Name: "SSN_TOKEN"}}, PrimitiveTransformation: fpe}}}}}
			plain := "jo@example.com has SSN 222222222"
			de, err := c.DeidentifyContent(ctx, &pb.DeidentifyContentRequest{Parent: parent, DeidentifyConfig: rev,
				InspectConfig: &pb.InspectConfig{InfoTypes: []*pb.InfoType{{Name: "EMAIL_ADDRESS"}, {Name: "US_SOCIAL_SECURITY_NUMBER"}}},
				Item:          &pb.ContentItem{DataItem: &pb.ContentItem_Value{Value: plain}}})
			if err != nil {
				t.Fatal(err)
			}
			masked := de.GetItem().GetValue()
			if !strings.HasPrefix(masked, "MAIL_TOKEN(") || !strings.Contains(masked, " has SSN SSN_TOKEN(9):") || strings.Contains(masked, "jo@") {
				t.Fatalf("de-identified %q", masked)
			}
			re, err := c.ReidentifyContent(ctx, &pb.ReidentifyContentRequest{Parent: parent, ReidentifyConfig: rev,
				InspectConfig: &pb.InspectConfig{CustomInfoTypes: []*pb.CustomInfoType{
					{InfoType: &pb.InfoType{Name: "MAIL_TOKEN"}, Type: &pb.CustomInfoType_SurrogateType_{SurrogateType: &pb.CustomInfoType_SurrogateType{}}},
					{InfoType: &pb.InfoType{Name: "SSN_TOKEN"}, Type: &pb.CustomInfoType_SurrogateType_{SurrogateType: &pb.CustomInfoType_SurrogateType{}}}}},
				Item: &pb.ContentItem{DataItem: &pb.ContentItem_Value{Value: masked}}})
			if err != nil {
				t.Fatal(err)
			}
			if re.GetItem().GetValue() != plain {
				t.Fatalf("re-identified %q, want %q", re.GetItem().GetValue(), plain)
			}

			l, err := c.ListInfoTypes(ctx, &pb.ListInfoTypesRequest{Parent: "locations/global"})
			if err != nil {
				t.Fatal(err)
			}
			names := map[string]bool{}
			for _, d := range l.GetInfoTypes() {
				names[d.GetName()] = true
			}
			if !names["EMAIL_ADDRESS"] || !names["CREDIT_CARD_NUMBER"] || !names["US_SOCIAL_SECURITY_NUMBER"] {
				t.Errorf("ListInfoTypes = %v", names)
			}
			if _, err := c.RedactImage(ctx, &pb.RedactImageRequest{Parent: parent, ByteItem: &pb.ByteContentItem{Type: pb.ByteContentItem_IMAGE_PNG, Data: []byte{0}}}); quotaCode(err) != codes.Unimplemented {
				t.Errorf("RedactImage = %v, want UNIMPLEMENTED", err)
			}
		})
	}
}
