package dlp

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	pb "cloud.google.com/go/dlp/apiv2/dlppb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Content limits, as Google's template help text and reference give them:
// a content request's item at most 0.5 MiB, a table at most 50,000 cells
// (Stream_DLP_GCS_Text_to_BigQuery's batchSize help), and an
// InspectContent's findings at most 3,000 (InspectConfig.limits).
const (
	maxItemBytes          = 512 * 1024
	maxTableCells         = 50000
	maxFindingsPerRequest = 3000
)

func unimplementedInfoType(name string) error {
	return status.Errorf(codes.Unimplemented, "The built-in infoType %s is not detected by CloudBurrow (#3042); the detected built-in infoTypes are %s. A custom infoType (regex or word list) can stand in for it.",
		name, strings.Join(DetectorNames(), ", "))
}

// finding is a detected span of a text.
type finding struct {
	infoType   string
	start, end int // byte offsets
	likelihood pb.Likelihood
	// excluded marks an EXCLUSION_TYPE_EXCLUDE custom infoType's finding,
	// which rules see but results omit.
	excluded bool
}

// source is a compiled infoType detector: a built-in, a custom regex, a
// word list or a surrogate.
type source struct {
	name      string
	find      func(text string) []match
	hotwords  []hotword // the custom infoType's own detection rules
	excludeIt bool
}

type hotword struct {
	re            *regexp.Regexp
	groups        []int32
	before, after int
	fixed         pb.Likelihood
	relative      int32
}

type exclusion struct {
	matching   pb.MatchingType
	words      []string
	re         *regexp.Regexp
	infoTypes  map[string]bool
	byHotword  *hotword
	hasHotword bool
}

type ruleSet struct {
	infoTypes  map[string]bool
	hotwords   []hotword
	exclusions []exclusion
}

// inspector is a compiled InspectConfig.
type inspector struct {
	sources       []source
	rules         []ruleSet
	minLikelihood pb.Likelihood
	perType       map[string]pb.Likelihood
	maxPerRequest int
	maxPerType    map[string]int
	maxPerOther   int
	includeQuote  bool
}

func compileRegex(r *pb.CustomInfoType_Regex, what string) (*regexp.Regexp, error) {
	if r.GetPattern() == "" {
		return nil, errorf("%s: the regex pattern is empty.", what)
	}
	re, err := regexp.Compile(r.GetPattern())
	if err != nil {
		return nil, errorf("%s: invalid regex %q: %v.", what, r.GetPattern(), err)
	}
	for _, g := range r.GetGroupIndexes() {
		if g < 0 || int(g) > re.NumSubexp() {
			return nil, errorf("%s: group index %d is out of range for %q.", what, g, r.GetPattern())
		}
	}
	return re, nil
}

func compileHotword(r *pb.CustomInfoType_DetectionRule_HotwordRule, what string) (hotword, error) {
	re, err := compileRegex(r.GetHotwordRegex(), what+" hotword_rule")
	if err != nil {
		return hotword{}, err
	}
	h := hotword{re: re, groups: r.GetHotwordRegex().GetGroupIndexes(),
		before: int(r.GetProximity().GetWindowBefore()), after: int(r.GetProximity().GetWindowAfter())}
	adj := r.GetLikelihoodAdjustment()
	switch {
	case adj.GetFixedLikelihood() != pb.Likelihood_LIKELIHOOD_UNSPECIFIED:
		h.fixed = adj.GetFixedLikelihood()
	case adj.GetRelativeLikelihood() != 0:
		h.relative = adj.GetRelativeLikelihood()
	default:
		return hotword{}, errorf("%s hotword_rule: likelihood_adjustment is required.", what)
	}
	return h, nil
}

// regexFinder finds re's matches, or the groups listed.
func regexFinder(re *regexp.Regexp, groups []int32, l pb.Likelihood) func(string) []match {
	return func(text string) []match {
		var out []match
		for _, m := range re.FindAllStringSubmatchIndex(text, -1) {
			if len(groups) == 0 {
				if m[1] > m[0] {
					out = append(out, match{m[0], m[1], l})
				}
				continue
			}
			for _, g := range groups {
				s, e := m[2*g], m[2*g+1]
				if s >= 0 && e > s {
					out = append(out, match{s, e, l})
				}
			}
		}
		return out
	}
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// wordFinder finds the words and phrases of a word list, ignoring case,
// on word boundaries where the word begins or ends with a letter or digit.
func wordFinder(words []string, l pb.Likelihood) func(string) []match {
	return func(text string) []match {
		lower := strings.ToLower(text)
		var out []match
		for _, w := range words {
			w = strings.ToLower(strings.TrimSpace(w))
			if w == "" {
				continue
			}
			for off := 0; ; {
				i := strings.Index(lower[off:], w)
				if i < 0 {
					break
				}
				s, e := off+i, off+i+len(w)
				off = s + 1
				first, _ := utf8.DecodeRuneInString(w)
				last, _ := utf8.DecodeLastRuneInString(w)
				if isWordRune(first) && s > 0 {
					if r, _ := utf8.DecodeLastRuneInString(lower[:s]); isWordRune(r) {
						continue
					}
				}
				if isWordRune(last) && e < len(lower) {
					if r, _ := utf8.DecodeRuneInString(lower[e:]); isWordRune(r) {
						continue
					}
				}
				out = append(out, match{s, e, l})
			}
		}
		return out
	}
}

// surrogateFinder finds a surrogate written as NAME(LENGTH):SURROGATE, its
// length in characters.
func surrogateFinder(name string) func(string) []match {
	re := regexp.MustCompile(regexp.QuoteMeta(name) + `\((\d+)\):`)
	return func(text string) []match {
		var out []match
		for _, m := range re.FindAllStringSubmatchIndex(text, -1) {
			var n int
			if _, err := fmt.Sscanf(text[m[2]:m[3]], "%d", &n); err != nil || n <= 0 {
				continue
			}
			e := m[1]
			for i := 0; i < n && e < len(text); i++ {
				_, sz := utf8.DecodeRuneInString(text[e:])
				e += sz
			}
			out = append(out, match{m[0], e, pb.Likelihood_VERY_LIKELY})
		}
		return out
	}
}

func likelihoodOr(l, def pb.Likelihood) pb.Likelihood {
	if l == pb.Likelihood_LIKELIHOOD_UNSPECIFIED {
		return def
	}
	return l
}

// compileInspect checks and compiles an InspectConfig. A nil config is
// the default: every detected built-in infoType ("the system may
// automatically choose a default list of detectors").
func compileInspect(c *pb.InspectConfig) (*inspector, error) {
	in := &inspector{minLikelihood: likelihoodOr(c.GetMinLikelihood(), pb.Likelihood_POSSIBLE), perType: map[string]pb.Likelihood{},
		maxPerType: map[string]int{}, includeQuote: c.GetIncludeQuote(), maxPerRequest: maxFindingsPerRequest}
	seen := map[string]bool{}
	for _, it := range c.GetInfoTypes() {
		n := it.GetName()
		if n == "" {
			return nil, errorf("info_types: an infoType's name is empty.")
		}
		if err := builtinStatus(n); err != nil {
			return nil, err
		}
		if !seen[n] {
			seen[n] = true
			in.sources = append(in.sources, source{name: n, find: Detectors[n].find})
		}
	}
	for i, ct := range c.GetCustomInfoTypes() {
		n := ct.GetInfoType().GetName()
		what := fmt.Sprintf("custom_info_types[%d]", i)
		if n == "" {
			return nil, errorf("%s: info_type.name is required.", what)
		}
		if seen[n] {
			return nil, errorf("%s: the infoType %s is listed more than once.", what, n)
		}
		seen[n] = true
		l := likelihoodOr(ct.GetLikelihood(), pb.Likelihood_VERY_LIKELY)
		src := source{name: n, excludeIt: ct.GetExclusionType() == pb.CustomInfoType_EXCLUSION_TYPE_EXCLUDE}
		switch {
		case ct.GetRegex() != nil:
			re, err := compileRegex(ct.GetRegex(), what)
			if err != nil {
				return nil, err
			}
			src.find = regexFinder(re, ct.GetRegex().GetGroupIndexes(), l)
		case ct.GetDictionary() != nil:
			if ct.GetDictionary().GetCloudStoragePath() != nil {
				return nil, status.Errorf(codes.Unimplemented, "%s: a dictionary read from Cloud Storage is not implemented by CloudBurrow (#3042); use word_list.", what)
			}
			if len(ct.GetDictionary().GetWordList().GetWords()) == 0 {
				return nil, errorf("%s: the dictionary's word_list is empty.", what)
			}
			src.find = wordFinder(ct.GetDictionary().GetWordList().GetWords(), l)
		case ct.GetSurrogateType() != nil:
			src.find = surrogateFinder(n)
		case ct.GetStoredType() != nil:
			return nil, status.Errorf(codes.Unimplemented, "%s: stored infoTypes are not implemented by CloudBurrow (#3042).", what)
		default:
			return nil, status.Errorf(codes.Unimplemented, "%s: this kind of custom infoType is not implemented by CloudBurrow (#3042).", what)
		}
		for j, r := range ct.GetDetectionRules() {
			h, err := compileHotword(r.GetHotwordRule(), fmt.Sprintf("%s.detection_rules[%d]", what, j))
			if err != nil {
				return nil, err
			}
			src.hotwords = append(src.hotwords, h)
		}
		in.sources = append(in.sources, src)
	}
	if len(c.GetInfoTypes()) == 0 && !c.GetExcludeInfoTypes() {
		// The default detectors, after the custom ones.
		for _, n := range DetectorNames() {
			if !seen[n] {
				in.sources = append(in.sources, source{name: n, find: Detectors[n].find})
			}
		}
	}
	for _, p := range c.GetMinLikelihoodPerInfoType() {
		in.perType[p.GetInfoType().GetName()] = p.GetMinLikelihood()
	}
	for i, rs := range c.GetRuleSet() {
		what := fmt.Sprintf("rule_set[%d]", i)
		set := ruleSet{infoTypes: map[string]bool{}}
		if len(rs.GetInfoTypes()) == 0 {
			return nil, errorf("%s: info_types is required.", what)
		}
		for _, it := range rs.GetInfoTypes() {
			set.infoTypes[it.GetName()] = true
		}
		for j, r := range rs.GetRules() {
			rw := fmt.Sprintf("%s.rules[%d]", what, j)
			switch {
			case r.GetHotwordRule() != nil:
				h, err := compileHotword(r.GetHotwordRule(), rw)
				if err != nil {
					return nil, err
				}
				set.hotwords = append(set.hotwords, h)
			case r.GetExclusionRule() != nil:
				x, err := compileExclusion(r.GetExclusionRule(), rw)
				if err != nil {
					return nil, err
				}
				set.exclusions = append(set.exclusions, x)
			default:
				return nil, errorf("%s: a rule needs hotword_rule or exclusion_rule.", rw)
			}
		}
		in.rules = append(in.rules, set)
	}
	lim := c.GetLimits()
	if n := int(lim.GetMaxFindingsPerRequest()); n > 0 && n < in.maxPerRequest {
		in.maxPerRequest = n
	}
	for _, l := range lim.GetMaxFindingsPerInfoType() {
		if l.GetInfoType() == nil {
			in.maxPerOther = int(l.GetMaxFindings())
		} else {
			in.maxPerType[l.GetInfoType().GetName()] = int(l.GetMaxFindings())
		}
	}
	if len(c.GetContentOptions()) > 0 {
		for _, o := range c.GetContentOptions() {
			if o == pb.ContentOption_CONTENT_IMAGE {
				return nil, status.Error(codes.Unimplemented, "content_options CONTENT_IMAGE is not implemented by CloudBurrow (#3042).")
			}
		}
	}
	return in, nil
}

func compileExclusion(r *pb.ExclusionRule, what string) (exclusion, error) {
	x := exclusion{matching: r.GetMatchingType()}
	if x.matching == pb.MatchingType_MATCHING_TYPE_UNSPECIFIED {
		return x, errorf("%s exclusion_rule: matching_type is required.", what)
	}
	switch {
	case r.GetDictionary() != nil:
		if r.GetDictionary().GetCloudStoragePath() != nil {
			return x, status.Errorf(codes.Unimplemented, "%s: a dictionary read from Cloud Storage is not implemented by CloudBurrow (#3042); use word_list.", what)
		}
		for _, w := range r.GetDictionary().GetWordList().GetWords() {
			x.words = append(x.words, strings.ToLower(w))
		}
	case r.GetRegex() != nil:
		re, err := compileRegex(r.GetRegex(), what+" exclusion_rule")
		if err != nil {
			return x, err
		}
		x.re = re
	case r.GetExcludeInfoTypes() != nil:
		x.infoTypes = map[string]bool{}
		for _, it := range r.GetExcludeInfoTypes().GetInfoTypes() {
			x.infoTypes[it.GetName()] = true
		}
	case r.GetExcludeByHotword() != nil:
		re, err := compileRegex(r.GetExcludeByHotword().GetHotwordRegex(), what+" exclude_by_hotword")
		if err != nil {
			return x, err
		}
		p := r.GetExcludeByHotword().GetProximity()
		x.byHotword = &hotword{re: re, groups: r.GetExcludeByHotword().GetHotwordRegex().GetGroupIndexes(),
			before: int(p.GetWindowBefore()), after: int(p.GetWindowAfter())}
		x.hasHotword = true
	default:
		return x, errorf("%s exclusion_rule: one of dictionary, regex, exclude_info_types or exclude_by_hotword is required.", what)
	}
	return x, nil
}

// window is the text within before characters before [s,e) and after
// characters after it, and the header of the cell's column.
func window(text string, s, e, before, after int) (string, string) {
	b := s
	for i := 0; i < before && b > 0; i++ {
		_, sz := utf8.DecodeLastRuneInString(text[:b])
		b -= sz
	}
	a := e
	for i := 0; i < after && a < len(text); i++ {
		_, sz := utf8.DecodeRuneInString(text[a:])
		a += sz
	}
	return text[b:s], text[e:a]
}

func (h hotword) found(text, header string, f finding) bool {
	pre, post := window(text, f.start, f.end, h.before, h.after)
	// A table cell's hotwords are also looked for in its column's name.
	for _, t := range []string{pre, post, header} {
		if t != "" && h.re.MatchString(t) {
			return true
		}
	}
	return false
}

func (h hotword) adjust(l pb.Likelihood) pb.Likelihood {
	if h.fixed != pb.Likelihood_LIKELIHOOD_UNSPECIFIED {
		return h.fixed
	}
	n := int32(l) + h.relative
	return pb.Likelihood(max(int32(pb.Likelihood_VERY_UNLIKELY), min(int32(pb.Likelihood_VERY_LIKELY), n)))
}

func (x exclusion) excludes(text, header string, f finding, all []finding) bool {
	quote := text[f.start:f.end]
	switch {
	case x.words != nil:
		full, any := false, false
		lq := strings.ToLower(quote)
		for _, w := range x.words {
			if lq == w {
				full = true
			}
			if len(wordFinder([]string{w}, 0)(quote)) > 0 {
				any = true
			}
		}
		switch x.matching {
		case pb.MatchingType_MATCHING_TYPE_FULL_MATCH:
			return full
		case pb.MatchingType_MATCHING_TYPE_PARTIAL_MATCH:
			return any
		case pb.MatchingType_MATCHING_TYPE_INVERSE_MATCH:
			return !any
		}
	case x.re != nil:
		switch x.matching {
		case pb.MatchingType_MATCHING_TYPE_FULL_MATCH:
			loc := x.re.FindStringIndex(quote)
			return loc != nil && loc[0] == 0 && loc[1] == len(quote)
		case pb.MatchingType_MATCHING_TYPE_PARTIAL_MATCH:
			return x.re.MatchString(quote)
		case pb.MatchingType_MATCHING_TYPE_INVERSE_MATCH:
			return !x.re.MatchString(quote)
		}
	case x.infoTypes != nil:
		inside, intersects := false, false
		for _, o := range all {
			if !x.infoTypes[o.infoType] || o == f {
				continue
			}
			if o.start <= f.start && f.end <= o.end {
				inside = true
			}
			if o.start < f.end && f.start < o.end {
				intersects = true
			}
		}
		switch x.matching {
		case pb.MatchingType_MATCHING_TYPE_FULL_MATCH:
			return inside
		case pb.MatchingType_MATCHING_TYPE_PARTIAL_MATCH:
			return intersects
		case pb.MatchingType_MATCHING_TYPE_INVERSE_MATCH:
			return !intersects
		}
	case x.hasHotword:
		return x.byHotword.found(text, header, f)
	}
	return false
}

// find runs the detectors and rules over text, header being its column's
// name in a table. It returns the findings at or above the minimum
// likelihood, ordered by position, before limits.
func (in *inspector) find(text, header string) []finding {
	var all []finding
	for _, src := range in.sources {
		for _, m := range src.find(text) {
			f := finding{infoType: src.name, start: m.start, end: m.end, likelihood: m.likelihood, excluded: src.excludeIt}
			for _, h := range src.hotwords {
				if h.found(text, header, f) {
					f.likelihood = h.adjust(f.likelihood)
				}
			}
			all = append(all, f)
		}
	}
	var out []finding
	for _, f := range all {
		drop := false
		for _, rs := range in.rules {
			if !rs.infoTypes[f.infoType] {
				continue
			}
			for _, h := range rs.hotwords {
				if h.found(text, header, f) {
					f.likelihood = h.adjust(f.likelihood)
				}
			}
			for _, x := range rs.exclusions {
				if x.excludes(text, header, f, all) {
					drop = true
				}
			}
		}
		if drop || f.excluded {
			continue
		}
		minL := in.minLikelihood
		if l, ok := in.perType[f.infoType]; ok && l != pb.Likelihood_LIKELIHOOD_UNSPECIFIED {
			minL = l
		}
		if f.likelihood < minL {
			continue
		}
		out = append(out, f)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].start != out[j].start {
			return out[i].start < out[j].start
		}
		return out[i].end > out[j].end
	})
	return out
}

// item is a content item's text cells: one for a value or text bytes,
// one per cell for a table.
type cell struct {
	row, col int // -1 for a value
	header   string
	text     string
}

func itemCells(it *pb.ContentItem) ([]cell, error) {
	if it == nil {
		return nil, errorf("item is required.")
	}
	if proto.Size(it) > maxItemBytes {
		return nil, errorf("The content item is %d bytes; the limit is %d bytes (0.5 MB).", proto.Size(it), maxItemBytes)
	}
	switch {
	case it.GetTable() != nil:
		t := it.GetTable()
		if n := len(t.GetRows()) * len(t.GetHeaders()); n > maxTableCells {
			return nil, errorf("The table has %d cells; the limit is %d.", n, maxTableCells)
		}
		var out []cell
		for r, row := range t.GetRows() {
			if len(row.GetValues()) != len(t.GetHeaders()) {
				return nil, errorf("Row %d has %d values, but the table has %d headers.", r, len(row.GetValues()), len(t.GetHeaders()))
			}
			for c, v := range row.GetValues() {
				out = append(out, cell{row: r, col: c, header: t.GetHeaders()[c].GetName(), text: valueString(v)})
			}
		}
		return out, nil
	case it.GetByteItem() != nil:
		switch it.GetByteItem().GetType() {
		case pb.ByteContentItem_TEXT_UTF8, pb.ByteContentItem_BYTES_TYPE_UNSPECIFIED, pb.ByteContentItem_CSV, pb.ByteContentItem_TSV:
			return []cell{{row: -1, col: -1, text: string(it.GetByteItem().GetData())}}, nil
		}
		return nil, status.Errorf(codes.Unimplemented, "byte_item of type %s is not implemented by CloudBurrow (#3042); text, CSV and TSV are.", it.GetByteItem().GetType())
	default:
		return []cell{{row: -1, col: -1, text: it.GetValue()}}, nil
	}
}

// InspectContent finds sensitive data in a content item.
func (s *Server) InspectContent(ctx context.Context, req *pb.InspectContentRequest) (*pb.InspectContentResponse, error) {
	if _, err := parseParent(req.GetParent()); err != nil {
		return nil, err
	}
	cfg, err := s.inspectConfig(req.GetInspectTemplateName(), req.GetInspectConfig())
	if err != nil {
		return nil, err
	}
	in, err := compileInspect(cfg)
	if err != nil {
		return nil, err
	}
	cells, err := itemCells(req.GetItem())
	if err != nil {
		return nil, err
	}
	res := &pb.InspectResult{}
	perType := map[string]int{}
	now := timestamppb.New(s.now().UTC())
	var headers []*pb.FieldId
	if t := req.GetItem().GetTable(); t != nil {
		headers = t.GetHeaders()
	}
	for _, c := range cells {
		for _, f := range in.find(c.text, c.header) {
			if len(res.Findings) >= in.maxPerRequest {
				res.FindingsTruncated = true
				break
			}
			limit, ok := in.maxPerType[f.infoType]
			if !ok {
				limit = in.maxPerOther
			}
			if limit > 0 && perType[f.infoType] >= limit {
				continue
			}
			perType[f.infoType]++
			res.Findings = append(res.Findings, toFinding(c, f, in.includeQuote, now, headers))
		}
	}
	return &pb.InspectContentResponse{Result: res}, nil
}

func toFinding(c cell, f finding, quote bool, now *timestamppb.Timestamp, headers []*pb.FieldId) *pb.Finding {
	out := &pb.Finding{InfoType: &pb.InfoType{Name: f.infoType}, Likelihood: f.likelihood, CreateTime: now,
		Location: &pb.Location{
			ByteRange:      &pb.Range{Start: int64(f.start), End: int64(f.end)},
			CodepointRange: &pb.Range{Start: int64(utf8.RuneCountInString(c.text[:f.start])), End: int64(utf8.RuneCountInString(c.text[:f.end]))},
		}}
	if quote {
		out.Quote = c.text[f.start:f.end]
	}
	if c.row >= 0 {
		out.Location.ContentLocations = []*pb.ContentLocation{{Location: &pb.ContentLocation_RecordLocation{RecordLocation: &pb.RecordLocation{
			FieldId:       proto.Clone(headers[c.col]).(*pb.FieldId),
			TableLocation: &pb.TableLocation{RowIndex: int64(c.row)},
		}}}}
	}
	return out
}

// inspectConfig is the request's config over its template's: a config
// given in the request overrides the template's.
func (s *Server) inspectConfig(templateName string, cfg *pb.InspectConfig) (*pb.InspectConfig, error) {
	if templateName == "" {
		return cfg, nil
	}
	t := &pb.InspectTemplate{}
	if err := s.get(inspectKind, templateName, t); err != nil {
		return nil, err
	}
	base := proto.Clone(t.GetInspectConfig()).(*pb.InspectConfig)
	if base == nil {
		base = &pb.InspectConfig{}
	}
	if cfg != nil {
		proto.Merge(base, cfg)
	}
	return base, nil
}

// ListInfoTypes lists the built-in infoTypes CloudBurrow detects.
func (s *Server) ListInfoTypes(_ context.Context, req *pb.ListInfoTypesRequest) (*pb.ListInfoTypesResponse, error) {
	if p := req.GetParent(); p != "" && !strings.HasPrefix(p, "locations/") && !strings.Contains(p, "/locations/") {
		return nil, errorf("Invalid parent %q: it must be locations/LOCATION_ID.", p)
	}
	switch f := strings.ReplaceAll(req.GetFilter(), " ", ""); f {
	case "", "supported_by=INSPECT", "supportedBy=INSPECT":
	case "supported_by=RISK_ANALYSIS", "supportedBy=RISK_ANALYSIS":
		return &pb.ListInfoTypesResponse{}, nil
	default:
		return nil, errorf("Invalid filter %q: supported filters are supported_by=INSPECT and supported_by=RISK_ANALYSIS.", req.GetFilter())
	}
	out := &pb.ListInfoTypesResponse{}
	for _, n := range DetectorNames() {
		d := Detectors[n]
		out.InfoTypes = append(out.InfoTypes, &pb.InfoTypeDescription{Name: n, DisplayName: d.display, Description: d.description,
			Example: d.example, SupportedBy: []pb.InfoTypeSupportedBy{pb.InfoTypeSupportedBy_INSPECT}})
	}
	return out, nil
}
