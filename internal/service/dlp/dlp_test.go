package dlp

import (
	"context"
	"crypto/aes"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	pb "cloud.google.com/go/dlp/apiv2/dlppb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/store"
)

func newTestServer() *Server {
	s := NewServer(store.NewMemory())
	t0 := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	n := 0
	s.now = func() time.Time { n++; return t0.Add(time.Duration(n) * time.Second) }
	return s
}

func code(err error) codes.Code { return status.Code(err) }

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// NIST SP 800-38G's FF1 samples 1 to 3 (AES-128).
func TestFF1NISTSamples(t *testing.T) {
	t.Parallel()
	key := unhex(t, "2B7E151628AED2A6ABF7158809CF4F3C")
	for _, c := range []struct {
		radix         int
		alphabet      string
		tweak, in, ct string
	}{
		{10, "0123456789", "", "0123456789", "2433477484"},
		{10, "0123456789", "39383736353433323130", "0123456789", "6124200773"},
		{36, "0123456789abcdefghijklmnopqrstuvwxyz", "3737373770717273373737", "0123456789abcdefghi", "a9tv40mll9kdu509eum"},
	} {
		f, err := newFF1(key, c.radix)
		if err != nil {
			t.Fatal(err)
		}
		digits := make([]int, len(c.in))
		for i, r := range c.in {
			digits[i] = strings.IndexRune(c.alphabet, r)
		}
		out := f.crypt(digits, unhex(t, c.tweak), false)
		var b strings.Builder
		for _, d := range out {
			b.WriteByte(c.alphabet[d])
		}
		if b.String() != c.ct {
			t.Errorf("FF1(%s, tweak %s) = %s, want %s", c.in, c.tweak, b.String(), c.ct)
		}
		back := f.crypt(out, unhex(t, c.tweak), true)
		for i := range back {
			if back[i] != digits[i] {
				t.Fatalf("FF1 decrypt of %s did not return %s", c.ct, c.in)
			}
		}
	}
}

// RFC 5297 appendix A.1: deterministic authenticated encryption.
func TestAESSIVRFC5297(t *testing.T) {
	t.Parallel()
	key := unhex(t, "fffefdfcfbfaf9f8f7f6f5f4f3f2f1f0f0f1f2f3f4f5f6f7f8f9fafbfcfdfeff")
	ad := unhex(t, "101112131415161718191a1b1c1d1e1f2021222324252627")
	p := unhex(t, "112233445566778899aabbccddee")
	c1, _ := aes.NewCipher(key[:16])
	c2, _ := aes.NewCipher(key[16:])
	v := s2v(c1, [][]byte{ad}, p)
	got := hex.EncodeToString(append(v, sivCTR(c2, v, p)...))
	if want := "85632d07c6e8f37f950acd320a2ecc9340c02b9690c4dc04daef7f6afe5c"; got != want {
		t.Fatalf("AES-SIV = %s, want %s", got, want)
	}
	// And the 64-byte path round trips, failing on another context.
	k := make([]byte, 64)
	ct, err := sivEncrypt(k, []byte("alice"), []byte("ctx"))
	if err != nil {
		t.Fatal(err)
	}
	if pt, err := sivDecrypt(k, ct, []byte("ctx")); err != nil || string(pt) != "alice" {
		t.Fatalf("decrypt = %q, %v", pt, err)
	}
	if _, err := sivDecrypt(k, ct, []byte("other")); err == nil {
		t.Fatal("decrypt with another context succeeded")
	}
}

func TestTemplatesLifecycle(t *testing.T) {
	t.Parallel()
	s := newTestServer()
	ctx := context.Background()
	cfg := &pb.DeidentifyConfig{Transformation: &pb.DeidentifyConfig_InfoTypeTransformations{InfoTypeTransformations: &pb.InfoTypeTransformations{
		Transformations: []*pb.InfoTypeTransformations_InfoTypeTransformation{{PrimitiveTransformation: &pb.PrimitiveTransformation{
			Transformation: &pb.PrimitiveTransformation_ReplaceWithInfoTypeConfig{ReplaceWithInfoTypeConfig: &pb.ReplaceWithInfoTypeConfig{}}}}}}}}
	a, err := s.CreateDeidentifyTemplate(ctx, &pb.CreateDeidentifyTemplateRequest{Parent: "projects/p/locations/global", TemplateId: "b-one",
		DeidentifyTemplate: &pb.DeidentifyTemplate{DisplayName: "Second", DeidentifyConfig: cfg}})
	if err != nil {
		t.Fatal(err)
	}
	if a.GetName() != "projects/p/locations/global/deidentifyTemplates/b-one" || a.GetCreateTime() == nil {
		t.Fatalf("created %v", a)
	}
	if _, err := s.CreateDeidentifyTemplate(ctx, &pb.CreateDeidentifyTemplateRequest{Parent: "projects/p", TemplateId: "a_two",
		DeidentifyTemplate: &pb.DeidentifyTemplate{DisplayName: "First", DeidentifyConfig: cfg}}); err != nil {
		t.Fatal(err)
	}
	// The global location is the parent with no location.
	if _, err := s.CreateDeidentifyTemplate(ctx, &pb.CreateDeidentifyTemplateRequest{Parent: "projects/p", TemplateId: "b-one",
		DeidentifyTemplate: &pb.DeidentifyTemplate{DeidentifyConfig: cfg}}); code(err) != codes.AlreadyExists {
		t.Fatalf("duplicate: %v", err)
	}
	if g, err := s.GetDeidentifyTemplate(ctx, &pb.GetDeidentifyTemplateRequest{Name: "projects/p/deidentifyTemplates/b-one"}); err != nil || g.GetDisplayName() != "Second" {
		t.Fatalf("get by the short name: %v, %v", g, err)
	}
	for _, bad := range []string{"bad id!", strings.Repeat("x", 101)} {
		if _, err := s.CreateDeidentifyTemplate(ctx, &pb.CreateDeidentifyTemplateRequest{Parent: "projects/p", TemplateId: bad,
			DeidentifyTemplate: &pb.DeidentifyTemplate{DeidentifyConfig: cfg}}); code(err) != codes.InvalidArgument {
			t.Errorf("template ID %q: %v", bad, err)
		}
	}
	if _, err := s.CreateDeidentifyTemplate(ctx, &pb.CreateDeidentifyTemplateRequest{Parent: "projects/p",
		DeidentifyTemplate: &pb.DeidentifyTemplate{}}); code(err) != codes.InvalidArgument {
		t.Errorf("no config: %v", err)
	}
	gen, err := s.CreateDeidentifyTemplate(ctx, &pb.CreateDeidentifyTemplateRequest{Parent: "projects/q", DeidentifyTemplate: &pb.DeidentifyTemplate{DeidentifyConfig: cfg}})
	if err != nil || !strings.HasPrefix(gen.GetName(), "projects/q/deidentifyTemplates/") {
		t.Fatalf("generated ID: %v, %v", gen, err)
	}
	l, err := s.ListDeidentifyTemplates(ctx, &pb.ListDeidentifyTemplatesRequest{Parent: "projects/p", PageSize: 1, OrderBy: "display_name"})
	if err != nil || len(l.GetDeidentifyTemplates()) != 1 || l.GetDeidentifyTemplates()[0].GetDisplayName() != "First" || l.GetNextPageToken() == "" {
		t.Fatalf("page 1: %v, %v", l, err)
	}
	l, err = s.ListDeidentifyTemplates(ctx, &pb.ListDeidentifyTemplatesRequest{Parent: "projects/p", PageSize: 1, OrderBy: "display_name", PageToken: l.GetNextPageToken()})
	if err != nil || len(l.GetDeidentifyTemplates()) != 1 || l.GetDeidentifyTemplates()[0].GetDisplayName() != "Second" || l.GetNextPageToken() != "" {
		t.Fatalf("page 2: %v, %v", l, err)
	}
	if _, err := s.ListDeidentifyTemplates(ctx, &pb.ListDeidentifyTemplatesRequest{Parent: "projects/p", OrderBy: "size"}); code(err) != codes.InvalidArgument {
		t.Errorf("bad order_by: %v", err)
	}
	u, err := s.UpdateDeidentifyTemplate(ctx, &pb.UpdateDeidentifyTemplateRequest{Name: a.GetName(),
		DeidentifyTemplate: &pb.DeidentifyTemplate{Description: "masked"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
	if err != nil || u.GetDescription() != "masked" || u.GetDisplayName() != "Second" || !u.GetUpdateTime().AsTime().After(u.GetCreateTime().AsTime()) {
		t.Fatalf("update: %v, %v", u, err)
	}
	if _, err := s.DeleteDeidentifyTemplate(ctx, &pb.DeleteDeidentifyTemplateRequest{Name: a.GetName()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetDeidentifyTemplate(ctx, &pb.GetDeidentifyTemplateRequest{Name: a.GetName()}); code(err) != codes.NotFound {
		t.Fatalf("get after delete: %v", err)
	}
	if err := s.ResetProject("p"); err != nil {
		t.Fatal(err)
	}
	if l, _ := s.ListDeidentifyTemplates(ctx, &pb.ListDeidentifyTemplatesRequest{Parent: "projects/p"}); len(l.GetDeidentifyTemplates()) != 0 {
		t.Fatalf("after reset: %v", l)
	}
	if l, _ := s.ListDeidentifyTemplates(ctx, &pb.ListDeidentifyTemplatesRequest{Parent: "projects/q"}); len(l.GetDeidentifyTemplates()) != 1 {
		t.Fatalf("reset of p removed q's: %v", l)
	}
	// Inspection templates check their infoTypes.
	if _, err := s.CreateInspectTemplate(ctx, &pb.CreateInspectTemplateRequest{Parent: "projects/p", InspectTemplate: &pb.InspectTemplate{
		InspectConfig: &pb.InspectConfig{InfoTypes: []*pb.InfoType{{Name: "NOT_A_TYPE"}}}}}); code(err) != codes.InvalidArgument {
		t.Errorf("unknown infoType: %v", err)
	}
	if _, err := s.CreateInspectTemplate(ctx, &pb.CreateInspectTemplateRequest{Parent: "projects/p", InspectTemplate: &pb.InspectTemplate{
		InspectConfig: &pb.InspectConfig{InfoTypes: []*pb.InfoType{{Name: "PERSON_NAME"}}}}}); code(err) != codes.Unimplemented {
		t.Errorf("undetected infoType: %v", err)
	}
	it, err := s.CreateInspectTemplate(ctx, &pb.CreateInspectTemplateRequest{Parent: "projects/p", TemplateId: "i", InspectTemplate: &pb.InspectTemplate{
		InspectConfig: &pb.InspectConfig{InfoTypes: []*pb.InfoType{{Name: "EMAIL_ADDRESS"}, {Name: "US_SOCIAL_SECURITY_NUMBER"}}}}})
	if err != nil || it.GetName() != "projects/p/inspectTemplates/i" {
		t.Fatalf("inspect template: %v, %v", it, err)
	}
}

func inspectText(t *testing.T, s *Server, cfg *pb.InspectConfig, text string) []*pb.Finding {
	t.Helper()
	r, err := s.InspectContent(context.Background(), &pb.InspectContentRequest{Parent: "projects/p", InspectConfig: cfg, Item: &pb.ContentItem{DataItem: &pb.ContentItem_Value{Value: text}}})
	if err != nil {
		t.Fatal(err)
	}
	return r.GetResult().GetFindings()
}

func names(fs []*pb.Finding) string {
	var out []string
	for _, f := range fs {
		out = append(out, f.GetInfoType().GetName()+"="+f.GetQuote())
	}
	return strings.Join(out, ",")
}

func TestInspectContent(t *testing.T) {
	t.Parallel()
	s := newTestServer()
	text := "Mail alex@example.com or call (206) 555-0123; card 4111 1111 1111 1111, not 4111 1111 1111 1112; SSN 222-22-2222, not 666-12-3456."
	got := names(inspectText(t, s, &pb.InspectConfig{IncludeQuote: true, InfoTypes: []*pb.InfoType{{Name: "EMAIL_ADDRESS"}, {Name: "PHONE_NUMBER"},
		{Name: "CREDIT_CARD_NUMBER"}, {Name: "US_SOCIAL_SECURITY_NUMBER"}}}, text))
	want := "EMAIL_ADDRESS=alex@example.com,PHONE_NUMBER=(206) 555-0123,CREDIT_CARD_NUMBER=4111 1111 1111 1111,US_SOCIAL_SECURITY_NUMBER=222-22-2222"
	if got != want {
		t.Fatalf("findings %s\nwant     %s", got, want)
	}
	// Custom regex and word list infoTypes, an exclusion rule, a hotword
	// rule and the minimum likelihood.
	cfg := &pb.InspectConfig{IncludeQuote: true, InfoTypes: []*pb.InfoType{{Name: "EMAIL_ADDRESS"}}, MinLikelihood: pb.Likelihood_LIKELY,
		CustomInfoTypes: []*pb.CustomInfoType{
			{InfoType: &pb.InfoType{Name: "EMPLOYEE_ID"}, Likelihood: pb.Likelihood_POSSIBLE, Type: &pb.CustomInfoType_Regex_{Regex: &pb.CustomInfoType_Regex{Pattern: `E-(\d{4})`, GroupIndexes: []int32{1}}},
				DetectionRules: []*pb.CustomInfoType_DetectionRule{{Type: &pb.CustomInfoType_DetectionRule_HotwordRule_{HotwordRule: &pb.CustomInfoType_DetectionRule_HotwordRule{
					HotwordRegex: &pb.CustomInfoType_Regex{Pattern: "(?i)badge"}, Proximity: &pb.CustomInfoType_DetectionRule_Proximity{WindowBefore: 10},
					LikelihoodAdjustment: &pb.CustomInfoType_DetectionRule_LikelihoodAdjustment{Adjustment: &pb.CustomInfoType_DetectionRule_LikelihoodAdjustment_FixedLikelihood{FixedLikelihood: pb.Likelihood_VERY_LIKELY}}}}}}},
			{InfoType: &pb.InfoType{Name: "CODENAME"}, Type: &pb.CustomInfoType_Dictionary_{Dictionary: &pb.CustomInfoType_Dictionary{Source: &pb.CustomInfoType_Dictionary_WordList_{WordList: &pb.CustomInfoType_Dictionary_WordList{Words: []string{"Blue Fox"}}}}}},
		},
		RuleSet: []*pb.InspectionRuleSet{{InfoTypes: []*pb.InfoType{{Name: "EMAIL_ADDRESS"}}, Rules: []*pb.InspectionRule{{Type: &pb.InspectionRule_ExclusionRule{ExclusionRule: &pb.ExclusionRule{
			MatchingType: pb.MatchingType_MATCHING_TYPE_PARTIAL_MATCH, Type: &pb.ExclusionRule_Regex{Regex: &pb.CustomInfoType_Regex{Pattern: `@example\.org$`}}}}}}}},
	}
	got = names(inspectText(t, s, cfg, "badge E-1234, plain E-5678; blue fox and bluefoxes; a@example.org b@example.com"))
	if want := "EMPLOYEE_ID=1234,CODENAME=blue fox,EMAIL_ADDRESS=b@example.com"; got != want {
		t.Fatalf("findings %s\nwant     %s", got, want)
	}
	// A table's findings carry their cell.
	r, err := s.InspectContent(context.Background(), &pb.InspectContentRequest{Parent: "projects/p", InspectConfig: &pb.InspectConfig{InfoTypes: []*pb.InfoType{{Name: "EMAIL_ADDRESS"}}},
		Item: &pb.ContentItem{DataItem: &pb.ContentItem_Table{Table: &pb.Table{Headers: []*pb.FieldId{{Name: "name"}, {Name: "email"}},
			Rows: []*pb.Table_Row{{Values: []*pb.Value{str("a"), str("x")}}, {Values: []*pb.Value{str("b"), str("bo@example.com")}}}}}}})
	if err != nil || len(r.GetResult().GetFindings()) != 1 {
		t.Fatalf("table: %v, %v", r, err)
	}
	rl := r.GetResult().GetFindings()[0].GetLocation().GetContentLocations()[0].GetRecordLocation()
	if rl.GetFieldId().GetName() != "email" || rl.GetTableLocation().GetRowIndex() != 1 || r.GetResult().GetFindings()[0].GetQuote() != "" {
		t.Fatalf("table finding %v", r.GetResult().GetFindings()[0])
	}
	if l, err := s.ListInfoTypes(context.Background(), &pb.ListInfoTypesRequest{}); err != nil || len(l.GetInfoTypes()) != len(Detectors) {
		t.Fatalf("ListInfoTypes: %v, %v", l, err)
	}
}

func replaceWithInfoType() *pb.PrimitiveTransformation {
	return &pb.PrimitiveTransformation{Transformation: &pb.PrimitiveTransformation_ReplaceWithInfoTypeConfig{ReplaceWithInfoTypeConfig: &pb.ReplaceWithInfoTypeConfig{}}}
}

func TestDeidentifyTextAndTemplates(t *testing.T) {
	t.Parallel()
	s := newTestServer()
	ctx := context.Background()
	mask := &pb.PrimitiveTransformation{Transformation: &pb.PrimitiveTransformation_CharacterMaskConfig{CharacterMaskConfig: &pb.CharacterMaskConfig{
		MaskingCharacter: "#", NumberToMask: -4, CharactersToIgnore: []*pb.CharsToIgnore{{Characters: &pb.CharsToIgnore_CharactersToSkip{CharactersToSkip: " -"}}}}}}
	cfg := &pb.DeidentifyConfig{Transformation: &pb.DeidentifyConfig_InfoTypeTransformations{InfoTypeTransformations: &pb.InfoTypeTransformations{
		Transformations: []*pb.InfoTypeTransformations_InfoTypeTransformation{
			{InfoTypes: []*pb.InfoType{{Name: "CREDIT_CARD_NUMBER"}}, PrimitiveTransformation: mask},
			{PrimitiveTransformation: replaceWithInfoType()},
		}}}}
	if _, err := s.CreateDeidentifyTemplate(ctx, &pb.CreateDeidentifyTemplateRequest{Parent: "projects/p", TemplateId: "d", DeidentifyTemplate: &pb.DeidentifyTemplate{DeidentifyConfig: cfg}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateInspectTemplate(ctx, &pb.CreateInspectTemplateRequest{Parent: "projects/p", TemplateId: "i", InspectTemplate: &pb.InspectTemplate{
		InspectConfig: &pb.InspectConfig{InfoTypes: []*pb.InfoType{{Name: "EMAIL_ADDRESS"}, {Name: "CREDIT_CARD_NUMBER"}}}}}); err != nil {
		t.Fatal(err)
	}
	r, err := s.DeidentifyContent(ctx, &pb.DeidentifyContentRequest{Parent: "projects/p", DeidentifyTemplateName: "projects/p/locations/global/deidentifyTemplates/d",
		InspectTemplateName: "projects/p/inspectTemplates/i", Item: &pb.ContentItem{DataItem: &pb.ContentItem_Value{Value: "alex@example.com paid with 4111-1111-1111-1111, call 206 555 0123"}}})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.GetItem().GetValue(), "[EMAIL_ADDRESS] paid with ####-####-####-1111, call 206 555 0123"; got != want {
		t.Fatalf("de-identified %q\nwant          %q", got, want)
	}
	if n := len(r.GetOverview().GetTransformationSummaries()); n != 2 || r.GetOverview().GetTransformedBytes() == 0 {
		t.Fatalf("overview %v", r.GetOverview())
	}
	if _, err := s.DeidentifyContent(ctx, &pb.DeidentifyContentRequest{Parent: "projects/p", DeidentifyTemplateName: "projects/p/deidentifyTemplates/missing",
		Item: &pb.ContentItem{DataItem: &pb.ContentItem_Value{Value: "x"}}}); code(err) != codes.NotFound {
		t.Fatalf("missing template: %v", err)
	}
	if _, err := s.DeidentifyContent(ctx, &pb.DeidentifyContentRequest{Parent: "projects/p", DeidentifyConfig: cfg,
		Item: &pb.ContentItem{DataItem: &pb.ContentItem_Value{Value: strings.Repeat("x", maxItemBytes+1)}}}); code(err) != codes.InvalidArgument {
		t.Fatalf("oversized item: %v", err)
	}
}

func key32() *pb.CryptoKey {
	return &pb.CryptoKey{Source: &pb.CryptoKey_Unwrapped{Unwrapped: &pb.UnwrappedCryptoKey{Key: []byte("0123456789abcdef0123456789abcdef")}}}
}

func TestDeterministicAndFFXRoundTrip(t *testing.T) {
	t.Parallel()
	s := newTestServer()
	ctx := context.Background()
	det := &pb.PrimitiveTransformation{Transformation: &pb.PrimitiveTransformation_CryptoDeterministicConfig{CryptoDeterministicConfig: &pb.CryptoDeterministicConfig{
		CryptoKey: key32(), SurrogateInfoType: &pb.InfoType{Name: "EMAIL_TOKEN"}}}}
	fpe := &pb.PrimitiveTransformation{Transformation: &pb.PrimitiveTransformation_CryptoReplaceFfxFpeConfig{CryptoReplaceFfxFpeConfig: &pb.CryptoReplaceFfxFpeConfig{
		CryptoKey: &pb.CryptoKey{Source: &pb.CryptoKey_Unwrapped{Unwrapped: &pb.UnwrappedCryptoKey{Key: []byte("0123456789abcdef")}}},
		Alphabet:  &pb.CryptoReplaceFfxFpeConfig_CommonAlphabet{CommonAlphabet: pb.CryptoReplaceFfxFpeConfig_NUMERIC}, SurrogateInfoType: &pb.InfoType{Name: "SSN_TOKEN"}}}}
	cfg := &pb.DeidentifyConfig{Transformation: &pb.DeidentifyConfig_InfoTypeTransformations{InfoTypeTransformations: &pb.InfoTypeTransformations{
		Transformations: []*pb.InfoTypeTransformations_InfoTypeTransformation{
			{InfoTypes: []*pb.InfoType{{Name: "EMAIL_ADDRESS"}, {Name: "EMAIL_TOKEN"}}, PrimitiveTransformation: det},
			{InfoTypes: []*pb.InfoType{{Name: "US_SOCIAL_SECURITY_NUMBER"}, {Name: "SSN_TOKEN"}}, PrimitiveTransformation: fpe},
		}}}}
	in := "alex@example.com has SSN 222222222"
	d, err := s.DeidentifyContent(ctx, &pb.DeidentifyContentRequest{Parent: "projects/p", DeidentifyConfig: cfg,
		InspectConfig: &pb.InspectConfig{InfoTypes: []*pb.InfoType{{Name: "EMAIL_ADDRESS"}, {Name: "US_SOCIAL_SECURITY_NUMBER"}}},
		Item:          &pb.ContentItem{DataItem: &pb.ContentItem_Value{Value: in}}})
	if err != nil {
		t.Fatal(err)
	}
	out := d.GetItem().GetValue()
	if !strings.HasPrefix(out, "EMAIL_TOKEN(") || !strings.Contains(out, " has SSN SSN_TOKEN(9):") || strings.Contains(out, "alex") {
		t.Fatalf("de-identified %q", out)
	}
	// Deterministic: the same input gives the same output.
	d2, _ := s.DeidentifyContent(ctx, &pb.DeidentifyContentRequest{Parent: "projects/p", DeidentifyConfig: cfg,
		InspectConfig: &pb.InspectConfig{InfoTypes: []*pb.InfoType{{Name: "EMAIL_ADDRESS"}, {Name: "US_SOCIAL_SECURITY_NUMBER"}}},
		Item:          &pb.ContentItem{DataItem: &pb.ContentItem_Value{Value: in}}})
	if d2.GetItem().GetValue() != out {
		t.Fatalf("not deterministic: %q vs %q", d2.GetItem().GetValue(), out)
	}
	surrogates := &pb.InspectConfig{CustomInfoTypes: []*pb.CustomInfoType{
		{InfoType: &pb.InfoType{Name: "EMAIL_TOKEN"}, Type: &pb.CustomInfoType_SurrogateType_{SurrogateType: &pb.CustomInfoType_SurrogateType{}}},
		{InfoType: &pb.InfoType{Name: "SSN_TOKEN"}, Type: &pb.CustomInfoType_SurrogateType_{SurrogateType: &pb.CustomInfoType_SurrogateType{}}},
	}}
	re, err := s.ReidentifyContent(ctx, &pb.ReidentifyContentRequest{Parent: "projects/p", ReidentifyConfig: cfg, InspectConfig: surrogates,
		Item: &pb.ContentItem{DataItem: &pb.ContentItem_Value{Value: out}}})
	if err != nil {
		t.Fatal(err)
	}
	if re.GetItem().GetValue() != in {
		t.Fatalf("re-identified %q, want %q", re.GetItem().GetValue(), in)
	}
	// Only reversible transformations re-identify.
	bad := &pb.DeidentifyConfig{Transformation: &pb.DeidentifyConfig_InfoTypeTransformations{InfoTypeTransformations: &pb.InfoTypeTransformations{
		Transformations: []*pb.InfoTypeTransformations_InfoTypeTransformation{{PrimitiveTransformation: replaceWithInfoType()}}}}}
	if _, err := s.ReidentifyContent(ctx, &pb.ReidentifyContentRequest{Parent: "projects/p", ReidentifyConfig: bad, InspectConfig: surrogates,
		Item: &pb.ContentItem{DataItem: &pb.ContentItem_Value{Value: out}}}); code(err) != codes.InvalidArgument {
		t.Fatalf("irreversible re-identification: %v", err)
	}
}

func TestRecordTransformations(t *testing.T) {
	t.Parallel()
	s := newTestServer()
	ctx := context.Background()
	hash := &pb.PrimitiveTransformation{Transformation: &pb.PrimitiveTransformation_CryptoHashConfig{CryptoHashConfig: &pb.CryptoHashConfig{CryptoKey: key32()}}}
	bucket := &pb.PrimitiveTransformation{Transformation: &pb.PrimitiveTransformation_FixedSizeBucketingConfig{FixedSizeBucketingConfig: &pb.FixedSizeBucketingConfig{
		LowerBound: intValue(10), UpperBound: intValue(89), BucketSize: 10}}}
	cfg := &pb.DeidentifyConfig{Transformation: &pb.DeidentifyConfig_RecordTransformations{RecordTransformations: &pb.RecordTransformations{
		FieldTransformations: []*pb.FieldTransformation{
			{Fields: []*pb.FieldId{{Name: "name"}}, Transformation: &pb.FieldTransformation_PrimitiveTransformation{PrimitiveTransformation: hash}},
			{Fields: []*pb.FieldId{{Name: "age"}}, Transformation: &pb.FieldTransformation_PrimitiveTransformation{PrimitiveTransformation: bucket}},
			{Fields: []*pb.FieldId{{Name: "notes"}}, Transformation: &pb.FieldTransformation_InfoTypeTransformations{InfoTypeTransformations: &pb.InfoTypeTransformations{
				Transformations: []*pb.InfoTypeTransformations_InfoTypeTransformation{{PrimitiveTransformation: replaceWithInfoType()}}}}},
		},
		RecordSuppressions: []*pb.RecordSuppression{{Condition: &pb.RecordCondition{Expressions: &pb.RecordCondition_Expressions{
			Type: &pb.RecordCondition_Expressions_Conditions{Conditions: &pb.RecordCondition_Conditions{Conditions: []*pb.RecordCondition_Condition{
				{Field: &pb.FieldId{Name: "age"}, Operator: pb.RelationalOperator_LESS_THAN, Value: intValue(18)}}}}}}}},
	}}}
	table := &pb.Table{Headers: []*pb.FieldId{{Name: "name"}, {Name: "age"}, {Name: "notes"}}, Rows: []*pb.Table_Row{
		{Values: []*pb.Value{str("Ann"), intValue(34), str("mail ann@example.com")}},
		{Values: []*pb.Value{str("Kid"), intValue(9), str("none")}},
		{Values: []*pb.Value{str("Old"), intValue(95), str("")}},
	}}
	r, err := s.DeidentifyContent(ctx, &pb.DeidentifyContentRequest{Parent: "projects/p", DeidentifyConfig: cfg, Item: &pb.ContentItem{DataItem: &pb.ContentItem_Table{Table: table}}})
	if err != nil {
		t.Fatal(err)
	}
	rows := r.GetItem().GetTable().GetRows()
	if len(rows) != 2 {
		t.Fatalf("rows %v: the row under 18 was not suppressed", rows)
	}
	want, _ := cryptoHash([]byte("0123456789abcdef0123456789abcdef"), "Ann")
	if got := rows[0].GetValues()[0].GetStringValue(); got != want || len(got) != 44 {
		t.Fatalf("hash %q, want %q", got, want)
	}
	if a, b := rows[0].GetValues()[1].GetStringValue(), rows[1].GetValues()[1].GetStringValue(); a != "30-40" || b != "89+" {
		t.Fatalf("buckets %q %q", a, b)
	}
	if got := rows[0].GetValues()[2].GetStringValue(); got != "mail [EMAIL_ADDRESS]" {
		t.Fatalf("notes %q", got)
	}
	// A failed transformation fails the request, unless the config leaves
	// the value untransformed.
	strBucket := &pb.DeidentifyConfig{Transformation: &pb.DeidentifyConfig_RecordTransformations{RecordTransformations: &pb.RecordTransformations{
		FieldTransformations: []*pb.FieldTransformation{{Fields: []*pb.FieldId{{Name: "name"}}, Transformation: &pb.FieldTransformation_PrimitiveTransformation{PrimitiveTransformation: bucket}}}}}}
	item := &pb.ContentItem{DataItem: &pb.ContentItem_Table{Table: &pb.Table{Headers: []*pb.FieldId{{Name: "name"}}, Rows: []*pb.Table_Row{{Values: []*pb.Value{str("Ann")}}}}}}
	if _, err := s.DeidentifyContent(ctx, &pb.DeidentifyContentRequest{Parent: "projects/p", DeidentifyConfig: strBucket, Item: item}); code(err) != codes.InvalidArgument {
		t.Fatalf("throw_error: %v", err)
	}
	strBucket.TransformationErrorHandling = &pb.TransformationErrorHandling{Mode: &pb.TransformationErrorHandling_LeaveUntransformed_{LeaveUntransformed: &pb.TransformationErrorHandling_LeaveUntransformed{}}}
	r, err = s.DeidentifyContent(ctx, &pb.DeidentifyContentRequest{Parent: "projects/p", DeidentifyConfig: strBucket, Item: item})
	if err != nil || r.GetItem().GetTable().GetRows()[0].GetValues()[0].GetStringValue() != "Ann" ||
		r.GetOverview().GetTransformationSummaries()[0].GetResults()[0].GetCode() != pb.TransformationSummary_ERROR {
		t.Fatalf("leave_untransformed: %v, %v", r, err)
	}
	// Record transformations need a table.
	if _, err := s.DeidentifyContent(ctx, &pb.DeidentifyContentRequest{Parent: "projects/p", DeidentifyConfig: cfg,
		Item: &pb.ContentItem{DataItem: &pb.ContentItem_Value{Value: "x"}}}); code(err) != codes.InvalidArgument {
		t.Fatalf("record transformations on text: %v", err)
	}
}

func TestCharacterMask(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		cfg  *pb.CharacterMaskConfig
		in   string
		want string
	}{
		{&pb.CharacterMaskConfig{MaskingCharacter: "0", NumberToMask: 14}, "1234-5678-9012-3456", "00000000000000-3456"},
		{&pb.CharacterMaskConfig{NumberToMask: -4, CharactersToIgnore: []*pb.CharsToIgnore{{Characters: &pb.CharsToIgnore_CharactersToSkip{CharactersToSkip: "-"}}}},
			"1234-5678-9012-3456", "****-****-****-3456"},
		{&pb.CharacterMaskConfig{NumberToMask: 3, ReverseOrder: true}, "abcdef", "abc***"},
		{&pb.CharacterMaskConfig{CharactersToIgnore: []*pb.CharsToIgnore{{Characters: &pb.CharsToIgnore_CommonCharactersToIgnore{CommonCharactersToIgnore: pb.CharsToIgnore_PUNCTUATION}}}},
			"a.b@c", "*.*@*"},
	} {
		if got := characterMask(c.cfg, str(c.in)).GetStringValue(); got != c.want {
			t.Errorf("mask(%q, %v) = %q, want %q", c.in, c.cfg, got, c.want)
		}
	}
}
