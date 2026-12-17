package dlp

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	pb "cloud.google.com/go/dlp/apiv2/dlppb"
	"google.golang.org/genproto/googleapis/type/date"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// validateDeidentifyConfig checks a DeidentifyConfig: exactly one kind
// of transformation, each primitive transformation complete. reidentify
// allows only the reversible ones (CryptoReplaceFfxFpeConfig and
// CryptoDeterministicConfig).
func validateDeidentifyConfig(c *pb.DeidentifyConfig, reidentify bool) error {
	switch {
	case c.GetImageTransformations() != nil:
		return status.Error(codes.Unimplemented, "image_transformations are not implemented by CloudBurrow (#3042).")
	case c.GetInfoTypeTransformations() != nil:
		return validateInfoTypeTransformations(c.GetInfoTypeTransformations(), "info_type_transformations", reidentify)
	case c.GetRecordTransformations() != nil:
		rt := c.GetRecordTransformations()
		if len(rt.GetFieldTransformations()) == 0 && len(rt.GetRecordSuppressions()) == 0 {
			return errorf("record_transformations needs field_transformations or record_suppressions.")
		}
		if reidentify && len(rt.GetRecordSuppressions()) > 0 {
			return errorf("record_suppressions cannot be used to re-identify.")
		}
		for i, ft := range rt.GetFieldTransformations() {
			what := fmt.Sprintf("record_transformations.field_transformations[%d]", i)
			if len(ft.GetFields()) == 0 {
				return errorf("%s: fields is required.", what)
			}
			if err := validateCondition(ft.GetCondition(), what); err != nil {
				return err
			}
			switch {
			case ft.GetPrimitiveTransformation() != nil:
				if ft.GetPrimitiveTransformation().GetReplaceWithInfoTypeConfig() != nil {
					return errorf("%s: ReplaceWithInfoTypeConfig can only be used with info_type_transformations.", what)
				}
				if err := validatePrimitive(ft.GetPrimitiveTransformation(), what+".primitive_transformation", reidentify); err != nil {
					return err
				}
			case ft.GetInfoTypeTransformations() != nil:
				if err := validateInfoTypeTransformations(ft.GetInfoTypeTransformations(), what+".info_type_transformations", reidentify); err != nil {
					return err
				}
			default:
				return errorf("%s: a transformation is required.", what)
			}
		}
		for i, rs := range rt.GetRecordSuppressions() {
			if err := validateCondition(rs.GetCondition(), fmt.Sprintf("record_transformations.record_suppressions[%d]", i)); err != nil {
				return err
			}
		}
		return nil
	}
	return errorf("deidentify_config needs info_type_transformations or record_transformations.")
}

func validateInfoTypeTransformations(t *pb.InfoTypeTransformations, what string, reidentify bool) error {
	if len(t.GetTransformations()) == 0 {
		return errorf("%s: transformations is required.", what)
	}
	for i, x := range t.GetTransformations() {
		if err := validatePrimitive(x.GetPrimitiveTransformation(), fmt.Sprintf("%s.transformations[%d].primitive_transformation", what, i), reidentify); err != nil {
			return err
		}
	}
	return nil
}

func validateCondition(c *pb.RecordCondition, what string) error {
	if c == nil {
		return nil
	}
	e := c.GetExpressions()
	if e == nil {
		return errorf("%s.condition: expressions is required.", what)
	}
	if e.GetLogicalOperator() != pb.RecordCondition_Expressions_LOGICAL_OPERATOR_UNSPECIFIED && e.GetLogicalOperator() != pb.RecordCondition_Expressions_AND {
		return errorf("%s.condition: the only logical operator is AND.", what)
	}
	for i, cond := range e.GetConditions().GetConditions() {
		if cond.GetField().GetName() == "" {
			return errorf("%s.condition.conditions[%d]: field is required.", what, i)
		}
		if cond.GetOperator() == pb.RelationalOperator_RELATIONAL_OPERATOR_UNSPECIFIED {
			return errorf("%s.condition.conditions[%d]: operator is required.", what, i)
		}
		if cond.GetOperator() != pb.RelationalOperator_EXISTS && cond.GetValue() == nil {
			return errorf("%s.condition.conditions[%d]: value is required with operator %s.", what, i, cond.GetOperator())
		}
	}
	return nil
}

func validateKey(k *pb.CryptoKey, what string) error {
	switch {
	case k == nil:
		return errorf("%s: crypto_key is required.", what)
	case k.GetTransient() != nil:
		if k.GetTransient().GetName() == "" {
			return errorf("%s: crypto_key.transient.name is required.", what)
		}
	case k.GetUnwrapped() != nil:
		if n := len(k.GetUnwrapped().GetKey()); n != 16 && n != 24 && n != 32 && n != 64 {
			return errorf("%s: crypto_key.unwrapped.key must be 16, 24, 32 or 64 bytes; it is %d.", what, n)
		}
	case k.GetKmsWrapped() != nil:
		if k.GetKmsWrapped().GetCryptoKeyName() == "" || len(k.GetKmsWrapped().GetWrappedKey()) == 0 {
			return errorf("%s: crypto_key.kms_wrapped needs wrapped_key and crypto_key_name.", what)
		}
	default:
		return errorf("%s: crypto_key needs transient, unwrapped or kms_wrapped.", what)
	}
	return nil
}

func validatePrimitive(p *pb.PrimitiveTransformation, what string, reidentify bool) error {
	if p == nil || p.GetTransformation() == nil {
		return errorf("%s: a primitive transformation is required.", what)
	}
	if reidentify && p.GetCryptoReplaceFfxFpeConfig() == nil && p.GetCryptoDeterministicConfig() == nil {
		return errorf("%s: only CryptoReplaceFfxFpeConfig and CryptoDeterministicConfig can re-identify.", what)
	}
	switch {
	case p.GetCharacterMaskConfig() != nil:
		if m := p.GetCharacterMaskConfig().GetMaskingCharacter(); utf8.RuneCountInString(m) > 1 {
			return errorf("%s: masking_character must be one character.", what)
		}
	case p.GetCryptoHashConfig() != nil:
		k := p.GetCryptoHashConfig().GetCryptoKey()
		if err := validateKey(k, what); err != nil {
			return err
		}
		if n := len(k.GetUnwrapped().GetKey()); k.GetUnwrapped() != nil && n != 32 && n != 64 {
			return errorf("%s: a crypto hash key must be 32 or 64 bytes; it is %d.", what, n)
		}
	case p.GetCryptoDeterministicConfig() != nil:
		return validateKey(p.GetCryptoDeterministicConfig().GetCryptoKey(), what)
	case p.GetCryptoReplaceFfxFpeConfig() != nil:
		c := p.GetCryptoReplaceFfxFpeConfig()
		if err := validateKey(c.GetCryptoKey(), what); err != nil {
			return err
		}
		if n := len(c.GetCryptoKey().GetUnwrapped().GetKey()); c.GetCryptoKey().GetUnwrapped() != nil && n != 16 && n != 24 && n != 32 {
			return errorf("%s: a format-preserving encryption key must be 16, 24 or 32 bytes; it is %d.", what, n)
		}
		if _, err := alphabet(c); err != nil {
			return errorf("%s: %v", what, err)
		}
	case p.GetFixedSizeBucketingConfig() != nil:
		c := p.GetFixedSizeBucketingConfig()
		lo, lok := number(c.GetLowerBound())
		hi, hok := number(c.GetUpperBound())
		if !lok || !hok || c.GetBucketSize() <= 0 || hi <= lo {
			return errorf("%s: fixed_size_bucketing_config needs numeric lower_bound < upper_bound and a positive bucket_size.", what)
		}
	case p.GetBucketingConfig() != nil:
		bs := p.GetBucketingConfig().GetBuckets()
		if len(bs) == 0 {
			return errorf("%s: bucketing_config.buckets is required.", what)
		}
		for i, b := range bs {
			if b.GetReplacementValue() == nil {
				return errorf("%s: bucketing_config.buckets[%d].replacement_value is required.", what, i)
			}
			if b.GetMin() == nil && b.GetMax() == nil {
				return errorf("%s: bucketing_config.buckets[%d] needs min or max.", what, i)
			}
		}
	case p.GetTimePartConfig() != nil:
		if p.GetTimePartConfig().GetPartToExtract() == pb.TimePartConfig_TIME_PART_UNSPECIFIED {
			return errorf("%s: time_part_config.part_to_extract is required.", what)
		}
	case p.GetDateShiftConfig() != nil:
		c := p.GetDateShiftConfig()
		if c.GetUpperBoundDays() < 0 || c.GetLowerBoundDays() < 0 || c.GetUpperBoundDays() > 365250 || c.GetLowerBoundDays() > 365250 {
			return errorf("%s: upper_bound_days and lower_bound_days must be between 0 and 365250.", what)
		}
		if c.GetUpperBoundDays() == 0 && c.GetLowerBoundDays() == 0 {
			return errorf("%s: upper_bound_days or lower_bound_days is required.", what)
		}
		if c.GetCryptoKey() != nil {
			if err := validateKey(c.GetCryptoKey(), what); err != nil {
				return err
			}
			if c.GetContext() == nil {
				return errorf("%s: a date shift with crypto_key needs context.", what)
			}
		}
	case p.GetReplaceDictionaryConfig() != nil:
		if len(p.GetReplaceDictionaryConfig().GetWordList().GetWords()) == 0 {
			return errorf("%s: replace_dictionary_config.word_list is required.", what)
		}
	}
	return nil
}

// alphabet is a format-preserving encryption's alphabet.
func alphabet(c *pb.CryptoReplaceFfxFpeConfig) ([]rune, error) {
	const digits = "0123456789"
	switch {
	case c.GetCustomAlphabet() != "":
		a := []rune(c.GetCustomAlphabet())
		seen := map[rune]bool{}
		for _, r := range a {
			if r > unicode.MaxASCII || seen[r] {
				return nil, errors.New("custom_alphabet must be unique ASCII characters")
			}
			seen[r] = true
		}
		if len(a) < 2 || len(a) > 95 {
			return nil, errors.New("custom_alphabet must have 2 to 95 characters")
		}
		return a, nil
	case c.GetRadix() != 0:
		r := int(c.GetRadix())
		if r < 2 || r > 95 {
			return nil, errors.New("radix must be between 2 and 95")
		}
		all := digits + "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz~`!@#$%^&*()_-+={[}]|\\:;\"'<,>.?/ "
		return []rune(all[:r]), nil
	}
	switch c.GetCommonAlphabet() {
	case pb.CryptoReplaceFfxFpeConfig_NUMERIC:
		return []rune(digits), nil
	case pb.CryptoReplaceFfxFpeConfig_HEXADECIMAL:
		return []rune(digits + "ABCDEF"), nil
	case pb.CryptoReplaceFfxFpeConfig_UPPER_CASE_ALPHA_NUMERIC:
		return []rune(digits + "ABCDEFGHIJKLMNOPQRSTUVWXYZ"), nil
	case pb.CryptoReplaceFfxFpeConfig_ALPHA_NUMERIC:
		return []rune(digits + "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"), nil
	}
	return nil, errors.New("one of common_alphabet, custom_alphabet or radix is required")
}

// valueString is a value as text.
func valueString(v *pb.Value) string {
	switch x := v.GetType().(type) {
	case *pb.Value_StringValue:
		return x.StringValue
	case *pb.Value_IntegerValue:
		return strconv.FormatInt(x.IntegerValue, 10)
	case *pb.Value_FloatValue:
		return strconv.FormatFloat(x.FloatValue, 'g', -1, 64)
	case *pb.Value_BooleanValue:
		return strconv.FormatBool(x.BooleanValue)
	case *pb.Value_TimestampValue:
		return x.TimestampValue.AsTime().UTC().Format(time.RFC3339Nano)
	case *pb.Value_DateValue:
		d := x.DateValue
		return fmt.Sprintf("%04d-%02d-%02d", d.GetYear(), d.GetMonth(), d.GetDay())
	case *pb.Value_TimeValue:
		t := x.TimeValue
		return fmt.Sprintf("%02d:%02d:%02d", t.GetHours(), t.GetMinutes(), t.GetSeconds())
	case *pb.Value_DayOfWeekValue:
		return x.DayOfWeekValue.String()
	}
	return ""
}

func str(s string) *pb.Value { return &pb.Value{Type: &pb.Value_StringValue{StringValue: s}} }

// number is a numeric value's float.
func number(v *pb.Value) (float64, bool) {
	switch x := v.GetType().(type) {
	case *pb.Value_IntegerValue:
		return float64(x.IntegerValue), true
	case *pb.Value_FloatValue:
		return x.FloatValue, true
	}
	return 0, false
}

// compare orders a and b of one kind (a string compared with a number is
// read as a number); ok is false when they cannot be compared.
func compare(a, b *pb.Value) (int, bool) {
	if x, ok := number(a); ok {
		y, ok := number(b)
		if !ok {
			f, err := strconv.ParseFloat(valueString(b), 64)
			if err != nil {
				return 0, false
			}
			y = f
		}
		return cmpFloat(x, y), true
	}
	if _, ok := a.GetType().(*pb.Value_StringValue); ok {
		if y, ok := number(b); ok {
			x, err := strconv.ParseFloat(a.GetStringValue(), 64)
			if err != nil {
				return 0, false
			}
			return cmpFloat(x, y), true
		}
	}
	switch a.GetType().(type) {
	case *pb.Value_TimestampValue:
		if b.GetTimestampValue() == nil {
			return 0, false
		}
		return a.GetTimestampValue().AsTime().Compare(b.GetTimestampValue().AsTime()), true
	case *pb.Value_BooleanValue:
		if _, ok := b.GetType().(*pb.Value_BooleanValue); !ok {
			return 0, false
		}
		ai, bi := 0, 0
		if a.GetBooleanValue() {
			ai = 1
		}
		if b.GetBooleanValue() {
			bi = 1
		}
		return ai - bi, true
	}
	return strings.Compare(valueString(a), valueString(b)), true
}

func cmpFloat(x, y float64) int {
	switch {
	case x < y:
		return -1
	case x > y:
		return 1
	}
	return 0
}

// run is one de-identification (or re-identification) request.
type run struct {
	s       *Server
	ctx     context.Context
	reverse bool
	// transient are the request's transient keys, by name: one random key
	// per name, shared by the transformations that name it.
	transient map[string][]byte
	unwrapped map[string][]byte
	leave     bool // TransformationErrorHandling.leave_untransformed
	sums      map[string]*pb.TransformationSummary
	order     []string
	bytes     int64
}

func (r *run) key(k *pb.CryptoKey) ([]byte, error) {
	switch {
	case k.GetTransient() != nil:
		n := k.GetTransient().GetName()
		if b, ok := r.transient[n]; ok {
			return b, nil
		}
		b := make([]byte, 32)
		_, _ = rand.Read(b)
		r.transient[n] = b
		return b, nil
	case k.GetUnwrapped() != nil:
		return k.GetUnwrapped().GetKey(), nil
	case k.GetKmsWrapped() != nil:
		w := k.GetKmsWrapped()
		id := w.GetCryptoKeyName() + "\x00" + string(w.GetWrappedKey())
		if b, ok := r.unwrapped[id]; ok {
			return b, nil
		}
		if r.s.Unwrap == nil {
			return nil, status.Error(codes.FailedPrecondition, "A kms_wrapped key needs Cloud KMS: start the instance with --services kms.")
		}
		b, err := r.s.Unwrap(r.ctx, w.GetCryptoKeyName(), w.GetWrappedKey())
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "Cloud KMS could not unwrap the key with %s: %v", w.GetCryptoKeyName(), err)
		}
		r.unwrapped[id] = b
		return b, nil
	}
	return nil, errorf("crypto_key is required.")
}

// summary counts one transformation's result.
func (r *run) summary(infoType, field string, p *pb.PrimitiveTransformation, n int, err error) {
	k := infoType + "\x00" + field + "\x00" + p.String()
	if err != nil {
		k += "\x00" + err.Error()
	}
	s, ok := r.sums[k]
	if !ok {
		s = &pb.TransformationSummary{Transformation: proto.Clone(p).(*pb.PrimitiveTransformation)}
		if infoType != "" {
			s.InfoType = &pb.InfoType{Name: infoType}
		}
		if field != "" {
			s.Field = &pb.FieldId{Name: field}
		}
		res := &pb.TransformationSummary_SummaryResult{Code: pb.TransformationSummary_SUCCESS}
		if err != nil {
			res.Code = pb.TransformationSummary_ERROR
			res.Details = err.Error()
		}
		s.Results = []*pb.TransformationSummary_SummaryResult{res}
		r.sums[k] = s
		r.order = append(r.order, k)
	}
	s.Results[0].Count += int64(n)
	if err == nil {
		s.TransformedBytes += int64(n)
	}
}

// record is the row a cell is in, for a transformation's context field.
type record struct {
	headers []*pb.FieldId
	values  []*pb.Value
}

func (rc *record) field(f *pb.FieldId) *pb.Value {
	if rc == nil || f == nil {
		return nil
	}
	for i, h := range rc.headers {
		if h.GetName() == f.GetName() && i < len(rc.values) {
			return rc.values[i]
		}
	}
	return nil
}

// tweak is FFX's tweak from a context value: an integer as 8 bytes, big
// endian, then 0x01; a string as UTF-8, then 0x02 (the reference's
// CryptoReplaceFfxFpeConfig.context).
func tweak(v *pb.Value) []byte {
	if v == nil {
		return nil
	}
	if x, ok := v.GetType().(*pb.Value_IntegerValue); ok {
		return append(binary.BigEndian.AppendUint64(nil, uint64(x.IntegerValue)), 1)
	}
	return append([]byte(valueString(v)), 2)
}

// surrogate writes NAME(LENGTH):VALUE.
func surrogate(name, v string) string {
	if name == "" {
		return v
	}
	return fmt.Sprintf("%s(%d):%s", name, utf8.RuneCountInString(v), v)
}

// stripSurrogate removes a NAME(LENGTH): prefix.
func stripSurrogate(name, v string) string {
	if name == "" || !strings.HasPrefix(v, name+"(") {
		return v
	}
	if i := strings.Index(v, "):"); i > 0 {
		return v[i+2:]
	}
	return v
}

// apply transforms one value. infoType is the finding's infoType ("" for a
// whole field).
func (r *run) apply(p *pb.PrimitiveTransformation, v *pb.Value, infoType string, rc *record) (*pb.Value, error) {
	switch {
	case p.GetReplaceConfig() != nil:
		nv := p.GetReplaceConfig().GetNewValue()
		if nv == nil {
			return str(""), nil
		}
		return proto.Clone(nv).(*pb.Value), nil
	case p.GetRedactConfig() != nil:
		return str(""), nil
	case p.GetReplaceWithInfoTypeConfig() != nil:
		if infoType == "" {
			return nil, errors.New("ReplaceWithInfoTypeConfig can only be used with info_type_transformations")
		}
		return str("[" + infoType + "]"), nil
	case p.GetCharacterMaskConfig() != nil:
		return characterMask(p.GetCharacterMaskConfig(), v), nil
	case p.GetCryptoHashConfig() != nil:
		switch v.GetType().(type) {
		case *pb.Value_StringValue, *pb.Value_IntegerValue:
		default:
			return nil, errors.New("only string and integer values can be hashed")
		}
		k, err := r.key(p.GetCryptoHashConfig().GetCryptoKey())
		if err != nil {
			return nil, err
		}
		h, err := cryptoHash(k, valueString(v))
		if err != nil {
			return nil, err
		}
		return str(h), nil
	case p.GetCryptoDeterministicConfig() != nil:
		c := p.GetCryptoDeterministicConfig()
		k, err := r.key(c.GetCryptoKey())
		if err != nil {
			return nil, err
		}
		var ad []byte
		if cv := rc.field(c.GetContext()); cv != nil {
			ad = []byte(valueString(cv))
		}
		name := c.GetSurrogateInfoType().GetName()
		if r.reverse {
			raw, err := base64.StdEncoding.DecodeString(stripSurrogate(name, valueString(v)))
			if err != nil {
				return nil, errors.New("the value is not a deterministic encryption's output")
			}
			out, err := sivDecrypt(k, raw, ad)
			if err != nil {
				return nil, err
			}
			return str(string(out)), nil
		}
		out, err := sivEncrypt(k, []byte(valueString(v)), ad)
		if err != nil {
			return nil, err
		}
		return str(surrogate(name, base64.StdEncoding.EncodeToString(out))), nil
	case p.GetCryptoReplaceFfxFpeConfig() != nil:
		return r.ffx(p.GetCryptoReplaceFfxFpeConfig(), v, rc)
	case p.GetFixedSizeBucketingConfig() != nil:
		return fixedBucket(p.GetFixedSizeBucketingConfig(), v)
	case p.GetBucketingConfig() != nil:
		for _, b := range p.GetBucketingConfig().GetBuckets() {
			in := true
			if b.GetMin() != nil {
				c, ok := compare(v, b.GetMin())
				if !ok {
					return nil, fmt.Errorf("a %T value cannot be compared with bucket bounds", v.GetType())
				}
				in = c >= 0
			}
			if in && b.GetMax() != nil {
				c, ok := compare(v, b.GetMax())
				if !ok {
					return nil, fmt.Errorf("a %T value cannot be compared with bucket bounds", v.GetType())
				}
				in = c < 0
			}
			if in {
				return proto.Clone(b.GetReplacementValue()).(*pb.Value), nil
			}
		}
		return v, nil
	case p.GetTimePartConfig() != nil:
		return timePart(p.GetTimePartConfig().GetPartToExtract(), v)
	case p.GetDateShiftConfig() != nil:
		return r.dateShift(p.GetDateShiftConfig(), v, rc)
	case p.GetReplaceDictionaryConfig() != nil:
		words := p.GetReplaceDictionaryConfig().GetWordList().GetWords()
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(words))))
		return str(words[n.Int64()]), nil
	}
	return nil, errors.New("unknown transformation")
}

func characterMask(c *pb.CharacterMaskConfig, v *pb.Value) *pb.Value {
	_, isInt := v.GetType().(*pb.Value_IntegerValue)
	mc := c.GetMaskingCharacter()
	if mc == "" {
		mc = "*"
		if isInt {
			mc = "0"
		}
	}
	m, _ := utf8.DecodeRuneInString(mc)
	rs := []rune(valueString(v))
	ignored := func(x rune) bool {
		for _, ig := range c.GetCharactersToIgnore() {
			if s := ig.GetCharactersToSkip(); s != "" && strings.ContainsRune(s, x) {
				return true
			}
			switch ig.GetCommonCharactersToIgnore() {
			case pb.CharsToIgnore_NUMERIC:
				if x >= '0' && x <= '9' {
					return true
				}
			case pb.CharsToIgnore_ALPHA_UPPER_CASE:
				if x >= 'A' && x <= 'Z' {
					return true
				}
			case pb.CharsToIgnore_ALPHA_LOWER_CASE:
				if x >= 'a' && x <= 'z' {
					return true
				}
			case pb.CharsToIgnore_PUNCTUATION:
				if x < unicode.MaxASCII && unicode.IsPunct(x) || unicode.IsSymbol(x) && x < unicode.MaxASCII {
					return true
				}
			case pb.CharsToIgnore_WHITESPACE:
				if unicode.IsSpace(x) {
					return true
				}
			}
		}
		return false
	}
	var idx []int
	for i, x := range rs {
		if !ignored(x) {
			idx = append(idx, i)
		}
	}
	n := int(c.GetNumberToMask())
	switch {
	case n == 0 || n > len(idx):
		n = len(idx)
	case n < 0:
		n = max(0, len(idx)+n)
	}
	if c.GetReverseOrder() {
		idx = idx[len(idx)-n:]
	} else {
		idx = idx[:n]
	}
	for _, i := range idx {
		rs[i] = m
	}
	out := string(rs)
	if isInt {
		if n, err := strconv.ParseInt(out, 10, 64); err == nil {
			return &pb.Value{Type: &pb.Value_IntegerValue{IntegerValue: n}}
		}
	}
	return str(out)
}

func (r *run) ffx(c *pb.CryptoReplaceFfxFpeConfig, v *pb.Value, rc *record) (*pb.Value, error) {
	_, isInt := v.GetType().(*pb.Value_IntegerValue)
	switch v.GetType().(type) {
	case *pb.Value_StringValue, *pb.Value_IntegerValue:
	default:
		return nil, errors.New("format-preserving encryption applies to string and integer values")
	}
	k, err := r.key(c.GetCryptoKey())
	if err != nil {
		return nil, err
	}
	a, err := alphabet(c)
	if err != nil {
		return nil, err
	}
	pos := map[rune]int{}
	for i, x := range a {
		pos[x] = i
	}
	name := c.GetSurrogateInfoType().GetName()
	in := valueString(v)
	if r.reverse {
		in = stripSurrogate(name, in)
	}
	if in == "" {
		return v, nil
	}
	rs := []rune(in)
	if len(rs) < 2 {
		return nil, errors.New("format-preserving encryption needs at least two characters")
	}
	digits := make([]int, len(rs))
	for i, x := range rs {
		d, ok := pos[x]
		if !ok {
			return nil, fmt.Errorf("the value contains %q, which is not in the alphabet", x)
		}
		digits[i] = d
	}
	f, err := newFF1(k, len(a))
	if err != nil {
		return nil, err
	}
	out := f.crypt(digits, tweak(rc.field(c.GetContext())), r.reverse)
	res := make([]rune, len(out))
	for i, d := range out {
		res[i] = a[d]
	}
	s := string(res)
	if r.reverse {
		if isInt {
			if n, err := strconv.ParseInt(s, 10, 64); err == nil {
				return &pb.Value{Type: &pb.Value_IntegerValue{IntegerValue: n}}, nil
			}
		}
		return str(s), nil
	}
	if isInt && name == "" {
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return &pb.Value{Type: &pb.Value_IntegerValue{IntegerValue: n}}, nil
		}
	}
	return str(surrogate(name, s)), nil
}

func formatBound(f float64, v *pb.Value) string {
	if _, ok := v.GetType().(*pb.Value_IntegerValue); ok {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

func fixedBucket(c *pb.FixedSizeBucketingConfig, v *pb.Value) (*pb.Value, error) {
	x, ok := number(v)
	if !ok {
		return nil, errors.New("fixed size bucketing applies to integer and float values")
	}
	lo, _ := number(c.GetLowerBound())
	hi, _ := number(c.GetUpperBound())
	switch {
	case x < lo:
		return str("-" + formatBound(lo, c.GetLowerBound())), nil
	case x >= hi:
		return str(formatBound(hi, c.GetUpperBound()) + "+"), nil
	}
	size := c.GetBucketSize()
	k := float64(int64((x - lo) / size))
	b := lo + k*size
	e := min(b+size, hi)
	return str(formatBound(b, c.GetLowerBound()) + "-" + formatBound(e, c.GetUpperBound())), nil
}

// timeOf is a date or timestamp value's time.
func timeOf(v *pb.Value) (time.Time, bool) {
	switch x := v.GetType().(type) {
	case *pb.Value_TimestampValue:
		return x.TimestampValue.AsTime().UTC(), true
	case *pb.Value_DateValue:
		d := x.DateValue
		return time.Date(int(d.GetYear()), time.Month(d.GetMonth()), int(d.GetDay()), 0, 0, 0, 0, time.UTC), true
	}
	return time.Time{}, false
}

func intValue(n int) *pb.Value {
	return &pb.Value{Type: &pb.Value_IntegerValue{IntegerValue: int64(n)}}
}

func timePart(part pb.TimePartConfig_TimePart, v *pb.Value) (*pb.Value, error) {
	if tv := v.GetTimeValue(); tv != nil {
		if part == pb.TimePartConfig_HOUR_OF_DAY {
			return intValue(int(tv.GetHours())), nil
		}
		return nil, fmt.Errorf("%s cannot be extracted from a time of day", part)
	}
	t, ok := timeOf(v)
	if !ok {
		return nil, errors.New("time part extraction applies to date, timestamp and time of day values")
	}
	switch part {
	case pb.TimePartConfig_YEAR:
		return intValue(t.Year()), nil
	case pb.TimePartConfig_MONTH:
		return intValue(int(t.Month())), nil
	case pb.TimePartConfig_DAY_OF_MONTH:
		return intValue(t.Day()), nil
	case pb.TimePartConfig_DAY_OF_WEEK:
		wd := int(t.Weekday())
		if wd == 0 {
			wd = 7
		}
		return intValue(wd), nil
	case pb.TimePartConfig_WEEK_OF_YEAR:
		_, w := t.ISOWeek()
		return intValue(w), nil
	case pb.TimePartConfig_HOUR_OF_DAY:
		return intValue(t.Hour()), nil
	}
	return nil, fmt.Errorf("unknown time part %s", part)
}

func (r *run) dateShift(c *pb.DateShiftConfig, v *pb.Value, rc *record) (*pb.Value, error) {
	t, ok := timeOf(v)
	if !ok {
		return nil, errors.New("date shifting applies to date and timestamp values")
	}
	lo, hi := int64(c.GetLowerBoundDays()), int64(c.GetUpperBoundDays())
	span := lo + hi + 1
	var shift int64
	if c.GetCryptoKey() != nil {
		cv := rc.field(c.GetContext())
		if cv == nil {
			return nil, errors.New("the date shift's context field is missing from the record")
		}
		k, err := r.key(c.GetCryptoKey())
		if err != nil {
			return nil, err
		}
		m := hmac.New(sha256.New, k)
		m.Write([]byte(valueString(cv)))
		shift = int64(binary.BigEndian.Uint64(m.Sum(nil)[:8])%uint64(span)) - lo
	} else {
		n, _ := rand.Int(rand.Reader, big.NewInt(span))
		shift = n.Int64() - lo
	}
	t = t.AddDate(0, 0, int(shift))
	if v.GetDateValue() != nil {
		return &pb.Value{Type: &pb.Value_DateValue{DateValue: &date.Date{Year: int32(t.Year()), Month: int32(t.Month()), Day: int32(t.Day())}}}, nil
	}
	return &pb.Value{Type: &pb.Value_TimestampValue{TimestampValue: timestamppb.New(t)}}, nil
}

// transformText applies infoType transformations to the findings of text.
func (r *run) transformText(t *pb.InfoTypeTransformations, in *inspector, text, header string, rc *record) (string, error) {
	fs := in.find(text, header)
	// One transformation per span: the earliest finding, the longest first.
	var keep []finding
	end := -1
	for _, f := range fs {
		if f.start < end {
			continue
		}
		keep = append(keep, f)
		end = f.end
	}
	var b strings.Builder
	last := 0
	for _, f := range keep {
		var p *pb.PrimitiveTransformation
		for _, x := range t.GetTransformations() {
			if len(x.GetInfoTypes()) == 0 {
				p = x.GetPrimitiveTransformation()
				break
			}
			for _, it := range x.GetInfoTypes() {
				if it.GetName() == f.infoType {
					p = x.GetPrimitiveTransformation()
				}
			}
			if p != nil {
				break
			}
		}
		if p == nil {
			continue
		}
		quote := text[f.start:f.end]
		// A surrogate's finding re-identifies its value, after the prefix.
		out, err := r.apply(p, str(quote), f.infoType, rc)
		r.summary(f.infoType, "", p, len(quote), err)
		if err != nil {
			if r.leave {
				continue
			}
			return "", status.Errorf(codes.InvalidArgument, "Transformation of %s failed: %v.", f.infoType, err)
		}
		b.WriteString(text[last:f.start])
		b.WriteString(valueString(out))
		last = f.end
		r.bytes += int64(len(quote))
	}
	b.WriteString(text[last:])
	return b.String(), nil
}

// conditionHolds evaluates a record condition on a row.
func conditionHolds(c *pb.RecordCondition, rc *record) bool {
	if c == nil {
		return true
	}
	for _, cond := range c.GetExpressions().GetConditions().GetConditions() {
		v := rc.field(cond.GetField())
		if cond.GetOperator() == pb.RelationalOperator_EXISTS {
			if v == nil || v.GetType() == nil {
				return false
			}
			continue
		}
		if v == nil {
			return false
		}
		n, ok := compare(v, cond.GetValue())
		if !ok {
			return false
		}
		var holds bool
		switch cond.GetOperator() {
		case pb.RelationalOperator_EQUAL_TO:
			holds = n == 0
		case pb.RelationalOperator_NOT_EQUAL_TO:
			holds = n != 0
		case pb.RelationalOperator_GREATER_THAN:
			holds = n > 0
		case pb.RelationalOperator_LESS_THAN:
			holds = n < 0
		case pb.RelationalOperator_GREATER_THAN_OR_EQUALS:
			holds = n >= 0
		case pb.RelationalOperator_LESS_THAN_OR_EQUALS:
			holds = n <= 0
		}
		if !holds {
			return false
		}
	}
	return true
}

// transform de-identifies (or re-identifies) item with cfg.
func (r *run) transform(cfg *pb.DeidentifyConfig, in *inspector, item *pb.ContentItem) (*pb.ContentItem, error) {
	if _, err := itemCells(item); err != nil {
		return nil, err
	}
	out := proto.Clone(item).(*pb.ContentItem)
	if it := cfg.GetInfoTypeTransformations(); it != nil {
		switch {
		case out.GetTable() != nil:
			t := out.GetTable()
			for _, row := range t.GetRows() {
				rc := &record{headers: t.GetHeaders(), values: row.GetValues()}
				for c, v := range row.GetValues() {
					text := valueString(v)
					res, err := r.transformText(it, in, text, t.GetHeaders()[c].GetName(), rc)
					if err != nil {
						return nil, err
					}
					if res != text {
						row.Values[c] = str(res)
					}
				}
			}
		case out.GetByteItem() != nil:
			res, err := r.transformText(it, in, string(out.GetByteItem().GetData()), "", nil)
			if err != nil {
				return nil, err
			}
			out.GetByteItem().Data = []byte(res)
		default:
			res, err := r.transformText(it, in, out.GetValue(), "", nil)
			if err != nil {
				return nil, err
			}
			out.DataItem = &pb.ContentItem_Value{Value: res}
		}
		return out, nil
	}
	rt := cfg.GetRecordTransformations()
	t := out.GetTable()
	if t == nil {
		return nil, errorf("record_transformations need a table item.")
	}
	col := map[string]int{}
	for i, h := range t.GetHeaders() {
		col[h.GetName()] = i
	}
	var rows []*pb.Table_Row
	for _, row := range t.GetRows() {
		orig := &record{headers: t.GetHeaders(), values: append([]*pb.Value(nil), row.GetValues()...)}
		suppressed := false
		for _, s := range rt.GetRecordSuppressions() {
			if conditionHolds(s.GetCondition(), orig) {
				suppressed = true
				break
			}
		}
		if suppressed {
			continue
		}
		for _, ft := range rt.GetFieldTransformations() {
			if !conditionHolds(ft.GetCondition(), orig) {
				continue
			}
			for _, f := range ft.GetFields() {
				c, ok := col[f.GetName()]
				if !ok {
					continue
				}
				v := row.GetValues()[c]
				if p := ft.GetPrimitiveTransformation(); p != nil {
					if s, ok := v.GetType().(*pb.Value_StringValue); ok && s.StringValue == "" {
						continue
					}
					nv, err := r.apply(p, v, "", orig)
					r.summary("", f.GetName(), p, len(valueString(v)), err)
					if err != nil {
						if r.leave {
							continue
						}
						return nil, status.Errorf(codes.InvalidArgument, "Transformation of field %s failed: %v.", f.GetName(), err)
					}
					r.bytes += int64(len(valueString(v)))
					row.Values[c] = nv
					continue
				}
				text := valueString(v)
				res, err := r.transformText(ft.GetInfoTypeTransformations(), in, text, f.GetName(), orig)
				if err != nil {
					return nil, err
				}
				if res != text {
					row.Values[c] = str(res)
				}
			}
		}
		rows = append(rows, row)
	}
	t.Rows = rows
	return out, nil
}

func (r *run) overview() *pb.TransformationOverview {
	o := &pb.TransformationOverview{TransformedBytes: r.bytes}
	for _, k := range r.order {
		o.TransformationSummaries = append(o.TransformationSummaries, r.sums[k])
	}
	return o
}

func (s *Server) newRun(ctx context.Context, cfg *pb.DeidentifyConfig, reverse bool) *run {
	return &run{s: s, ctx: ctx, reverse: reverse, transient: map[string][]byte{}, unwrapped: map[string][]byte{},
		leave: cfg.GetTransformationErrorHandling().GetLeaveUntransformed() != nil, sums: map[string]*pb.TransformationSummary{}}
}

// deidentifyConfig is the request's config, or its template's: a config
// in the request overrides the template's.
func (s *Server) deidentifyConfig(templateName string, cfg *pb.DeidentifyConfig, what string) (*pb.DeidentifyConfig, error) {
	if cfg != nil {
		return cfg, nil
	}
	if templateName == "" {
		return nil, errorf("%s_config or %s_template_name is required.", what, what)
	}
	t := &pb.DeidentifyTemplate{}
	if err := s.get(deidKind, templateName, t); err != nil {
		return nil, err
	}
	return t.GetDeidentifyConfig(), nil
}

// DeidentifyContent de-identifies a content item.
func (s *Server) DeidentifyContent(ctx context.Context, req *pb.DeidentifyContentRequest) (*pb.DeidentifyContentResponse, error) {
	if _, err := parseParent(req.GetParent()); err != nil {
		return nil, err
	}
	cfg, err := s.deidentifyConfig(req.GetDeidentifyTemplateName(), req.GetDeidentifyConfig(), "deidentify")
	if err != nil {
		return nil, err
	}
	if err := validateDeidentifyConfig(cfg, false); err != nil {
		return nil, err
	}
	icfg, err := s.inspectConfig(req.GetInspectTemplateName(), req.GetInspectConfig())
	if err != nil {
		return nil, err
	}
	in, err := compileInspect(icfg)
	if err != nil {
		return nil, err
	}
	r := s.newRun(ctx, cfg, false)
	item, err := r.transform(cfg, in, req.GetItem())
	if err != nil {
		return nil, err
	}
	return &pb.DeidentifyContentResponse{Item: item, Overview: r.overview()}, nil
}

// ReidentifyContent reverses CryptoReplaceFfxFpeConfig and
// CryptoDeterministicConfig.
func (s *Server) ReidentifyContent(ctx context.Context, req *pb.ReidentifyContentRequest) (*pb.ReidentifyContentResponse, error) {
	if _, err := parseParent(req.GetParent()); err != nil {
		return nil, err
	}
	cfg, err := s.deidentifyConfig(req.GetReidentifyTemplateName(), req.GetReidentifyConfig(), "reidentify")
	if err != nil {
		return nil, err
	}
	if err := validateDeidentifyConfig(cfg, true); err != nil {
		return nil, err
	}
	icfg, err := s.inspectConfig(req.GetInspectTemplateName(), req.GetInspectConfig())
	if err != nil {
		return nil, err
	}
	if cfg.GetInfoTypeTransformations() != nil {
		// Text is re-identified at its surrogates, which the inspect
		// config's surrogate custom infoTypes find.
		hasSurrogate := false
		for _, ct := range icfg.GetCustomInfoTypes() {
			if ct.GetSurrogateType() != nil {
				hasSurrogate = true
			}
		}
		if !hasSurrogate {
			return nil, errorf("Re-identifying with info_type_transformations needs an inspect_config with a surrogate_type custom infoType.")
		}
		icfg = proto.Clone(icfg).(*pb.InspectConfig)
		icfg.InfoTypes = nil
		icfg.ExcludeInfoTypes = true
	}
	in, err := compileInspect(icfg)
	if err != nil {
		return nil, err
	}
	r := s.newRun(ctx, cfg, true)
	item, err := r.transform(cfg, in, req.GetItem())
	if err != nil {
		return nil, err
	}
	return &pb.ReidentifyContentResponse{Item: item, Overview: r.overview()}, nil
}
