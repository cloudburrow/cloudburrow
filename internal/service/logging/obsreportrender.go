package logging

// A report's rendering (#2771): the dashboard snapshot a report took at
// creation, laid out as its layout places its widgets, over the report's
// time window, as an HTML document, a PNG image or a PDF document. Each
// widget shows its title, its kind and what it charts (its queries, or a
// text widget's content); legends are listed when renderingOptions
// includes them, and the widgets of a collapsed group are shown only when
// collapsibleGroupsExpanded is set. Google's own rendering (its look and
// its drawn charts) is UNVERIFIED (re-read 2026-12-13: no page shows a
// report).

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"strings"
	"time"

	"cloud.google.com/go/monitoring/dashboard/apiv1/dashboardpb"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/mailsink"
)

// reportTile is one widget as a report places it: its cell in a grid of
// cols columns (x, y, w, h in cells).
type reportTile struct {
	Title, Kind string
	Lines       []string
	X, Y, W, H  int
	Hidden      bool // in a collapsed group
}

// reportLayout is a dashboard's widgets placed on a grid.
type reportLayout struct {
	Title, Layout string
	Cols          int
	Tiles         []reportTile
}

// widgetKind is the widget's content's name: "XY chart", "Scorecard".
func widgetKind(w *dashboardpb.Widget) string {
	m := w.ProtoReflect()
	od := m.Descriptor().Oneofs().ByName("content")
	if od == nil {
		return "Widget"
	}
	fd := m.WhichOneof(od)
	if fd == nil {
		return "Widget"
	}
	words := strings.Split(string(fd.Name()), "_")
	for i, s := range words {
		switch s {
		case "xy":
			words[i] = "XY"
		default:
			if i == 0 {
				words[i] = strings.ToUpper(s[:1]) + s[1:]
			}
		}
	}
	return strings.Join(words, " ")
}

// widgetLines are what a widget charts: its queries and, with legends,
// their legend templates; a text widget's content.
func widgetLines(w *dashboardpb.Widget, legends bool) []string {
	if t := w.GetText(); t != nil {
		return strings.Split(strings.TrimSpace(t.GetContent()), "\n")
	}
	var out []string
	var walk func(m protoreflect.Message)
	walk = func(m protoreflect.Message) {
		m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
			switch {
			case fd.Kind() == protoreflect.StringKind && !fd.IsList():
				switch fd.Name() {
				case "filter", "time_series_query_language", "prometheus_query", "sql":
					out = append(out, "Query: "+v.String())
				case "legend_template":
					if legends {
						out = append(out, "Legend: "+v.String())
					}
				}
			case fd.Kind() == protoreflect.MessageKind && fd.IsList():
				l := v.List()
				for i := 0; i < l.Len(); i++ {
					walk(l.Get(i).Message())
				}
			case fd.Kind() == protoreflect.MessageKind && !fd.IsMap():
				walk(v.Message())
			}
			return true
		})
	}
	walk(w.ProtoReflect())
	return out
}

// layoutReport places a dashboard's widgets.
func layoutReport(d *dashboardpb.Dashboard, opts RenderingOptions) reportLayout {
	out := reportLayout{Title: d.GetDisplayName(), Cols: 12}
	if out.Title == "" {
		out.Title = d.GetName()
	}
	tile := func(w *dashboardpb.Widget, x, y, wd, h int) reportTile {
		t := reportTile{Title: w.GetTitle(), Kind: widgetKind(w), Lines: widgetLines(w, opts.LegendsIncluded), X: x, Y: y, W: max(wd, 1), H: max(h, 1)}
		if t.Title == "" {
			t.Title = "(untitled)"
		}
		return t
	}
	switch l := d.GetLayout().(type) {
	case *dashboardpb.Dashboard_GridLayout:
		out.Layout = "Grid"
		cols := int(l.GridLayout.GetColumns())
		if cols <= 0 {
			cols = 2
		}
		out.Cols = cols
		for i, w := range l.GridLayout.GetWidgets() {
			out.Tiles = append(out.Tiles, tile(w, i%cols, i/cols, 1, 1))
		}
	case *dashboardpb.Dashboard_MosaicLayout:
		out.Layout = "Mosaic"
		if c := int(l.MosaicLayout.GetColumns()); c > 0 {
			out.Cols = c
		} else {
			out.Cols = 48
		}
		// A collapsed group hides the tiles below it, within its height.
		type span struct{ y0, y1 int }
		var collapsed []span
		for _, t := range l.MosaicLayout.GetTiles() {
			if g := t.GetWidget().GetCollapsibleGroup(); g != nil && g.GetCollapsed() && !opts.CollapsibleGroupsExpanded {
				collapsed = append(collapsed, span{int(t.GetYPos()), int(t.GetYPos() + t.GetHeight())})
			}
		}
		for _, t := range l.MosaicLayout.GetTiles() {
			rt := tile(t.GetWidget(), int(t.GetXPos()), int(t.GetYPos()), int(t.GetWidth()), int(t.GetHeight()))
			if t.GetWidget().GetCollapsibleGroup() == nil {
				for _, s := range collapsed {
					if rt.Y >= s.y0 && rt.Y < s.y1 {
						rt.Hidden = true
					}
				}
			}
			out.Tiles = append(out.Tiles, rt)
		}
	case *dashboardpb.Dashboard_RowLayout:
		out.Layout = "Rows"
		for y, r := range l.RowLayout.GetRows() {
			ws := r.GetWidgets()
			for x, w := range ws {
				out.Tiles = append(out.Tiles, tile(w, x*out.Cols/len(ws), y, out.Cols/len(ws), 1))
			}
		}
	case *dashboardpb.Dashboard_ColumnLayout:
		out.Layout = "Columns"
		cs := l.ColumnLayout.GetColumns()
		for x, c := range cs {
			for y, w := range c.GetWidgets() {
				out.Tiles = append(out.Tiles, tile(w, x*out.Cols/len(cs), y, out.Cols/len(cs), 1))
			}
		}
	default:
		out.Layout = "Empty"
	}
	return out
}

// RenderReport renders a report's dashboard snapshot at now: the attached
// file, and the email's subject and text.
func RenderReport(r Report, snapshot json.RawMessage, now time.Time) (mailsink.Attachment, string, string, error) {
	d := &dashboardpb.Dashboard{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(snapshot, d); err != nil {
		return mailsink.Attachment{}, "", "", apierror.Internal(err, "the report's dashboard snapshot")
	}
	opts := RenderingOptions{}
	if r.RenderingOptions != nil {
		opts = *r.RenderingOptions
	}
	window := DefaultReportWindow
	if r.TimeWindow != "" {
		if w, err := parseReportWindow(r.TimeWindow); err == nil {
			window = w
		}
	}
	lay := layoutReport(d, opts)
	from, to := now.Add(-window).UTC(), now.UTC()
	period := from.Format("2006-01-02 15:04 UTC") + " to " + to.Format("2006-01-02 15:04 UTC")
	name := r.DisplayName
	if name == "" {
		name = r.Name[strings.LastIndex(r.Name, "/")+1:]
	}
	subject := "Cloud Observability report: " + name
	text := fmt.Sprintf("Your report %s of the dashboard %s, for %s, is attached (%s).\n\nReport: %s\nDashboard: %s\n",
		name, lay.Title, period, reportTypeOrDefault(r.ReportType), r.Name, r.Dashboard)
	if r.Description != "" {
		text += "\n" + r.Description + "\n"
	}
	att := mailsink.Attachment{Name: ReportFileName(r)}
	switch reportTypeOrDefault(r.ReportType) {
	case ReportTypeHTML:
		att.ContentType, att.Data = "text/html; charset=utf-8", renderReportHTML(lay, name, period)
	case ReportTypePNG:
		b, err := renderReportPNG(lay, name, period)
		if err != nil {
			return mailsink.Attachment{}, "", "", apierror.Internal(err, "rendering the report")
		}
		att.ContentType, att.Data = "image/png", b
	default:
		att.ContentType, att.Data = "application/pdf", renderReportPDF(lay, name, period)
	}
	att.Size = len(att.Data)
	return att, subject, text, nil
}

func renderReportHTML(l reportLayout, name, period string) []byte {
	var b strings.Builder
	e := html.EscapeString
	fmt.Fprintf(&b, "<!doctype html>\n<html lang=\"en\"><head><meta charset=\"utf-8\"><title>%s</title>\n", e(name))
	b.WriteString("<style>body{font-family:Roboto,Arial,sans-serif;margin:24px;color:#202124}h1{font-size:22px;margin:0}" +
		".period{color:#5f6368;margin:4px 0 16px}.grid{display:grid;gap:8px}" +
		".tile{border:1px solid #dadce0;border-radius:8px;padding:12px;overflow:hidden}.kind{color:#5f6368;font-size:12px}" +
		"h2{font-size:15px;margin:0 0 4px}pre{white-space:pre-wrap;font-size:12px;margin:4px 0 0}</style></head><body>\n")
	fmt.Fprintf(&b, "<h1>%s</h1>\n<p class=\"period\">Dashboard %s &middot; %s layout &middot; %s</p>\n", e(name), e(l.Title), e(l.Layout), e(period))
	fmt.Fprintf(&b, "<div class=\"grid\" style=\"grid-template-columns:repeat(%d,1fr)\">\n", l.Cols)
	for _, t := range l.Tiles {
		if t.Hidden {
			continue
		}
		fmt.Fprintf(&b, "<section class=\"tile\" style=\"grid-column:%d / span %d;grid-row:%d / span %d\"><h2>%s</h2><div class=\"kind\">%s</div>",
			t.X+1, t.W, t.Y+1, t.H, e(t.Title), e(t.Kind))
		if len(t.Lines) > 0 {
			fmt.Fprintf(&b, "<pre>%s</pre>", e(strings.Join(t.Lines, "\n")))
		}
		b.WriteString("</section>\n")
	}
	if len(l.Tiles) == 0 {
		b.WriteString("<p>This dashboard has no widgets.</p>\n")
	}
	b.WriteString("</div></body></html>\n")
	return []byte(b.String())
}

// renderReportPNG draws the tiles on a 1200-pixel-wide page.
func renderReportPNG(l reportLayout, name, period string) ([]byte, error) {
	const width, top, pad = 1200, 64, 16
	cell := float64(width-2*pad) / float64(l.Cols)
	rowH := 160
	if l.Layout == "Mosaic" {
		rowH = int(cell)
		if rowH < 24 {
			rowH = 24
		}
	}
	bottom := 0
	for _, t := range l.Tiles {
		if !t.Hidden && (t.Y+t.H)*rowH > bottom {
			bottom = (t.Y + t.H) * rowH
		}
	}
	height := top + bottom + pad
	if height < top+48 {
		height = top + 48
	}
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(img, img.Bounds(), &image.Uniform{color.White}, image.Point{}, draw.Src)
	ink := color.RGBA{0x20, 0x21, 0x24, 0xff}
	grey := color.RGBA{0x5f, 0x63, 0x68, 0xff}
	line := color.RGBA{0xda, 0xdc, 0xe0, 0xff}
	write := func(x, y int, s string, c color.Color, maxW int) {
		face := basicfont.Face7x13
		if maxW > 0 && len(s)*7 > maxW {
			n := max(maxW/7-1, 0)
			if n < len(s) {
				s = s[:n] + "~"
			}
		}
		dr := font.Drawer{Dst: img, Src: &image.Uniform{c}, Face: face, Dot: fixed.P(x, y)}
		dr.DrawString(s)
	}
	write(pad, 24, asciiOnly(name), ink, width-2*pad)
	write(pad, 44, asciiOnly("Dashboard "+l.Title+" - "+period), grey, width-2*pad)
	if len(l.Tiles) == 0 {
		write(pad, top+20, "This dashboard has no widgets.", grey, 0)
	}
	for _, t := range l.Tiles {
		if t.Hidden {
			continue
		}
		x0 := pad + int(float64(t.X)*cell)
		x1 := pad + int(float64(t.X+t.W)*cell) - 4
		y0 := top + t.Y*rowH
		y1 := y0 + t.H*rowH - 4
		for x := x0; x <= x1; x++ {
			img.Set(x, y0, line)
			img.Set(x, y1, line)
		}
		for y := y0; y <= y1; y++ {
			img.Set(x0, y, line)
			img.Set(x1, y, line)
		}
		w := x1 - x0 - 12
		y := y0 + 18
		write(x0+6, y, asciiOnly(t.Title), ink, w)
		y += 16
		if y < y1 {
			write(x0+6, y, t.Kind, grey, w)
		}
		for _, s := range t.Lines {
			y += 15
			if y >= y1-2 {
				break
			}
			write(x0+6, y, asciiOnly(s), ink, w)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// asciiOnly keeps what the fonts draw: printable ASCII, '?' for the rest.
func asciiOnly(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e {
			return '?'
		}
		return r
	}, s)
}

// renderReportPDF writes a PDF 1.4 document of the report: its title and
// period, then each widget's title, kind and lines, 50 lines a page, in
// Helvetica.
func renderReportPDF(l reportLayout, name, period string) []byte {
	type ln struct {
		text string
		size int
	}
	lines := []ln{{name, 18}, {"Dashboard " + l.Title + " - " + l.Layout + " layout - " + period, 10}, {"", 10}}
	for _, t := range l.Tiles {
		if t.Hidden {
			continue
		}
		lines = append(lines, ln{t.Title + " (" + t.Kind + ")", 12})
		for _, s := range t.Lines {
			lines = append(lines, ln{"    " + s, 9})
		}
		lines = append(lines, ln{"", 9})
	}
	if len(l.Tiles) == 0 {
		lines = append(lines, ln{"This dashboard has no widgets.", 10})
	}
	esc := strings.NewReplacer(`\`, `\\`, "(", `\(`, ")", `\)`)
	const perPage = 50
	var pages []string
	for i := 0; i < len(lines); i += perPage {
		var c strings.Builder
		y := 800
		for _, x := range lines[i:min(i+perPage, len(lines))] {
			s := asciiOnly(x.text)
			if len(s) > 110 {
				s = s[:109] + "~"
			}
			fmt.Fprintf(&c, "BT /F1 %d Tf 40 %d Td (%s) Tj ET\n", x.size, y, esc.Replace(s))
			y -= x.size + 5
		}
		pages = append(pages, c.String())
	}
	// Objects: 1 catalog, 2 pages, 3 font, then a page and its content
	// stream for each page.
	var objs []string
	kids := make([]string, len(pages))
	for i := range pages {
		kids[i] = fmt.Sprintf("%d 0 R", 4+2*i)
	}
	objs = append(objs, "<< /Type /Catalog /Pages 2 0 R >>",
		fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(pages)),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>")
	for i, c := range pages {
		objs = append(objs,
			fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 3 0 R >> >> /Contents %d 0 R >>", 5+2*i),
			fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(c), c))
	}
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")
	offsets := make([]int, len(objs))
	for i, o := range objs {
		offsets[i] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, off := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	return b.Bytes()
}
