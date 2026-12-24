// Package console serves CloudBurrow's local web console.
//
// The console is a **view**, not a second system. Every resource it shows is
// read through the same surfaces an SDK client uses, so a bucket created with
// the Go client appears here and one created here is visible to the client.
// Keeping a store of its own would give CloudBurrow two answers to the same
// question, and the one the developer saw would be whichever they happened to
// ask.
//
// The backend layer here is deliberately thin: it exists because a browser
// cannot speak gRPC or hold cluster credentials, not to add behaviour. Nothing
// in it decides anything a service would decide differently.
package console

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/browsersession"
	"github.com/cloudburrow/cloudburrow/internal/byoc"
	"github.com/cloudburrow/cloudburrow/internal/emulatorbuild"
	"github.com/cloudburrow/cloudburrow/internal/hfmodels"
	"github.com/cloudburrow/cloudburrow/internal/hostguard"
	"github.com/cloudburrow/cloudburrow/internal/modelgarden"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

//go:embed assets
var assets embed.FS

// Resource is one item on a list screen.
//
// It is deliberately generic: the console renders tables, and a per-service
// shape for each would multiply the backend without changing what a table
// draws. Service-specific detail lives in Fields.
type Resource struct {
	// Name is the resource's own name, as its API reports it.
	Name string `json:"name"`
	// Status is a short state word, or empty when the resource has no state.
	Status string `json:"status,omitempty"`
	// Fields are additional columns, rendered in the order Columns gives.
	Fields map[string]string `json:"fields,omitempty"`
	// Link is the detail route, or empty when there is no detail screen.
	Link string `json:"link,omitempty"`
	// Opens is the resource path this row leads to, when the listing's own
	// rule does not cover it.
	//
	// A bucket's Objects section mixes folders, which open, with objects,
	// which do not — so openability is per row there, while a listing whose
	// rows all open says so once with RowsOpenable.
	Opens []string `json:"opens,omitempty"`
	// Absent marks a row that stands for something that does not exist in
	// its own right but is listed so what is under it stays reachable: a
	// Firestore document with no fields whose subcollections do (#875). It
	// is drawn in italics, as Google's console draws it, and opens like any
	// other row.
	Absent bool `json:"absent,omitempty"`
	// CellLinks make a column's value a link to another page of the same
	// service: Spanner's Lock insights' Sample lock requests has a View
	// transactions link a row, which opens Transaction insights filtered
	// to the row's column (#2388 round 3).
	CellLinks map[string]CellLink `json:"cellLinks,omitempty"`
	// Actions are the operations available on this resource.
	Actions []Action `json:"actions,omitempty"`
	// ActsOn is the path this row's actions address, when it is not the
	// page's path followed by the row's name.
	//
	// A Bigtable table's page lists its rows and its column families, and a
	// row key can be any string — a family's name included — so a family's
	// actions cannot be addressed as [table, family] without meaning a row
	// as well (#797).
	ActsOn []string `json:"actsOn,omitempty"`
	// Target is the path this row's Actions are performed at, when it is
	// neither its name (a list screen's row) nor the page's path plus its
	// name (a row inside a resource page). A soft-deleted bucket or object is
	// named by its generation as well as its name, and a row of either
	// carries the path that says both (#789), which the provider's
	// DetailActions and ActAt read.
	Target []string `json:"target,omitempty"`
	// Object is the path of the stored object this row is, for a provider
	// that implements ObjectStore: the row offers download, preview and
	// delete for it.
	Object []string `json:"object,omitempty"`
	// Selectable lets a row of a resource page's listing be checked for the
	// listing's SelectActions without being an Object: a key's versions,
	// checked for Disable, Enable, Destroy and Restore (#1851); and a list
	// screen's row its selection actions take (SelectionLister): a build
	// awaiting approval, which History's Approve takes with the others
	// checked (#1854).
	Selectable bool `json:"selectable,omitempty"`
	// Size and ContentType describe an Object row, so the page offers a
	// preview only where the server would give one.
	Size        int64  `json:"size,omitempty"`
	ContentType string `json:"contentType,omitempty"`
	// Info is the info panel's tabs for this row beyond its columns: Google's
	// Spanner Instances list opens a checked instance's Labels tab, where
	// its labels are added, updated and deleted (#1859).
	Info []InfoTab `json:"info,omitempty"`
	// Children are rows listed under this one, behind an arrow beside its
	// name: a Bigtable table's replications, one per cluster with its
	// replication state ("Click the arrow next to the table ID to expand
	// a list of replications of the table", #2027). They carry the
	// listing's columns, have no actions, and are not counted, filtered or
	// paged on their own.
	Children []Resource `json:"children,omitempty"`
	// Panel is a side panel a link on the row opens, its text the panel's
	// Label: Google's Vulnerabilities rows link View or View Fixed, which
	// open the Vulnerability details panel (#2066).
	Panel *SidePanel `json:"panel,omitempty"`
	// Withheld draws the row's Edit ("edit") or Delete ("delete") menu
	// item disabled with the reason given, where the provider offers it on
	// other rows: Google's Logs Storage greys out Edit bucket and Delete
	// bucket on _Required, and Log Router the _Required sink's (#2108).
	Withheld map[string]string `json:"withheld,omitempty"`
}

// SidePanel is a panel drawn at the side of the page, over the info
// panel's place, holding what the provider gives: Google's repository
// Setup Instructions and a vulnerability's Vulnerability details (#2066).
// It changes nothing, so it is never sent anywhere.
type SidePanel struct {
	// Label is the button or link that opens it; Title heads it.
	Label string `json:"label"`
	Title string `json:"title"`
	// Intro is a line under the title.
	Intro string `json:"intro,omitempty"`
	// Text is preformatted text, such as commands, and Copy the label of
	// the button that copies it.
	Text string `json:"text,omitempty"`
	Copy string `json:"copy,omitempty"`
	// Groups are headed label/value pairs.
	Groups []PropertyGroup `json:"groups,omitempty"`
	// Tables are headed tables: the File location(s) table.
	Tables []PanelTable `json:"tables,omitempty"`
}

// PanelTable is one table of a SidePanel.
type PanelTable struct {
	Title   string     `json:"title"`
	Columns []string   `json:"columns"`
	Rows    [][]string `json:"rows"`
}

// InfoTab is one tab of the info panel for a row (Resource.Info).
type InfoTab struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	// Properties are what the tab shows; Empty is what it says when there
	// are none ("No labels").
	Properties []Property `json:"properties,omitempty"`
	Empty      string     `json:"empty,omitempty"`
	// Form, when set, is an action drawn in the tab itself, its fields
	// prefilled, performed at the row's Target and saved with its Submit
	// label. The page's DetailActions at that path must offer it (the
	// server checks), marked Linked so it is not also a page button.
	Form *Action `json:"form,omitempty"`
	// Permissions draws the tab as the row's IAM policy, read and changed
	// through the provider's PolicyEditor at the row's Target (or its
	// name): Google's Pub/Sub Topics list, "select the topics ... If the
	// info panel is hidden, click Show info panel. In the Permissions tab,
	// click Add principal" (#1847). With several rows checked, Add principal
	// grants the role on each of them.
	Permissions bool `json:"permissions,omitempty"`
}

// CellLink is a link drawn in a row's column (Resource.CellLinks): the
// resource path it opens and the query parameters it adds (a tab, a
// section's filter).
type CellLink struct {
	Opens []string          `json:"opens"`
	Query map[string]string `json:"query,omitempty"`
}

// Listing is a page of resources.
type Listing struct {
	// Columns names the Fields keys to render, in order.
	Columns []string `json:"columns"`
	// NameColumn labels the first column, which always carries Resource.Name.
	// Empty means "Name".
	//
	// It exists because a screen whose primary key is not called a name ended
	// up with two columns headed "Name": the implicit one and a field of the
	// same label. The screen decides what its identifier is called.
	NameColumn string `json:"nameColumn,omitempty"`
	// NameAfter, when set, is the data column the name column is drawn
	// after, for a list whose Google columns do not begin with the name:
	// Cloud Run functions' leads with Environment, then Name (#1853).
	// Empty, or a column not on screen, draws the name first.
	NameAfter string `json:"nameAfter,omitempty"`
	// HiddenColumns are the Columns off until the viewer turns them on in
	// Column display options, as Google's Key inventory hides EKM via VPC
	// connection by default (#1851).
	HiddenColumns []string `json:"hiddenColumns,omitempty"`
	// TableTitle heads the table, and names it, where Google's page titles
	// its table apart from the page: Audit Logs' "Data Access audit logs
	// configuration" (#1864). Empty draws no heading.
	TableTitle string `json:"tableTitle,omitempty"`
	// Noun is the plural word for these resources, used in the filter and the
	// empty state. Empty falls back to the screen's title, which reads badly
	// when the title is not a noun for the rows — "Filter resource manager".
	Noun  string     `json:"noun,omitempty"`
	Items []Resource `json:"items"`
	// Total is the number of resources before paging.
	Total int `json:"total"`
	// Unavailable, when set, means the service could not be reached. It is
	// distinct from an empty list: a developer shown an empty table for a
	// broken backend goes looking for a bug in their own code.
	Unavailable string `json:"unavailable,omitempty"`
	// Prompt means the screen needs something from the user before it can
	// show anything — a project, most often.
	//
	// It is deliberately not Unavailable. "Choose a project" is a
	// precondition, not a failure, and rendering it as a red error taught the
	// user that a working instance was broken. The distinction is the same one
	// the empty state makes: nothing here yet is not the same as cannot read.
	Prompt string `json:"prompt,omitempty"`
	// RowsOpenable declares that each row has a level below it, so the client
	// renders the name as a link into the next path segment.
	//
	// Declared rather than assumed: a listing whose rows open and one whose
	// rows do not look identical from the client's side, and guessing wrong
	// either hides a level or offers a link that 501s.
	RowsOpenable bool `json:"rowsOpenable,omitempty"`
	// ChildNoun is the plural word for the rows' Children, which names
	// each row's expand arrow ("Show replications of orders").
	ChildNoun string `json:"childNoun,omitempty"`
	// RefreshSeconds, when set, draws an Auto-refresh switch over the
	// table, on at first, that reloads it every so many seconds: AlloyDB's
	// Active queries view refreshes every 60 seconds unless Auto-refresh
	// is turned off (#2353).
	RefreshSeconds int `json:"refreshSeconds,omitempty"`
	// SectionPicker, on a detail section's listing, is a list drawn over
	// its rows whose choice travels as the section filter sfilter.<Key>
	// (SectionFilter reads it), the Default left out of the address:
	// AlloyDB's advanced query insights dashboard has its time range
	// (#2353), one Key shared by its tabs.
	SectionPicker *Scope `json:"sectionPicker,omitempty"`
	// AlwaysStatus declares that this listing has a status column even when no
	// row currently carries one.
	//
	// The client used to infer the column from the rows it happened to
	// receive, so a column appeared and disappeared as the data changed — and
	// a sort applied to it was silently lost on the next refresh. Whether a
	// listing has a status is a property of the listing, which only the
	// provider knows.
	AlwaysStatus bool `json:"alwaysStatus,omitempty"`
	// Note carries a caveat about what the listing actually shows — for
	// instance that a filter the screen offers is not honoured by the
	// backend. A screen that silently ignores a filter is lying about what
	// the rows are.
	Note string `json:"note,omitempty"`
	// ServerFilter, when set, gives the list screen a filter box whose text
	// the backend evaluates in the service's own filter syntax (#1228), as
	// opposed to the table's client-side search over the rows it has.
	ServerFilter *ServerFilter `json:"serverFilter,omitempty"`
	// Cursor is the token that fetches the rows after these.
	//
	// Every content listing stopped at a fixed limit and said "there may be
	// more", which is a wall with a label on it: the two-hundred-and-first row
	// was unreachable from the console at all. A provider that can continue a
	// read returns the token to continue it with; one that cannot leaves this
	// empty and keeps saying so, which is at least honest.
	//
	// Opaque to the client, and meaningful only to the provider that issued it:
	// a row offset for SQL, a document id for Firestore, a datastore cursor, a
	// row key for Bigtable.
	Cursor string `json:"cursor,omitempty"`
	// More reports that the cursor will return something. Separate from Cursor
	// being non-empty because a provider can only know it has reached the end by
	// asking for one row more than it shows, and a client should not have to
	// fetch a page to find out it is empty.
	More bool `json:"more,omitempty"`
	// SelectActions are actions on the page's own path that take the rows
	// selected in this listing (#790): Compose takes the objects checked in a
	// bucket. Rows carrying Object are the ones that can be selected, and each
	// action's SelectionField is prefilled with their object names, one per
	// line, in the order they were checked. The server checks the action
	// against the page's DetailActions like any other.
	SelectActions []Action `json:"selectActions,omitempty"`
	// SelectMarked says that only rows marked Selectable can be checked on
	// this list screen (a SelectionLister's, #1854: History's builds awaiting
	// approval), where a top-level list's own SelectActions take any row
	// (#1864: Roles' Create role from selection). The server sets it.
	SelectMarked bool `json:"selectMarked,omitempty"`
	// InfoOnSelect gives each row a checkbox that opens the info panel on the
	// row it checks, as Google's Spanner Instances list does: "Select the
	// checkbox for the instance. The Info panel appears" (#1859).
	InfoOnSelect bool `json:"infoOnSelect,omitempty"`
	// PermissionsButton gives each row a checkbox and the list a
	// Permissions button that opens the info panel's Permissions tab on the
	// checked rows, as Google's VM instances list does: "For a VM instance,
	// click Permissions" (#2125). The rows carry that tab in their Info.
	PermissionsButton bool `json:"permissionsButton,omitempty"`
	// Actions are the list screen's own actions, on no existing resource,
	// drawn beside Create (ListActor, #1289). The server sets them.
	Actions []Action `json:"actions,omitempty"`
	// Summary is what a list screen says about its scope before its rows,
	// drawn as headed cards above the table: the Cloud Storage Settings
	// screen names the project's service account over its HMAC keys (#792).
	Summary []PropertyGroup `json:"summary,omitempty"`
	// SummaryOnly draws the screen as its Summary cards alone, with no
	// table, as Google's Cloud Build Dashboard is a card per trigger
	// (#1854). With no card, the screen's empty state shows.
	SummaryOnly bool `json:"summaryOnly,omitempty"`
	// CardFilter, on a SummaryOnly screen, is the label of a box over its
	// cards that narrows them to those whose PropertyGroup.Filter holds
	// what is typed: Google's Cloud Build Dashboard has "Filter triggers"
	// by source, name or description (#1854).
	CardFilter string `json:"cardFilter,omitempty"`
	// OptionalColumns are Columns a viewer has not chosen yet: drawn only
	// once turned on in the column selector, as Google's History adds
	// Trigger description and Artifacts with it (#1854).
	OptionalColumns []string `json:"optionalColumns,omitempty"`
	// Scope is the picker a Scoper's list screen draws above its rows: the
	// Bigtable instance whose tables these are (#1360).
	Scope *Scope `json:"scope,omitempty"`
	// Filters are pickers drawn after Scope that narrow the rows, each
	// in a query parameter of its own, as Google's Datastore Entities
	// page has Namespace and Kind (#1846). A Filterer's screens carry
	// them on every request; choosing one clears those after it.
	Filters []*Scope `json:"filters,omitempty"`
	// CheckTree, when set, is the list's filter in place of the shared
	// filter bar: a tree of checkboxes, each group's children under it, as
	// Google's Kubernetes Engine Object Browser filters by API group and
	// Resource Kind (#2070). A row is shown while its Column value's group
	// and its ChildColumn value are both checked; every box starts checked.
	CheckTree *CheckTree `json:"checkTree,omitempty"`
	// Tabs, when set, draw the list screen as tabs, as Google's Cloud
	// Storage Settings page has Project access and Interoperability (#1843):
	// the tab whose ID is ListTab holds the rows, with the screen's create
	// and actions, and any other shows Summary. Only ID, Label, Note and
	// Groups of each are read: a tab with Groups draws them in place of
	// Summary, and the list tab draws its Groups over its rows (#1924).
	Tabs    []Section `json:"tabs,omitempty"`
	ListTab string    `json:"listTab,omitempty"`
	// Text is what an action's answer says before its rows, kept as it
	// came, line breaks and all: the text Document AI's Upload test
	// document extracted, the transcript Speech-to-Text's Transcribe
	// recognised (#1930).
	Text string `json:"text,omitempty"`
	// Pages are an action's answer drawn as page images, each with boxes
	// over it, beside its text and rows: Document AI's Upload test
	// document draws the layout it found on the document (#1930).
	Pages []ResultPage `json:"pages,omitempty"`
	// ColumnTypes are a query result's column types, by column name, as
	// BigQuery names them (STRING, INTEGER, TIMESTAMP, …; REPEATED for an
	// array), for the results' chart: Log Analytics' (#2021).
	ColumnTypes map[string]string `json:"columnTypes,omitempty"`
	// Sorts are the listing's Sort menu, and Menus its filter menus,
	// drawn over the rows of a page's tab (#2071): Secure Source
	// Manager's Issues and Pull requests tabs. The first sort is the
	// order the rows came in.
	Sorts []ListSort `json:"sorts,omitempty"`
	Menus []ListMenu `json:"menus,omitempty"`
	// Open, on an action's answer, is a console route the page goes to
	// instead of showing the answer in a dialog: Document AI's Upload test
	// document opens its analysis page, as Google's opens the layout
	// parser analysis page (#2084).
	Open string `json:"open,omitempty"`
}

// ResultPage is one page image of an action's answer, and its boxes.
type ResultPage struct {
	// Label names the page for a screen reader: "Page 1".
	Label string `json:"label"`
	// Image is the page as a data: URL.
	Image  string      `json:"image"`
	Width  int         `json:"width"`
	Height int         `json:"height"`
	Boxes  []ResultBox `json:"boxes,omitempty"`
}

// ResultBox is a box over a page image, in fractions of its size, tied to
// the answer's row of the same Row (its Resource.Name), which it lights up
// and is lit up by.
type ResultBox struct {
	Row  string  `json:"row"`
	Kind string  `json:"kind"`
	X    float64 `json:"x"`
	Y    float64 `json:"y"`
	W    float64 `json:"w"`
	H    float64 `json:"h"`
}

// Provider reads live state for one service.
//
// Implementations call the service's own API rather than reaching into a
// store, which is what keeps the console a view.
// ServerFilter is a list screen's filter box: the filter in force, the
// syntax it takes, and why it was refused when it was.
type ServerFilter struct {
	// Value is the filter the rows were listed with; empty is none.
	Value string `json:"value"`
	// Placeholder is an example filter.
	Placeholder string `json:"placeholder,omitempty"`
	// Help names the syntax.
	Help string `json:"help,omitempty"`
	// Error is the backend's refusal of Value; the rows are then empty.
	Error string `json:"error,omitempty"`
	// Label names the box; empty is "Filter". A section's box (a
	// listing in a Detail's Sections) is labelled as Google labels it:
	// Dataform's Files pane searches with "Type to search" (#1868).
	Label string `json:"label,omitempty"`
}

// sectionFilterPrefix starts the query parameter that carries one detail
// section's server filter: sfilter.files=TEXT is the Files section's.
const sectionFilterPrefix = "sfilter."

type sectionFiltersKey struct{}

// withSectionFilters keeps a detail request's section filters, one per
// section ID, for the provider's Detail to read with SectionFilter.
func withSectionFilters(ctx context.Context, q url.Values) context.Context {
	m := map[string]string{}
	for k, v := range q {
		if id, ok := strings.CutPrefix(k, sectionFilterPrefix); ok && id != "" && len(v) > 0 {
			m[id] = strings.TrimSpace(v[0])
		}
	}
	if len(m) == 0 {
		return ctx
	}
	return context.WithValue(ctx, sectionFiltersKey{}, m)
}

// WithSectionFilter is ctx carrying value as section id's server filter,
// as a detail request with sfilter.ID=value does.
func WithSectionFilter(ctx context.Context, id, value string) context.Context {
	return withSectionFilters(ctx, url.Values{sectionFilterPrefix + id: {value}})
}

// SectionFilter is the server filter the page sent for the detail
// section id, empty for none (#1868). A section that reads it sets its
// listing's ServerFilter, which draws the section's filter box; the
// page sends the box's text back as sfilter.ID.
func SectionFilter(ctx context.Context, id string) string {
	m, _ := ctx.Value(sectionFiltersKey{}).(map[string]string)
	return m[id]
}

// sectionPickPrefix starts the query parameter that carries a detail
// section picker's choice: spick.range=6h (Section.Pickers).
const sectionPickPrefix = "spick."

type sectionPicksKey struct{}

// withSectionPicks keeps a detail request's section picker choices.
func withSectionPicks(ctx context.Context, q url.Values) context.Context {
	m := map[string]string{}
	for k, v := range q {
		if key, ok := strings.CutPrefix(k, sectionPickPrefix); ok && key != "" && len(v) > 0 {
			m[key] = strings.TrimSpace(v[0])
		}
	}
	if len(m) == 0 {
		return ctx
	}
	return context.WithValue(ctx, sectionPicksKey{}, m)
}

// WithSectionPick is ctx carrying value as the section picker key's
// choice, as a detail request with spick.KEY=value does.
func WithSectionPick(ctx context.Context, key, value string) context.Context {
	m := map[string]string{}
	if prev, ok := ctx.Value(sectionPicksKey{}).(map[string]string); ok {
		for k, v := range prev {
			m[k] = v
		}
	}
	m[key] = value
	return context.WithValue(ctx, sectionPicksKey{}, m)
}

// SectionPick is the choice the page sent for the section picker key,
// empty for its default.
func SectionPick(ctx context.Context, key string) string {
	m, _ := ctx.Value(sectionPicksKey{}).(map[string]string)
	return m[key]
}

// FilterLister is a provider whose list screen takes a filter the service
// evaluates (#1228). handleResources calls it instead of List, with the
// screen's filter text, empty for none; it reports the filter on
// Listing.ServerFilter.
type FilterLister interface {
	ListFiltered(ctx context.Context, project, filter string) (Listing, error)
}

type Provider interface {
	// ID is the URL segment and navigation key, e.g. "storage".
	ID() string
	// Title is the screen name, matching the console page it mirrors.
	Title() string
	// List returns the resources in a project.
	List(ctx context.Context, project string) (Listing, error)
}

// Field describes one input on a create form.
//
// The form is described by the backend rather than hard-coded in the client
// so that a field only ever appears when the service behind it can actually
// accept it — a form offering something the API refuses is the working-looking
// control the parity specification forbids.
// Link is a document a Field names: its label and its https URL.
// SubmitCount is an Action's submit label by how many of its checkboxes
// named Prefix... are checked: None with none, One with one, and Many
// with more, its "%d" the count.
type SubmitCount struct {
	Prefix string `json:"prefix"`
	None   string `json:"none"`
	One    string `json:"one"`
	Many   string `json:"many"`
}

// ConditionalOptions are a select's options while When holds
// (Field.OptionsWhen).
type ConditionalOptions struct {
	When    string   `json:"when"`
	Options []string `json:"options"`
}

type Link struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

type Field struct {
	Name  string `json:"name"`
	Label string `json:"label"`
	// Type is the control, such as text, textarea, checkbox, select, map or
	// schema. A "hidden" field has no control: its Default is sent back as it
	// came, so the backend can refuse a change when what the form was drawn
	// from has changed since (#923). An action whose fields are all hidden is
	// still performed on click. A "file" field (FileFieldType) is a file
	// chosen in the browser: its action is sent with the file to POST
	// /api/actions/{service}/upload, and the provider is a FileActor (#999).
	Type     string `json:"type"`
	Required bool   `json:"required,omitempty"`
	Help     string `json:"help,omitempty"`
	// Pattern is the constraint the API itself enforces, so the form refuses
	// what the API would refuse rather than letting a round trip do it.
	Pattern string `json:"pattern,omitempty"`
	Default string `json:"default,omitempty"`
	// Section groups the field under a heading. A form whose fields carry no
	// section renders as one ungrouped block, which is what a two-field form
	// should look like.
	Section string `json:"section,omitempty"`
	// Tab, inside a Section, puts the field on one tab of that section's
	// tab strip, as Google's Create service page holds Container(s),
	// Variables & Secrets, Volumes, Networking and Security as tabs under
	// "Containers, Volumes, Networking, Security" (#1852). The section's
	// fields with no Tab are drawn above the strip.
	Tab string `json:"tab,omitempty"`
	// Subsection, inside a Section, draws the consecutive fields naming it
	// as one titled group (a fieldset with its legend), with
	// SubsectionNote, given on its first field, under the title: Google's
	// Create an instance has Shielded VM inside its Security pane, "Turn
	// on all settings for the most secure configuration." over its three
	// checkboxes (#2181).
	Subsection     string `json:"subsection,omitempty"`
	SubsectionNote string `json:"subsectionNote,omitempty"`
	// Immutable marks a field shown for context and refused on submit. An
	// edit form that hides a resource's identity makes the operator guess
	// which resource they are editing; one that accepts a change to it lies,
	// because the API will not apply it.
	Immutable bool `json:"immutable,omitempty"`
	// Confirm, on a checkbox, is what checking it puts at risk: a submit
	// with it checked asks for confirmation first, naming this, and the
	// value of the field ConfirmWith names must be typed back. Replacing an
	// existing object is the case (#790): the form refuses to overwrite by
	// default, and choosing to is a destructive act of its own.
	Confirm     string `json:"confirm,omitempty"`
	ConfirmWith string `json:"confirmWith,omitempty"`
	// ConfirmValue, on a radio or select field with Confirm, is the choice
	// that asks first: a submit with it chosen opens a prompt naming
	// Confirm under ConfirmTitle, ended by Confirm with nothing typed, as
	// Cloud KMS's Disable autokey asks after Submit (#2053).
	ConfirmValue string `json:"confirmValue,omitempty"`
	ConfirmTitle string `json:"confirmTitle,omitempty"`
	// ConfirmButton is that prompt's button where Google's is not
	// Confirm: AlloyDB's "Changes require restart" ends in Confirm and
	// restart (#2353).
	ConfirmButton string `json:"confirmButton,omitempty"`
	// Options are the values a "select" field offers, in order; its value is
	// one of them. A bucket notification's topic is chosen from the
	// project's topics this way (#791), so the form cannot name one that
	// does not exist.
	Options []string `json:"options,omitempty"`
	// OptionLabels names an option where its value is not what the
	// console shows, on a "select" or a "radio": Manage traffic's LATEST is
	// "Latest healthy revision" (#1852), Cloud SQL's POSTGRES_17 is
	// "PostgreSQL 17" (#1860), and BigQuery's Region list shows
	// "us-central1 (Iowa)" and submits us-central1 (#1861).
	OptionLabels map[string]string `json:"optionLabels,omitempty"`
	// OptionsWhen, on a "select", are the options it offers while other
	// fields hold values, each condition in ShowWhen's form ("region=a|b",
	// joined by "&"); the first that holds wins, else Options. A choice no
	// longer offered moves to the first that is. Create private pool's
	// Series and Machine type offer the chosen region's (#2073).
	OptionsWhen []ConditionalOptions `json:"optionsWhen,omitempty"`
	// Follows and Templates, on a "sourcefiles" field (Google's inline
	// source editor, #1852), name the select field whose choice picks the
	// files the editor starts with, and those files by choice: a function's
	// runtime and its sample source. A "sourcefiles" field's value is a JSON
	// object of file name to contents.
	//
	// A "workflowsource" field is a workflow's source, YAML or JSON, in
	// an editor that highlights its syntax and draws the graph of its
	// steps beside it, as Google's Workflows editor does (#2004). Its
	// value is the source text.
	Follows   string                       `json:"follows,omitempty"`
	Templates map[string]map[string]string `json:"templates,omitempty"`
	// Completions, on a text or textarea field, are the words Ctrl+Space
	// offers at the cursor, those beginning with the word being typed, as
	// Google's Query by GQL offers the namespace's kinds (#1846): choosing
	// one with Enter or a click puts it in place of that word.
	Completions []string `json:"completions,omitempty"`
	// KeyPattern and ValuePattern, on a "map" field, are what the API
	// accepts as each entry's key and value, and MaxEntries how many entries
	// it takes (0: any number). The browser checks every line against them
	// (compiled with the v flag, as Pattern is), so a label Google refuses is
	// refused on the form (#962). KeyHelp and ValueHelp say the rules in
	// words, for the message.
	KeyPattern   string `json:"keyPattern,omitempty"`
	ValuePattern string `json:"valuePattern,omitempty"`
	KeyHelp      string `json:"keyHelp,omitempty"`
	ValueHelp    string `json:"valueHelp,omitempty"`
	MaxEntries   int    `json:"maxEntries,omitempty"`
	// Requires and Excludes, on a checkbox, name the checkboxes of the same
	// form that checking it turns on and off, and holds there while it is
	// checked: a bucket's hierarchical namespace needs uniform bucket-level
	// access and excludes object versioning (#1203), so the form cannot
	// submit what the API refuses.
	Requires []string `json:"requires,omitempty"`
	Excludes []string `json:"excludes,omitempty"`
	// ShowWhen shows the field only while another field of the form holds
	// a value: "name" for a checkbox that is checked, "name=value" for a
	// radio or select choice, as Google's Create topic reveals the retention
	// period under Enable message retention (#1847). A hidden field is not
	// validated; it is still sent, so the provider reads it only when its
	// condition holds. Conditions joined by "&" must all hold:
	// "type=Distribution&bucket_type=Linear" (#1863). "!name" holds while
	// that checkbox is unchecked: Create a schedule's Start time shows
	// until Use CRON expression is on (#2260).
	ShowWhen string `json:"showWhen,omitempty"`
	// DeriveFrom names another field this one follows until it is edited
	// (#1864): its value lowercased, other characters made dashes, as
	// Google's Create service account derives the ID from the name.
	DeriveFrom string `json:"deriveFrom,omitempty"`
	// Browse names what the field's Browse button chooses from: "storage" is
	// a bucket or folder of this instance's Cloud Storage, filled in as
	// gs://BUCKET/ or gs://BUCKET/FOLDER/, as Google's Choose Destination and
	// Select folder do (#1845, #2097); "storage-object" an object, filled in
	// as gs://BUCKET/OBJECT (Select object); "storage-path" a folder or an
	// object; "storage-bucket" a bucket, filled in as its bare name. All four
	// open the one shared picker (console.js browseBuckets); "kms" is a symmetric key
	// of this instance's Cloud KMS in the location the form's
	// locationType, multiRegion and region fields hold, filled in as its
	// resource name (#1881); "artifact-registry" is a standard
	// repository of this instance's Artifact Registry of the format and in
	// the location the form's format, locationType, location and
	// multiRegion fields hold, filled in as its resource name, as Google's
	// remote repository's Browse does (#2066); "my-ip" is Google's "Use
	// my IP" beside AlloyDB's Authorized external networks, which adds
	// the browser's IPv4 address (GET /api/myip) as a /32 to the field's
	// comma-separated list (#2548).
	Browse string `json:"browse,omitempty"`
	// Unavailable, on a checkbox, is why the choice cannot be made on this
	// instance: the box is drawn as Google's page has it, unchecked and
	// disabled, with the reason beside it, so the option stays visible and
	// says why rather than vanishing (#1847: Create topic's Export data to
	// BigQuery). The form sends it unchecked.
	Unavailable string `json:"unavailable,omitempty"`
	// UnavailableOptions, on a radio, are the choices that cannot be made on
	// this instance, each with its reason: drawn disabled where Google's page
	// has them, as Create subscription's Write to BigQuery (#1847).
	UnavailableOptions map[string]string `json:"unavailableOptions,omitempty"`
	// Group, on a "group" field (GroupFieldType), is the fields of one row
	// of a repeatable group, as Google's Create sink has a row per
	// exclusion filter, each with its name, filter and Disable (#1863).
	// AddLabel is the button that adds a row ("Add exclusion"). The value
	// is a JSON array of one object per row, each subfield's name to its
	// value ("true" or "false" for a checkbox); ParseGroup reads it.
	Group    []Field `json:"group,omitempty"`
	AddLabel string  `json:"addLabel,omitempty"`
	// RemoveLabel names each row's remove button where Google's is not
	// "Remove": Audit Logs' exempted principals have Delete (#2013).
	RemoveLabel string `json:"removeLabel,omitempty"`
	// DisabledOptions, on a "radio" or "select" field, are options drawn
	// but not choosable: SQL Server on Cloud SQL's engine choice, which
	// CloudBurrow does not run (#1860); a firewall rule's IPv6 ranges
	// (#2140).
	DisabledOptions []string `json:"disabledOptions,omitempty"`
	// LabelsBy and LabelsFor, on a "radio" field, name its options by the
	// value the field LabelsBy names holds: Protocols and ports reads Allow
	// all or Deny all as the rule's Action on match is Allow or Deny
	// (#2140). An option LabelsFor does not name keeps its OptionLabels.
	LabelsBy  string                       `json:"labelsBy,omitempty"`
	LabelsFor map[string]map[string]string `json:"labelsFor,omitempty"`
	// Links are documents the field is about, drawn as links under its
	// help: Microsoft's licence terms beside Cloud SQL for SQL Server's
	// licence checkbox (#1916). Each opens in a new tab.
	Links []Link `json:"links,omitempty"`
	// VisibleWhen shows the field only while each named field of the same
	// form holds the given value ("true"/"false" for a checkbox); a hidden
	// field is neither checked nor submitted. Cloud SQL's Database version
	// lists the chosen engine's versions only (#1860). "a|b" holds for
	// either value (#2319).
	VisibleWhen map[string]string `json:"visibleWhen,omitempty"`
	// OptionsBy and OptionsFor, on a select, list only the options
	// OptionsFor gives for the value the field OptionsBy names holds, the
	// first of them chosen when the current one is not among them: Cloud
	// KMS's Create key lists the chosen purpose's algorithms only (#1851).
	// Options still lists every option, the field's whole range.
	OptionsBy  string              `json:"optionsBy,omitempty"`
	OptionsFor map[string][]string `json:"optionsFor,omitempty"`
	// CheckedWhen, on a checkbox, checks it and holds it checked while
	// another field of the form holds a value, in ShowWhen's "name=value"
	// form ("a|b" for either): Memorystore's Security choice of IAM Auth or
	// Token Auth checks and locks Enable In-Transit Encryption (TLS)
	// (#1862). Held, the box is still sent.
	CheckedWhen string `json:"checkedWhen,omitempty"`
	// Upload, on a textarea, is the label of a file chooser beside it whose
	// text file is read into the textarea, as Google's Create secret takes
	// the Secret value typed or from Upload file (#1850). The value is still
	// the textarea's, so nothing else about the form changes.
	Upload string `json:"upload,omitempty"`
	// Generate, on a password field, puts Google's Generate button beside
	// it, which fills it with a random password, as Cloud SQL's Create
	// instance has (#2141). Every password field has Show password.
	Generate bool `json:"generate,omitempty"`
	// Dialog is a button beside the field that opens a table, as
	// Google's Spanner Create instance has Compare editions beside the
	// edition (#1859).
	Dialog *FieldDialog `json:"dialog,omitempty"`
	// Panel puts the field in a dialog of its own instead of on the form:
	// the fields naming the same Panel are drawn in one dialog titled by
	// it, opened by a button of that label where the first of them would
	// be, and ending in Save, which keeps what was set, or Cancel, which
	// puts back what the fields held before it opened. Google's create
	// page has Set password policy under Enable password policies (#1860).
	// The fields stay the form's: their values are submitted with it, and
	// the button is drawn while any of them is visible.
	Panel string `json:"panel,omitempty"`
	// PanelSave is the Panel dialog's submit button where Google's is not
	// Save: AlloyDB's Set up connection ends in Create connection (#2461).
	// PanelRequired, given on a member, makes the dialog a step the form
	// cannot skip: the note it holds stands beside the button, and while
	// the button is drawn and the dialog unsaved, submitting opens the
	// dialog instead; PanelSavedNote replaces the note once it is saved,
	// and a change of a field the members' VisibleWhen reads asks again.
	PanelSave      string `json:"panelSave,omitempty"`
	PanelRequired  string `json:"panelRequired,omitempty"`
	PanelSavedNote string `json:"panelSavedNote,omitempty"`
	// PanelCall, given on a member, is the "service:call" of the Studio
	// call the Panel dialog's submit makes before it closes, with the
	// form's values as the body (#2466): Google's Set up connection
	// creates the private services access connection at Create
	// connection, before the resource is created. An error stays in the
	// dialog; an answer's "note" replaces PanelSavedNote.
	PanelCall string `json:"panelCall,omitempty"`
	// PickFrom, on a "picklist" field (PicklistFieldType), is the
	// "service:call" of the Studio call that answers what the field's
	// picker offers, as Google's Create role and Edit role have Add
	// permissions (#1864). The value is the chosen items, one per line; the
	// form lists them with a checkbox each, cleared to remove one, and
	// AddLabel names the button that opens the picker. The call gets
	// {"filter": "<the picker's Filter by role>"} and answers
	// {"items": [{"value": "...", "note": "..."}]}.
	PickFrom string `json:"pickFrom,omitempty"`
	// SeedFrom, on a "picklist" field, names the address parameter whose
	// value seeds the chosen items (#2013): Google's Create custom role
	// from selection opens Create custom role with the selected roles'
	// permissions listed, each checked, unchecked to exclude it. The
	// PickFrom call gets {"seed": "<the parameter's value>"} and answers
	// {"items": [...], "note": "..."}, every item then chosen.
	SeedFrom string `json:"seedFrom,omitempty"`
	// SecretPicker, on a textarea, is Parameter Manager's Secret picker
	// (#2143): Ctrl+Space then Enter in the payload opens a side panel
	// where a Secret and a Secret version (or, with Select regional secret,
	// a regional one) are chosen, or a version entered by its resource ID,
	// and Insert puts its __REF__ reference at the cursor, as Google's
	// add-parameter-version describes.
	SecretPicker *SecretPicker `json:"secretPicker,omitempty"`
}

// SecretPicker lists what Field.SecretPicker offers.
type SecretPicker struct {
	Secrets  []PickerSecret `json:"secrets"`
	Regional []PickerSecret `json:"regional,omitempty"`
	// CreateHref is the console's Create secret, opened in a new tab.
	CreateHref string `json:"createHref,omitempty"`
}

// PickerSecret is a secret the picker offers: its resource name and the
// versions a reference can name ("latest" and the enabled versions).
type PickerSecret struct {
	Name     string   `json:"name"`
	Versions []string `json:"versions"`
}

// PicklistFieldType is the Type of a list of items chosen from a picker
// (Field.PickFrom): one per line in the value.
const PicklistFieldType = "picklist"

// MultiSelectFieldType is the Type of a choice of several of Options
// (#2146): a menu of them, each with a checkbox, under a filter, the chosen
// ones drawn as chips, as Google's Create snooze picks alert policies. The
// value is the chosen options, one per line (ParseMultiSelect).
const MultiSelectFieldType = "multiselect"

// ParseMultiSelect is a "multiselect" field's chosen options.
func ParseMultiSelect(value string) []string {
	var out []string
	for _, v := range strings.FieldsFunc(value, func(r rune) bool { return r == '\n' || r == ',' }) {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// FieldDialog is a Field's Dialog: Button opens a dialog titled Title, an
// Intro above a table of Columns, each of Rows headed by its first cell.
type FieldDialog struct {
	Button  string     `json:"button"`
	Title   string     `json:"title"`
	Intro   string     `json:"intro,omitempty"`
	Columns []string   `json:"columns"`
	Rows    [][]string `json:"rows"`
}

// StepEntryView is one workflow execution step entry of a Section's
// StepEntries: its ID, what the table shows of it, and its navigationInfo
// (parent, children, next, previous: entry IDs, "" or empty for none).
type StepEntryView struct {
	ID        string   `json:"id"`
	Step      string   `json:"step"`
	Routine   string   `json:"routine"`
	Type      string   `json:"type"`
	State     string   `json:"state"`
	Started   string   `json:"started"`
	Updated   string   `json:"updated"`
	Exception string   `json:"exception,omitempty"`
	Parent    string   `json:"parent,omitempty"`
	Children  []string `json:"children,omitempty"`
	Next      string   `json:"next,omitempty"`
	Previous  string   `json:"previous,omitempty"`
	// Progress is a for loop's ("iteration 2 of 3"); Variables, by name,
	// each as JSON, are recorded with detailed execution history only.
	Progress  string            `json:"progress,omitempty"`
	Variables map[string]string `json:"variables,omitempty"`
}

// GroupFieldType is the Type of a repeatable group of fields (Field.Group).
const GroupFieldType = "group"

// ParseGroup decodes a "group" field's value: one map per row, rows with
// every subfield empty or "false" left out. An empty value is no rows.
func ParseGroup(value string) ([]map[string]string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil, nil
	}
	var rows []map[string]string
	if err := json.Unmarshal([]byte(trimmed), &rows); err != nil {
		return nil, fmt.Errorf("expected a JSON array of objects of string keys and values: %w", err)
	}
	out := rows[:0]
	for _, r := range rows {
		for _, v := range r {
			if v != "" && v != "false" {
				out = append(out, r)
				break
			}
		}
	}
	return out, nil
}

// FormatGroup encodes rows for a "group" field's prefilled value.
func FormatGroup(rows []map[string]string) string {
	if len(rows) == 0 {
		return ""
	}
	encoded, err := json.Marshal(rows)
	if err != nil {
		return ""
	}
	return string(encoded)
}

// ParseMap decodes a "map" field's value.
//
// Labels, annotations and environment variables are the fields a console
// cannot express as a scalar, and every one of them is a string-to-string
// map. Rather than widen the submitted value type — which would change every
// Creator in the tree so that one field type could be non-scalar — a map
// field carries a JSON object in its string, and this is the one place that
// knows it. A provider calls this instead of writing its own decode, so the
// encoding has a single definition.
//
// An empty value is an empty map and not an error: a form submitted without
// touching the labels field means "no labels", not "malformed".
func ParseMap(value string) (map[string]string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return map[string]string{}, nil
	}
	var out map[string]string
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil, fmt.Errorf("expected a JSON object of string keys and values: %w", err)
	}
	return out, nil
}

// FormatMap encodes a map for a "map" field's prefilled value.
func FormatMap(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	encoded, err := json.Marshal(m)
	if err != nil {
		// json.Marshal of a map[string]string cannot fail; returning an empty
		// value rather than panicking keeps a form bug out of the serving
		// path.
		return ""
	}
	return string(encoded)
}

// mutationBudget bounds a create, edit, delete or action: long enough for
// an API call and its operation, short enough that a hung backend is
// reported.
const mutationBudget = 60 * time.Second

// MutationBudgeter is a provider whose mutations wait on a rollout that can
// outlast mutationBudget, as a Cloud Run instance's create and start wait
// until its pods and route are ready (#1348). Its budget replaces the
// default for that provider only.
type MutationBudgeter interface {
	MutationBudget() time.Duration
}

// budgetFor is p's mutation budget.
func budgetFor(p Provider) time.Duration {
	if b, ok := p.(MutationBudgeter); ok && b.MutationBudget() > mutationBudget {
		return b.MutationBudget()
	}
	return mutationBudget
}

// Creator is a provider whose resources can be created from the console.
//
// A provider that does not implement it gets no create button, which is how
// an unsupported operation stays absent rather than disabled-and-mysterious.
type Creator interface {
	// CreateForm describes the form, and its submit label. The label matches
	// the console's own wording — "Create", "Create topic", "Create queue".
	CreateForm() (label string, fields []Field)
	// Create makes the resource and returns its name.
	Create(ctx context.Context, project string, values map[string]string) (string, error)
}

// PageCreator is a Creator whose form belongs on a page of its own rather
// than in a dialog.
//
// A form with more than three fields is routed to a page without asking. This
// interface is how a shorter form that still needs the room says so: a
// multi-line value, or fields grouped under headings with the explanatory
// text a 440px dialog has nowhere to put.
type PageCreator interface {
	Creator
	// CreateOnPage reports whether the form gets its own page.
	CreateOnPage() bool
}

// CreateTitler is a Creator whose create page has a title of its own,
// apart from the label of its buttons: Google's "Create a bucket" page and
// its Create button (#1843).
type CreateTitler interface {
	Creator
	CreateTitle() string
}

// CreateLayouter is a Creator whose create page is laid out other than as
// numbered steps. CreateLayout returns "page" for one page with the
// sections under headings, as Google's Pub/Sub Create topic, Create
// subscription and Create schema are (#1847); "steps" (or a provider that
// does not implement this) keeps the numbered sections with Continue that
// Google's Cloud Storage and Cloud SQL create pages use.
type CreateLayouter interface {
	Creator
	CreateLayout() string
}

// CreateLayoutPage is CreateLayout's single-page layout.
const CreateLayoutPage = "page"

// CreateLayoutNext is the numbered steps with Next where Continue would be,
// as Google's Create log bucket has (#1863).
const CreateLayoutNext = "next"

// CreateCheck is a button on a create page that checks what the form holds
// without creating anything: Google's Validate definition and Test message
// on Create schema (#1847). A check with fields asks for them in a dialog
// first, as Test message asks for the message encoding and body.
type CreateCheck struct {
	ID     string  `json:"id"`
	Label  string  `json:"label"`
	Fields []Field `json:"fields,omitempty"`
	// Submit is the dialog's button, "Test" for Test message.
	Submit string `json:"submit,omitempty"`
	// Opens means the check's answer is a console address, opened in a new
	// tab rather than shown: Create sink's Preview logs opens the Logs
	// Explorer on the inclusion filter (#1863).
	Opens bool `json:"opens,omitempty"`
}

// CreateChecker is a Creator whose create page has CreateChecks. CheckCreate
// gets the form's values with the check's own fields merged over them, and
// returns what the page says when the check passes; an error is the
// refusal, shown as the API gave it.
type CreateChecker interface {
	Creator
	CreateChecks() []CreateCheck
	CheckCreate(ctx context.Context, project, check string, values map[string]string) (string, error)
}

// CreateSubmitter is a Creator whose create page's submit button has a
// label of its own: Google's Services list has Deploy container, which opens
// the Create service page, ending in Create (#1852).
type CreateSubmitter interface {
	Creator
	CreateSubmit() string
}

// CreateHrefer is a Creator whose create flow is a page of the console's
// own rather than the generated one: the Projects list's Create project
// opens the New project page (/projectcreate), as the project picker's New
// project and Manage resources' Create project do on Google's console
// (#1932).
type CreateHrefer interface {
	Creator
	CreateHref() string
}

// CreateThener is a Creator whose create page goes on to an action of the
// resource it made, opened on that resource's page: Create key ring goes on
// to Create key, as Google's flow does (#1851).
type CreateThener interface {
	Creator
	CreateThen() string
}

// CreateNexter is a Creator whose create page goes on to a page that
// depends on what was made: the encrypted Add VLAN attachments wizard
// makes two attachments and goes on to the first one's Configure HA VPN
// step, as Google's flow does (#2465). CreateNext answers the resource
// page's path and the action to open there, or a nil path to return to
// the list as usual; it wins over CreateThen.
type CreateNexter interface {
	Creator
	CreateNext(values map[string]string, name string) (path []string, action string)
}

// CreateCommitter is a Creator whose create page makes the resource
// partway through its steps, as Google's Create service account makes the
// account at the first step's Create and continue, before its roles and
// users are granted (#1864). CreateCommitStep is that step's number (1 for
// the first). Its Continue reads Create and continue and sends the form's
// values with CreateCommitKey set to "true", the Create answering with the
// name; the step's fields are then fixed, and the page's submit sends every
// value with CreateCreatedKey holding that name, for the Create to finish
// the resource it already made. Submitting before the step creates it all
// at once, as Google's Done on the first step does.
type CreateCommitter interface {
	Creator
	CreateCommitStep() int
}

// CreateCommitKey and CreateCreatedKey are the values a CreateCommitter's
// page adds (see CreateCommitter).
const (
	CreateCommitKey  = "_commit"
	CreateCreatedKey = "_created"
)

// Pager is a provider whose listings can be continued past their first page.
//
// Separate from Provider and Driller because paging is a property of a specific
// listing, not of a product: a Cloud SQL table list pages and its Activity tab
// does not, since pg_stat_activity is a snapshot and an offset into a snapshot
// is meaningless.
type Pager interface {
	// Page returns the rows after a cursor, for the resource at a path. An empty
	// path means the list screen itself.
	//
	// The cursor is one this provider issued. A cursor it does not recognise is
	// an error, not an empty page: silently returning nothing would look
	// identical to reaching the end.
	Page(ctx context.Context, project string, path []string, cursor string) (Listing, error)
}

// Driller is a provider whose resources contain something worth opening.
//
// A list of collections answers "what is there"; it does not answer "did my
// application write what I expected", which is the question someone actually
// opens a database console to settle. Detail returns the level below one row —
// the documents in a collection, the rows in a table — as an ordinary listing,
// so the same renderer draws it and a screen cannot drift from the list it
// came from.
type Driller interface {
	// Detail returns the page for a resource, addressed by an ordered path.
	//
	// A path rather than a name because a resource contains resources: a
	// database holds a table which holds columns, a bucket holds a prefix
	// which holds objects. With a single leaf name the console could express
	// exactly two levels, so the third — the one a developer opens a database
	// console to reach — had nowhere to live.
	//
	// path[0] is the row on the list screen. A provider that understands only
	// that much says so for anything deeper rather than guessing, which is
	// what DeeperThan is for.
	Detail(ctx context.Context, project string, path []string) (Detail, error)
}

// DeeperThan reports a path this provider cannot open.
//
// Returned as an unavailable Detail rather than an error: the screen exists
// and says what it cannot show, which is the same distinction Listing.Prompt
// draws between a precondition and a failure.
func DeeperThan(level int, path []string) Detail {
	// A path shorter than level (a provider that asks for exactly level
	// segments) names what there is: slicing past it panicked the
	// handler (#2561).
	if level > len(path) {
		level = len(path)
	}
	return Detail{Unavailable: fmt.Sprintf(
		"this resource has no level below %s", strings.Join(path[:level], "/"))}
}

// Detail is one resource's page: what it is, and what is inside it.
//
// It returns sections rather than a listing because a resource page with
// exactly one aspect is not a resource page — it answers "what is inside
// this" and loses "what is this", which is the question the screen's own
// title implies.
type Detail struct {
	// Summary is the resource's own properties, in order.
	//
	// Ordered rather than a map, because a map has no order and these are
	// read as a block. The provider supplies them rather than the client
	// remembering the row it was clicked from, so a deep link shows the same
	// page as a click-through.
	Summary []Property `json:"summary,omitempty"`
	// Sections are the page's aspects, in tab order. A provider offering one
	// renders no tab strip: a strip of one is a control that does nothing.
	Sections []Section `json:"sections"`
	// Unavailable and Prompt carry the same meanings they do on a Listing,
	// for the cases where the resource itself cannot be reached at all. A
	// section that individually fails carries its own.
	Unavailable string `json:"unavailable,omitempty"`
	Prompt      string `json:"prompt,omitempty"`
	// Actions are what can be done to this resource from its own page.
	//
	// A list row's actions come from Actor, which is addressed by name and so
	// can only ever reach the top level. A secret version, a table, a
	// subscription — everything the path was added for — had no way to offer
	// one, so "open it" and "do something to it" were mutually exclusive.
	Actions []Action `json:"actions,omitempty"`
	// Query is the query surface for this resource, when it differs from the
	// service's. A Bigtable table's column families are not a Firestore
	// collection's fields, so the form has to be built for the resource being
	// looked at rather than once for the product.
	//
	// Set by the server from the provider's QueryForm, so the form the page
	// draws is the form the query route will validate against.
	Query *QuerySpec `json:"query,omitempty"`
	// Reveal is the label for the control that shows this resource's own secret
	// value, or empty when it has none. Set by the server from the provider's
	// CanReveal, so a page cannot offer a reveal the route would refuse.
	Reveal string `json:"reveal,omitempty"`
	// Edit is the form this resource can be changed through, prefilled with
	// what it holds now. Nil means it cannot be edited, which is why the
	// button is absent rather than present and refusing.
	Edit *EditForm `json:"edit,omitempty"`
	// OpenTab is the ID of the section the page opens on when the address
	// names none, for a resource whose Google page does not open on its
	// first tab: a Pub/Sub subscription's opens on Details, Metrics being a
	// tab clicked to (#1847). Empty opens the first.
	OpenTab string `json:"openTab,omitempty"`
	// Trail is the breadcrumb, for a resource whose path is not its
	// hierarchy. An object's page is addressed apart from its bucket's
	// folders, which share the path space with it (#790), so the provider
	// says which levels lead to it. Nil draws one crumb per path segment.
	Trail []Crumb `json:"trail,omitempty"`
	// Title is the page's heading, when the last segment of its path is an
	// address rather than something a reader recognises: a Datastore entity
	// is addressed by its encoded key and headed by its key path (#875).
	// Empty means the last segment.
	Title string `json:"title,omitempty"`
	// Heading replaces "<Kind> details" over a top-level page that is not
	// one resource of the route's kind: BigQuery sharing's My
	// subscriptions (#1989). Empty keeps it.
	Heading string `json:"heading,omitempty"`
	// Object, on an object's page, is the bucket and the object name the
	// page is about: the page then offers Download and Delete beside its
	// title, through the object routes, as Google's object page does (#1843).
	Object []string `json:"object,omitempty"`
	// SideNav draws the sections as a menu on the left of the page rather
	// than a tab strip, as Google's Cloud SQL instance has Overview,
	// Connections, Users, Databases and the rest in a menu of its own
	// (#1860), and Google's Spanner instance and database pages have
	// Overview, Spanner Studio, Backup/Restore and the rest (#1859).
	SideNav bool `json:"sideNav,omitempty"`
	// Panels are side panels opened by buttons beside the title, before
	// the page's actions: Google's repository page has Setup Instructions,
	// which opens its commands in a panel (#2066).
	Panels []SidePanel `json:"panels,omitempty"`
}

// Crumb is one breadcrumb: its text, and the path it opens (none for the
// last, which is the page itself).
type Crumb struct {
	Label string   `json:"label"`
	Path  []string `json:"path,omitempty"`
}

// EditForm is the form a resource is changed through.
type EditForm struct {
	Label  string  `json:"label"`
	Fields []Field `json:"fields"`
	// Note names what cannot be changed, and why. An edit form that silently
	// omits the immutable half reads as though everything absent from it does
	// not exist.
	Note string `json:"note,omitempty"`
	// Title and Submit are the form's heading and submit label when they are
	// not Label: Google's worker pool has Edit and deploy new revision, which
	// opens Deploy worker pool revision, ending in Deploy (#1852).
	Title  string `json:"title,omitempty"`
	Submit string `json:"submit,omitempty"`
	// Page draws the form as a page of its own, the resource's address
	// with ?edit=1, ending in Submit and Cancel, rather than as a dialog:
	// Google's Edit opens the "Edit Redis instance" page, which saves with
	// Save (#1862), as Google's Edit Repository is a page ending in Update
	// (#1855). Google's Edit job is Create job's page too, its steps
	// (Steps) drawn as the create page draws them, and opened from the
	// jobs list it goes back there (#2062).
	Page bool `json:"page,omitempty"`
	// Inline means the form opens only from the Edit beside a property
	// that names it (Property.Edit), not from a button by the title:
	// Google's tag key page has Edit next to Description (#1865).
	Inline bool `json:"inline,omitempty"`
	// Layout is EditLayoutPage for an edit that is a page of its own, as
	// Google's Edit subscription is (#1847: "In the subscription details
	// page, click Edit ... Click Update"): the page's Edit opens it at the
	// resource's address with ?edit=1, drawn under its section headings as
	// a one-page create form is, as Google's Edit secret page is too, ending
	// in Update secret (#1850). Empty is a dialog. Page (#1862) is the
	// older page edit, drawn under the resource's own header with no
	// section headings; a form sets one or the other.
	Layout string `json:"layout,omitempty"`
	// Review, when set, makes Submit open a review of the change first:
	// every field whose value differs from the one the form opened with,
	// its current and its new value, sent only by the review's button,
	// labelled Review. Google's Cloud Run service tabs end in View diff &
	// redeploy, whose review ends in Deploy changes (#1852).
	Review string `json:"review,omitempty"`
	// Steps lays the form out as the create page's numbered steps, its
	// fields' Sections each a step with Continue, as Google's Edit job
	// follows Create job's steps (#1849): "continue" for Continue, "next"
	// for Next.
	Steps string `json:"steps,omitempty"`
}

// DateTimeFieldType is a Field.Type drawn as the browser's date and time
// picker (input type=datetime-local), as Google's Starting on is (#1850).
// Its Default is an RFC 3339 time, shown in the browser's time zone, and
// the value sent is the RFC 3339 instant chosen, in UTC. A plain
// "datetime-local" field (Firestore's Clone from, Backup and DR's lock
// date) is a UTC wall-clock time sent as typed.
const DateTimeFieldType = "datetime-zoned"

// EditLayoutPage is EditForm.Layout for an edit drawn as its own page.
const EditLayoutPage = "page"

// Property is one label/value pair on a resource's summary.
type Property struct {
	Label string `json:"label"`
	Value string `json:"value"`
	// Link, when set, is a console route the value opens: the Resource
	// hierarchy list's organization opens the organization's page (#1554).
	Link string `json:"link,omitempty"`
	// Copy, when set, is the label of a button beside the value that
	// copies it: Google's object page has Copy URL and Copy gsutil URI
	// (#1843).
	Copy string `json:"copy,omitempty"`
	// Action, when set, is the ID of one of the page's actions, opened by a
	// link beside the value reading ActionText: Upgrade beside a Spanner
	// instance's edition (#1859).
	Action     string `json:"action,omitempty"`
	ActionText string `json:"actionText,omitempty"`
	// Edit, when set, is the label of a button beside the value that opens
	// the page's EditForm, as Google's tag key page has Edit next to
	// Description (#1865).
	Edit string `json:"edit,omitempty"`
	// Chart draws the value as a bar chart, oldest bar first, each bar
	// telling what it is when hovered or focused: a Cloud Build
	// Dashboard card's Build history, the duration of each of the 20 most
	// recent builds (#1854). Value is then the chart's text alternative.
	// A pointer, so a Property stays comparable.
	Chart *BarChart `json:"chart,omitempty"`
}

// BarChart is a Property's bar chart.
type BarChart struct {
	Bars []Bar `json:"bars"`
}

// SectionKind says what a section actually holds.
//
// A section could only ever be a table, so everything a resource page needs
// to say that is not rows — its configuration, its YAML, a chart — had
// nowhere to go, and "open this resource" meant "here is one more list".
// Inferring the kind from which field happened to be populated would put the
// decision in the client; the provider knows and says.
type SectionKind string

const (
	// KindListing is rows. The default, so every provider written before this
	// existed keeps working unchanged.
	KindListing SectionKind = ""
	// KindProperties is label/value pairs, optionally under headings.
	KindProperties SectionKind = "properties"
	// KindText is preformatted text: a YAML document, a DDL statement.
	KindText SectionKind = "text"
	// KindChart is a series over time.
	KindChart SectionKind = "chart"
	// KindLogs, on a placeholder section with the ID "logs", puts the
	// console's Logs tab (the resource's entries from local Cloud Logging)
	// where the provider lists it, as Google's service page has Metrics,
	// SLOs, Logs, Revisions (#1852); otherwise it is appended last.
	KindLogs SectionKind = "logs"
	// KindQuery is a placeholder for the query tab, drawn where the
	// provider lists it and under its Label, as Firestore's database page
	// has its Query builder first (#1845). The form is the provider's
	// QueryForm for the page; a page with none drops it.
	KindQuery SectionKind = "query"
	// KindStudio is a provider's workspace drawn in the tab by console.js's
	// renderer for the service (STUDIO_SECTIONS), whose calls go to the
	// provider's Studio: Spanner Studio on a database's page (#1859). The
	// page then has no separate Query tab, the Studio's editor being it.
	KindStudio SectionKind = "studio"
	// KindAnalytics is a Log Analytics query's results drawn as the Log
	// Analytics page draws them (#2032): a dashboard's opsAnalyticsQuery
	// widget, its SQL run through Log Analytics. Listing holds the rows
	// (with ColumnTypes) and Visualization says Bar, Line or Table.
	KindAnalytics SectionKind = "analytics"
	// KindDiff is a pull request's changed files (Section.Diff, #2071).
	KindDiff SectionKind = "diff"
	// KindMedia is a player for Media, an audio object of the instance's
	// Cloud Storage: a Speech-to-Text transcription's audio, which Google's
	// Transcription details page plays in the browser (#2084).
	KindMedia SectionKind = "media"
	// KindResult is an action's answer, its Listing, drawn as the action's
	// result dialog draws it (page images with their boxes beside the text
	// and rows), on a page of its own: Document AI's analysis page (#2084).
	KindResult SectionKind = "result"
	// KindPipelineGraph is a pipeline run's runtime graph (Section.Pipeline,
	// #2205): its tasks drawn as Google's run page draws them, nested DAGs
	// expandable in place, artifacts shown with Expand artifacts, and the
	// Pipeline run analysis pane beside it, its Node info the chosen node's.
	KindPipelineGraph SectionKind = "pipelinegraph"
	// KindGraph is a Dataflow job's graph (#2215): Pipeline's steps drawn
	// as boxes joined by the collections that pass between them, each
	// with its state and the elements it has output, as Google's Job graph
	// tab draws them; choosing a step shows its properties.
	KindGraph SectionKind = "graph"
	// KindSpannerPlan is a Spanner query plan (Section.SpannerPlan, #2388):
	// Query insights' sampled plan, drawn by the query plan visualizer
	// Spanner Studio's Explanation tab draws a plan with.
	KindSpannerPlan SectionKind = "spannerplan"
)

// PipelineGraph is a KindPipelineGraph section's run: its nodes and the
// run's summary for the Pipeline run analysis pane.
type PipelineGraph struct {
	Nodes   []PipelineNode  `json:"nodes"`
	Summary []PropertyGroup `json:"summary,omitempty"`
}

// PipelineNode is one node of a run's graph: a task, a DAG (a nested
// pipeline, a condition, an exit handler), a loop, a loop's iteration or
// an artifact. Parent is the DAG node it is drawn in ("" the root);
// After are the nodes of the same parent it runs after, Inputs the
// artifact nodes it takes (drawn as edges when artifacts are shown).
type PipelineNode struct {
	ID     string          `json:"id"`
	Parent string          `json:"parent,omitempty"`
	Name   string          `json:"name"`
	Kind   string          `json:"kind"`
	State  string          `json:"state"`
	After  []string        `json:"after,omitempty"`
	Inputs []string        `json:"inputs,omitempty"`
	Info   []PropertyGroup `json:"info,omitempty"`
}

// JobGraph is a KindGraph section's content: the job's steps, each
// naming the steps whose output it reads, in the pipeline's order.
type JobGraph struct {
	Steps []JobGraphStep `json:"steps"`
}

// JobGraphStep is one box of a job graph: its name and kind (Read, ParDo,
// GroupByKey and so on), its state, the IDs of the steps it reads, and
// what its step panel shows.
type JobGraphStep struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Kind       string     `json:"kind,omitempty"`
	State      string     `json:"state,omitempty"`
	Inputs     []string   `json:"inputs,omitempty"`
	Properties []Property `json:"properties,omitempty"`
}

// Media is a KindMedia section's player: Src is the console's own media
// route for the object, Type its audio type, and Label what the player is
// named for a screen reader.
type Media struct {
	Src   string `json:"src"`
	Type  string `json:"type,omitempty"`
	Label string `json:"label"`
}

// Section is one aspect of a resource, rendered as a tab.
//
// Exactly one content field is populated, chosen by Kind. A section that
// carries two is a provider bug; the client draws the one Kind names and
// ignores the rest, which keeps a mistake visible as a wrong tab rather than
// as two overlapping renderings.
type Section struct {
	// ID is what goes in the URL, so a tab is linkable and survives a reload.
	ID string `json:"id"`
	// Label is the tab's text.
	Label string `json:"label"`
	// Group, when set, draws this section and the others with the same Group
	// as one tab named Group, with their labels on a strip inside it, as
	// Google's Firestore Indexes page holds Manual and Automatic (#1845).
	// Only the group's tab is in the page's strip (#3095).
	Group string `json:"group,omitempty"`
	// Stacked, on a grouped section, draws the group's members one after
	// another in its tab, each under its label with its own actions, and no
	// strip: Google's Dataform Releases & Scheduling tab has a Release
	// configurations and a Workflow configurations section, each with its
	// Create (#3102). A group is stacked when any member says so.
	Stacked bool `json:"stacked,omitempty"`
	// Kind selects the content field below. Empty means Listing, so this is
	// backward compatible by construction.
	Kind SectionKind `json:"kind,omitempty"`
	// Listing is the section's content when Kind is KindListing, drawn by the
	// same table renderer as every other listing.
	Listing Listing `json:"listing,omitempty"`
	// Groups are the content when Kind is KindProperties. Headed groups
	// rather than a flat map, because a resource's configuration divides —
	// "Networking" and "Security" are not one list of pairs.
	Groups []PropertyGroup `json:"groups,omitempty"`
	// Text is the content when Kind is KindText. Newlines are significant and
	// the client renders it monospace.
	Text string `json:"text,omitempty"`
	// Download, on a KindText section, is the file name a Download button
	// beside Copy saves Text as, labelled "Download" and the section's
	// label: Google's issued certificate has Download certificate and
	// Download certificate chain (#2144).
	Download string `json:"download,omitempty"`
	// Language, on a KindText section, is the language Text is in, which
	// the console highlights: "workflows" is a workflow's source, YAML or
	// JSON, drawn with its syntax highlighted beside the graph of its
	// steps, as Google's Workflows Source tab shows it (#2004).
	Language string `json:"language,omitempty"`
	// Graph, on a listing of a workflow execution's step entries, is the
	// source of the revision that ran: the console draws its steps as a
	// graph above the table, each marked with its entries' state, as
	// Google's Steps tab has its visualization panel (#2004).
	Graph string `json:"graph,omitempty"`
	// StepEntries, beside a Graph, are the execution's step entries for
	// Google's step detail panel (#2011): choosing a step entry shows its
	// details, its variables with detailed history, and its Parent,
	// Children, Next and Previous entries, each a link to that entry.
	StepEntries []StepEntryView `json:"stepEntries,omitempty"`
	// Pipeline is the content when Kind is KindPipelineGraph.
	Pipeline *PipelineGraph `json:"pipeline,omitempty"`
	// Series is the content when Kind is KindChart.
	Series []ChartSeries `json:"series,omitempty"`
	// SeriesTitle, on a listing section with Series, draws them as one
	// chart of that title over its rows, a line per series: Cloud SQL's
	// Query insights has its Database load chart over the top queries
	// (#2141).
	SeriesTitle string `json:"seriesTitle,omitempty"`
	// Visualization is how a KindAnalytics section draws its rows: Bar,
	// Line or Table (#2032).
	Visualization string `json:"visualization,omitempty"`
	// Media is the content when Kind is KindMedia.
	Media *Media `json:"media,omitempty"`
	// SpannerPlan is the content when Kind is KindSpannerPlan: Spanner
	// Studio's result for a plan (its plan nodes, planJson and stats).
	SpannerPlan json.RawMessage `json:"spannerPlan,omitempty"`
	// Pickers are lists drawn over the section that choose what it shows,
	// each choice in the address as spick.KEY and read by the provider
	// with SectionPick: Spanner's Query insights has its Databases list
	// and its time range (#2388). Choosing one reads the page again.
	Pickers []*Scope `json:"pickers,omitempty"`
	// JobGraph is the content when Kind is KindGraph (a Dataflow job's).
	JobGraph *JobGraph `json:"jobGraph,omitempty"`
	// Unavailable explains why this one section has no content, so a section
	// that cannot be read shows its own error inside its own panel rather
	// than an empty table claiming the resource holds nothing.
	Unavailable string `json:"unavailable,omitempty"`
	// Note carries a caveat about what this section shows — a truncation, or
	// a value the backend does not honour.
	Note string `json:"note,omitempty"`
	// UploadTo is the prefix path an upload from this section lands under,
	// for a provider that implements ObjectStore. Nil offers no upload.
	UploadTo []string `json:"uploadTo,omitempty"`
	// Permissions is the content when Kind is KindPermissions, set by the
	// server from the provider's PolicyEditor (#793).
	Permissions *PermissionsView `json:"permissions,omitempty"`
	// LabelAction, on a KindResult section, is the ID of one of its
	// Actions that a box drawn over a page image opens, with the page and
	// the box (fractions of the page: x, y, w, h) filled in: Document AI's
	// labeling tool, whose bounding box tool draws a box and then asks
	// which field it is (#2124).
	LabelAction string `json:"labelAction,omitempty"`
	// Actions are drawn at the top of this tab rather than beside the page
	// title, as Google's Lifecycle tab has Add a rule (#1843). The provider's
	// DetailActions must offer them too, as for the page's own actions.
	Actions []Action `json:"actions,omitempty"`
	// Tabs are the section's own tabs, drawn as a tab strip inside its
	// panel (#1860): Google's Cloud SQL Connections page has Summary,
	// Networking and Security. A section with Tabs draws its Note and
	// Actions over the strip, and each tab its own content; the tab
	// chosen is the address's subtab.
	Tabs []Section `json:"tabs,omitempty"`
	// Edit is a form drawn in the tab itself, above its content, sent as
	// the page's Edit is (the provider's Editor): Google's service account
	// Details tab has its Name box and Save (#1864). Its Label heads it.
	Edit *EditForm `json:"edit,omitempty"`
	// ShownIn, when set, is the ID of the tab that draws this section
	// through its Show list instead of a tab of its own: Google's bucket
	// Objects tab shows "Soft-deleted objects only" there, not on a
	// Deleted objects tab (#1843). ShowAs is that choice's label.
	ShownIn string `json:"shownIn,omitempty"`
	ShowAs  string `json:"showAs,omitempty"`
	// Show is the label of this tab's own content in its Show list, when
	// another section is ShownIn it: "Live and noncurrent objects" on an
	// object's Version history (#1843). Empty is "Live objects only".
	Show string `json:"show,omitempty"`
	// ShowLabel names this tab's Show list where Google's is not Show:
	// the Vulnerabilities tab's Layer bar lists each layer with
	// vulnerabilities, ShownIn it, after Show "All layers" (#2066).
	ShowLabel string `json:"showLabel,omitempty"`
	// Refs is the branch and tag selector drawn over the section, as
	// Secure Source Manager's code view has one (#2071): choosing a ref
	// opens its path.
	Refs *RefPicker `json:"refs,omitempty"`
	// Blame, on a KindText section with a Language (a file's content), is
	// the commit that last changed each line, which the Blame button
	// draws beside the lines (#2071).
	Blame []BlameLine `json:"blame,omitempty"`
	// Diff is the content when Kind is KindDiff.
	Diff *DiffView `json:"diff,omitempty"`
}

// RefPicker is a branch and tag selector: the ref shown, and each
// branch's and tag's page.
type RefPicker struct {
	Current  string      `json:"current"`
	Branches []RefOption `json:"branches,omitempty"`
	Tags     []RefOption `json:"tags,omitempty"`
}

// RefOption is one ref a RefPicker opens.
type RefOption struct {
	Name string   `json:"name"`
	Path []string `json:"path"`
}

// BlameLine is the commit that last changed a line of a file, from Line
// for Count lines.
type BlameLine struct {
	Line    int      `json:"line"`
	Count   int      `json:"count"`
	Commit  string   `json:"commit"`
	Author  string   `json:"author"`
	When    string   `json:"when"`
	Summary string   `json:"summary"`
	Opens   []string `json:"opens,omitempty"`
}

// DiffView is a pull request's Files changed drawn as Secure Source
// Manager's web interface draws it (#2071): each file's lines, old and new
// numbered, with the Whitespace, Split view/Unified view and diff options
// menus, a plus icon beside each line that comments on it, and the code
// comments under their lines. A comment is sent as the page's action
// CommentAction (a single comment) or StartAction (kept for a review,
// shown Pending until ReviewAction sends them), with the values path,
// line (negative on the old side) and lineBody.
type DiffView struct {
	Files         []DiffFile `json:"files"`
	CommentAction string     `json:"commentAction,omitempty"`
	StartAction   string     `json:"startAction,omitempty"`
	ReviewAction  string     `json:"reviewAction,omitempty"`
	// Pending is how many of the viewer's comments wait for their review.
	Pending int `json:"pending,omitempty"`
}

// DiffFile is one changed file of a DiffView.
type DiffFile struct {
	Name     string        `json:"name"`
	Action   string        `json:"action"`
	Lines    []DiffLine    `json:"lines"`
	Comments []DiffComment `json:"comments,omitempty"`
}

// DiffLine is one line of a DiffFile: Kind is " " (context), "+", "-" or
// "@" (a hunk header, Text its header); Old and New are its line numbers
// on each side, 0 where it has none.
type DiffLine struct {
	Kind string `json:"kind"`
	Old  int    `json:"old,omitempty"`
	New  int    `json:"new,omitempty"`
	Text string `json:"text"`
}

// DiffComment is a code comment on a DiffFile's line (negative on the old
// side).
type DiffComment struct {
	ID      string `json:"id"`
	Line    int64  `json:"line"`
	Author  string `json:"author,omitempty"`
	Body    string `json:"body"`
	State   string `json:"state,omitempty"`
	Pending bool   `json:"pending,omitempty"`
}

// ListSort is one choice of a listing's Sort menu: rows ordered by the
// Fields value Key (compared as text: an RFC 3339 time, a zero-padded
// number), descending when Desc (#2071).
type ListSort struct {
	Label string `json:"label"`
	Key   string `json:"key"`
	Desc  bool   `json:"desc,omitempty"`
}

// ListMenu is one of a listing's filter menus, over the Fields value Key,
// a comma-separated list: choosing an option keeps the rows whose list
// holds it (#2071). With Toggle it is a button instead, keeping the rows
// whose list holds Toggle: Secure Source Manager's Assigned to me.
type ListMenu struct {
	Label   string   `json:"label"`
	Key     string   `json:"key"`
	Options []string `json:"options,omitempty"`
	Toggle  string   `json:"toggle,omitempty"`
}

// dropBlankProperties removes every Property whose Value is empty or
// whitespace, from the summary and from every group.
//
// Console parity §4.4: a field the backend does not hold is absent, not
// blank. Providers are expected to get this right themselves — an unset field
// is left out, or worded for what unset means — and
// TestNoDetailShowsABlankProperty holds every provider with an in-process
// backend to it. This is the backstop for the ones it cannot drive, applied
// at the one place every Detail is served from.
func dropBlankProperties(d *Detail) {
	d.Summary = nonBlank(d.Summary)
	dropBlankSections(d.Sections)
}

func dropBlankSections(secs []Section) {
	for i := range secs {
		sec := &secs[i]
		dropBlankSections(sec.Tabs)
		if sec.Groups == nil {
			continue
		}
		groups := make([]PropertyGroup, 0, len(sec.Groups))
		for _, g := range sec.Groups {
			kept := nonBlank(g.Properties)
			// A group emptied here is dropped with its heading, which would
			// otherwise sit over nothing. One that arrived empty is the
			// provider's to explain and is left alone.
			if len(kept) == 0 && len(g.Properties) > 0 {
				continue
			}
			g.Properties = kept
			groups = append(groups, g)
		}
		sec.Groups = groups
	}
}

// normalizeSections gives every listing, a section's tabs' too, non-nil
// items and columns, which the client iterates.
func normalizeSections(secs []Section) {
	for i := range secs {
		if secs[i].Listing.Items == nil {
			secs[i].Listing.Items = []Resource{}
		}
		if secs[i].Listing.Columns == nil {
			secs[i].Listing.Columns = []string{}
		}
		normalizeSections(secs[i].Tabs)
	}
}

func nonBlank(props []Property) []Property {
	if props == nil {
		return nil
	}
	out := make([]Property, 0, len(props))
	for _, p := range props {
		if strings.TrimSpace(p.Value) != "" {
			out = append(out, p)
		}
	}
	return out
}

// PropertyGroup is a headed block of label/value pairs.
type PropertyGroup struct {
	Heading string `json:"heading,omitempty"`
	// Section, on a SummaryOnly screen's cards, heads the run of cards it
	// begins: Document AI's Processor gallery groups its cards under
	// Digitize, Extract and the rest, as Google's does (#1930).
	Section string `json:"section,omitempty"`
	// Properties are the pairs, in the order the provider gives them.
	Properties []Property `json:"properties"`
	// Bars draws the group as a bar graph, a bar per property whose Value
	// is a count: Google's Dependencies tab's Most common licenses
	// (#2066).
	Bars bool `json:"bars,omitempty"`
	// Pin, on a SummaryOnly screen's card, is the card's key for a Pin
	// button on it: a pinned card is drawn first, as Google's Cloud Build
	// Dashboard pins a card to the top of the page (#1854). Pins are the
	// viewer's own, kept in the browser.
	Pin string `json:"pin,omitempty"`
	// Filter is the text Listing.CardFilter matches the card by.
	Filter string `json:"filter,omitempty"`
}

// Bar is one bar of a Property's bar chart (Property.Chart).
type Bar struct {
	// Value is the bar's height, against the tallest bar of its chart.
	Value float64 `json:"value"`
	// Label is what the bar says when hovered or focused: "Successful,
	// 00:01:02, Nov 20, 2026".
	Label string `json:"label"`
	// Status colours it: "ok", "fail", or empty for neither.
	Status string `json:"status,omitempty"`
	// Link, when set, is the console route the bar opens.
	Link string `json:"link,omitempty"`
}

// ChartSeries is one line on a chart, with its own points and unit.
//
// A point carrying a nil Value is a gap: a reading that was not taken. It is
// drawn as a break in the line rather than joined to its neighbours, because
// a straight line across a period nobody measured is the chart inventing the
// thing it exists to report.
type ChartSeries struct {
	Label string `json:"label"`
	// Unit is what the numbers are, shown on the chart: "cores", "bytes".
	Unit string `json:"unit,omitempty"`
	// Max is a known ceiling — a capacity — which makes the chart say how
	// much headroom there is rather than only how the value moved. Zero means
	// scale to the data.
	Max    float64      `json:"max,omitempty"`
	Points []ChartPoint `json:"points"`
	// Unavailable, when set, is why this metric has no readings, drawn in
	// the chart's place (#2070: a workload's Disk where the kubelet reports
	// no ephemeral storage for its pods), so a missing metric is said, not
	// drawn as an empty or invented line.
	Unavailable string `json:"unavailable,omitempty"`
}

// CheckTree is a list screen's checkbox tree filter (Listing.CheckTree).
type CheckTree struct {
	// Label names the tree for assistive technology: "API groups".
	Label string `json:"label"`
	// Column is the column a row's group is read from, ChildColumn the
	// column its child is: "API group" and "Kind".
	Column      string          `json:"column"`
	ChildColumn string          `json:"childColumn"`
	Groups      []CheckTreeNode `json:"groups"`
}

// CheckTreeNode is one group of a CheckTree and the children under it.
type CheckTreeNode struct {
	Label    string   `json:"label"`
	Children []string `json:"children,omitempty"`
}

// ChartPoint is one reading. Value is nil where no reading was taken.
type ChartPoint struct {
	At    string   `json:"at"`
	Value *float64 `json:"value"`
}

// Executor is a provider that can run a statement the user wrote.
//
// Every other interface here takes fixed input: a form's named fields, an
// action id from a list, a resource path. None carries user-authored text,
// so five products that already execute arbitrary SQL against a live backend
// had no way to be asked a question.
//
// The result is a Listing, which means the table renderer draws it with no
// new code and sorting, filtering and paging come for free.
type Executor interface {
	// Query runs statement against the resource named by path and returns the
	// result set.
	//
	// The backend's own error text is the answer when it fails — a syntax
	// error names the character, and a generic "query failed" throws away the
	// only useful part.
	Query(ctx context.Context, project string, path []string, statement string) (Listing, error)
	// QueryHint describes what this provider will accept, shown above the
	// editor so the refusal is visible before the statement is written
	// rather than after.
	QueryHint() string
}

// StatementWriter is an Executor whose editor can be switched to write.
//
// Reading is the default and writing is a separate, named request: the query
// route calls Write only when the request says Mode "read-write", and Query
// never writes. A console that let one Run button decide from the text
// whether it was about to change data would be one misread statement away
// from an unintended write.
type StatementWriter interface {
	Executor
	// WriteSpec describes the read-write mode at path, or nil where the
	// resource has none (an instance, which holds no rows of its own).
	WriteSpec(path []string) *WriteSpec
	// Write runs one data-changing statement against the resource at path
	// and returns how many rows it changed. The backend's own error text is
	// the answer when it fails, as for Query.
	Write(ctx context.Context, project string, path []string, statement string) (int64, error)
}

// WriteSpec is what the editor's read-write mode says about itself.
type WriteSpec struct {
	// Label names the mode on its switch: "Read-write".
	Label string `json:"label"`
	// Hint says what the mode accepts, shown in place of the read-only hint.
	Hint string `json:"hint"`
	// Target names what a write changes, in the confirmation: the database,
	// not the table the page happens to show.
	Target string `json:"target"`
	// Run labels the Run button and the confirmation's, and Confirm is the
	// confirmation's sentence about what running does, and Placeholder the
	// empty editor's example. Empty is Spanner's (#798): "Run DML", a
	// read-write transaction that is committed, and an INSERT. BigQuery has
	// no transaction to name, and its mode runs DDL and scripts (#994).
	Run         string `json:"run,omitempty"`
	Confirm     string `json:"confirm,omitempty"`
	Placeholder string `json:"placeholder,omitempty"`
}

// WriteReporter is a StatementWriter whose write is answered with a
// sentence rather than a row count.
//
// A row count is the whole answer to a DML statement and no answer at all to
// a CREATE SCHEMA or a script, which change no rows (#994). Where a provider
// implements this, the query route calls WriteReport instead of Write and
// shows the sentence.
type WriteReporter interface {
	StatementWriter
	// WriteReport runs a data-changing statement as Write does and says
	// what it did. The backend's own error text is the answer when it
	// fails.
	WriteReport(ctx context.Context, project string, path []string, statement string) (string, error)
}

// Builder is a provider whose query surface is a form rather than free text.
//
// Firestore, Datastore and Bigtable have no query language a console can offer.
// Their queries are structures — a field, an operator and a value; a row-key
// range — and the real console builds them with controls for exactly that
// reason. A textarea would mean inventing a syntax, and a syntax nobody else
// accepts is worse than no query at all.
type Builder interface {
	// QueryForm describes the controls for the resource at a path, and the
	// label on the button that runs them. No fields means this resource cannot
	// be queried, which is different from the service having no query surface.
	QueryForm(path []string) (label string, fields []Field)
	// Build runs the query the form describes and returns the rows.
	Build(ctx context.Context, project string, path []string, values map[string]string) (Listing, error)
}

// OptionalDriller is a Driller that cannot always open its rows.
//
// A Go interface is satisfied by a type, not by an instance, so one provider
// type shared by several screens advertises Detail for all of them the moment
// any one of them can serve it. That shipped: every kubeProvider screen
// reported detail:true while only Pods had a detail function, so clicking a
// Service, a Job or an Event produced a link that led to
// "Kubernetes Services rows cannot be opened" — the working-looking control
// AGENTS.md forbids, offered by the capability advertisement itself.
type OptionalDriller interface {
	Driller
	// CanDrill reports whether this instance can open its rows.
	CanDrill() bool
}

// Deleter is a provider whose resources can be deleted from the console.
type Deleter interface {
	// Delete removes one resource by the name List reported.
	Delete(ctx context.Context, project, name string) error
}

// DeleteLabeler is a Deleter whose rows' menus and pages name the resource
// in Delete, as Google's Log Router has Delete sink and Logs Storage Delete
// bucket (#1863).
type DeleteLabeler interface {
	Deleter
	DeleteLabel() string
}

// RowMenuOrderer orders a list row's menu (#1863): the row's action IDs,
// with RowMenuEdit and RowMenuDelete for its Edit and Delete, as Google's
// Log Router reads View sink details, Edit sink, Disable sink, Delete
// sink, Troubleshoot sink. Items it does not name follow, in their order.
type RowMenuOrderer interface {
	RowMenuOrder() []string
}

// The RowMenuOrder names of a row's Edit and Delete.
const (
	RowMenuEdit   = "edit"
	RowMenuDelete = "delete"
)

// DeleteWorder is a Deleter whose delete reads as Google's in two more
// places (#1848): the list's header button over the checked rows, and the
// confirmation's button. Cloud Tasks' Queues list has "Select the checkbox
// for the queue ... Click Delete queue. At the prompt, type the queue name,
// and then click Confirm."
type DeleteWorder interface {
	Deleter
	DeleteWords() DeleteWords
}

// DeleteWords are a DeleteWorder's labels; an empty one keeps "Delete".
type DeleteWords struct {
	// Selected is the list's button that deletes the checked rows.
	Selected string
	// Submit is the confirmation dialog's button.
	Submit string
	// Title is the confirmation dialog's title, where Google's names it
	// ("In the Delete notebook dialog, click Confirm"); empty keeps
	// "Delete NAME?".
	Title string
}

// RowEditLeader is a RowEditor whose rows' menus begin with Edit, as
// Google's Triggers menu reads Edit, Disable, Delete (#1854).
type RowEditLeader interface {
	RowEditor
	RowEditFirst() bool
}

// RowDeleteIconer is a Deleter whose rows' Delete is a trash icon on the
// row rather than an item of its menu: Google's private pools list has "In
// the row with your private pool, click the trash icon" (#1854).
type RowDeleteIconer interface {
	Deleter
	RowDeleteIcon() bool
}

// SelectionLister is a list screen whose rows marked Selectable can be
// checked and acted on together (#1854): History's Approve takes every
// checked build awaiting approval. Its actions reach ActAt with an empty
// path, the checked rows' names one per line in the field each action's
// SelectionField names.
type SelectionLister interface {
	PathActor
	ListSelectActions(ctx context.Context, project string) []Action
}

// listSelectActions are a provider's list-screen selection actions.
func listSelectActions(ctx context.Context, p Provider, project string) []Action {
	if sl, ok := p.(SelectionLister); ok {
		return sl.ListSelectActions(ctx, project)
	}
	return nil
}

// RowEditor is an Editor whose list rows' menus open the edit form too,
// under this label, as Google's Log Router has Edit sink in each sink's
// menu (#1863). The form is the one the resource's page offers.
type RowEditor interface {
	Editor
	RowEditLabel() string
}

// Actor is a provider with named per-resource actions, such as pausing a
// queue.
type Actor interface {
	// Actions returns the actions available on a resource, by id and label.
	// Returning none means the resource has no actions, not that the screen
	// should invent some.
	Actions(resource Resource) []Action
	// Act performs one.
	Act(ctx context.Context, project, name, action string) error
}

// Action is one named operation on a resource.
type Action struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	// Unavailable, when set, is why the action cannot be performed on this
	// instance: the page draws it disabled in Google's place with the reason
	// (#1857: a GKE cluster's Edit, Upgrade and Delete), and the provider
	// refuses it.
	Unavailable string `json:"unavailable,omitempty"`
	// Destructive marks an action that discards data, so the client can
	// confirm it and name what is about to be affected.
	Destructive bool `json:"destructive,omitempty"`
	// ConfirmStyle is how a Destructive action is confirmed where Google's
	// console confirms it otherwise than by the name typed back (#1931): a
	// DeleteConfirm style, as BigQuery's Delete table asks for the word
	// delete and a Datastore entity's Delete for nothing typed.
	ConfirmStyle string `json:"confirmStyle,omitempty"`
	// Title is the action's dialog title where Google's is not the
	// action's label: Cloud SQL's Create database opens "New database"
	// (#1860). Empty is "<Label> for <name>".
	Title string `json:"title,omitempty"`
	// ConfirmTitle is the confirmation's title where Google's names the
	// kind of resource rather than the one acted on: Cloud SQL's Stop asks
	// "Stop database instance?" (#1860). Empty is "<Label> <name>?".
	ConfirmTitle string `json:"confirmTitle,omitempty"`
	// ConfirmWord is what a "name" confirmation asks to be typed back where
	// it is not the last segment of the path acted on: a secret version's
	// Destroy asks for the secret's ID, "enter the secret ID to confirm"
	// (#1850), whether it is chosen from the version's row or checked on the
	// secret's Versions tab; a key version row's Destroy asks for the key's
	// name, as the key page's Destroy does (#2053).
	ConfirmWord string `json:"confirmWord,omitempty"`
	// Confirm is what performing the action changes or puts at stake, and
	// asks for the resource's name back before anything is sent.
	//
	// On an action that changes state without deleting anything, submitting
	// its form confirms first, naming this: a Pub/Sub Seek changes which
	// messages a subscription redelivers (#787). On a Destructive action it is
	// what the confirmation says is at stake, and the button then carries the
	// action's own label rather than "Delete": locking a bucket's retention
	// policy deletes nothing and can never be undone (#789).
	Confirm string `json:"confirm,omitempty"`
	// Fields are the inputs the action needs. An action with none is performed
	// on click; one with fields opens a form first.
	//
	// "Add a version" needs a payload, "update traffic" needs a percentage.
	// Without this an action could only ever be a verb with no object, so
	// every operation that takes a value had to be modelled as a create or
	// left out.
	Fields []Field `json:"fields,omitempty"`
	// Leaves marks an action that removes the resource whose page offers it,
	// so the client goes up to the page above on success rather than
	// reloading a page whose resource is gone.
	Leaves bool `json:"leaves,omitempty"`
	// SelectionField names the field a selection action's selected rows are
	// written into (Listing.SelectActions).
	SelectionField string `json:"selectionField,omitempty"`
	// Submit is the dialog's submit label when it is not the action's own:
	// Google's Manage traffic dialog ends in Save (#1852).
	Submit string `json:"submit,omitempty"`
	// SubmitCount, when set, makes the submit label follow how many of
	// the form's checkboxes whose names start with its Prefix are checked,
	// as Google's Dataform New commit ends in "Commit All changes" with no
	// file selected and "Commit X changes" with X (#2299).
	SubmitCount *SubmitCount `json:"submitCount,omitempty"`
	// Href, when set, makes the action a link: it opens this console
	// route instead of being performed, as a topic row's Create
	// subscription opens the Create subscription page with the topic filled
	// in (#1847). The action route never receives it. On a selection
	// action, the checked rows go in the address as SelectionField's
	// parameter, comma-separated: Roles' Create custom role from selection
	// opens Create custom role with ?roles= (#2013). An absolute URL on
	// another origin opens in a new window: Developer Connect's Connect
	// your account opens the provider's consent page (#2105).
	Href string `json:"href,omitempty"`
	// OpenWindow, when set, makes the action open a page on another origin
	// the console mints a link to: a POST to this console API path answers
	// {"url"}, which opens in a new window, as Workbench's Open JupyterLab
	// opens the instance's JupyterLab (#2198) with a one-time code.
	OpenWindow string `json:"openWindow,omitempty"`
	// Terminal, when set, makes the action Google's Run in Cloud Shell: it
	// opens the console's terminal (#781) and runs this command line in its
	// active tab, as a Testing tab's test command runs (#2049). The action
	// route never receives it.
	Terminal string `json:"terminal,omitempty"`
	// Then, when set, is the console route the form's action opens once it
	// succeeds, each {field} in it replaced by the value submitted for that
	// field: Write a function's Create lands on the function's Source tab,
	// as Google's does (#1853).
	Then string `json:"then,omitempty"`
	// Button draws a row's action as a button on the row, before its
	// menu, as Google's Triggers rows carry Run (#1854).
	Button bool `json:"button,omitempty"`
	// Steps lays the action's form out as Google's numbered steps, its
	// fields' Sections each a step, the later ones opened in turn by a
	// button: "next" for Next, as Google's Create application profile
	// asks for the profile's type first (#1858), "continue" for Continue.
	Steps string `json:"steps,omitempty"`
	// Panel draws the action's form in the info panel beside the list
	// instead of a dialog, its fields' Sections as the panel's tabs, as
	// Google's Audit Logs edits the services checked in its table in an
	// information panel (#2013). A selection action with Panel opens as
	// rows are checked; when one row is checked and that row carries a
	// Panel action of its own, the row's is drawn (its own values), and a
	// row's Panel actions are not in its menu. A list action with Panel
	// opens the panel from its button, as Set Default Configuration does.
	Panel bool `json:"panel,omitempty"`
	// Linked marks an action the page offers only where something links to
	// it, not as a button of its own: a property's ActionText link (Upgrade
	// beside an edition) or an info panel tab's Form (#1859).
	Linked bool `json:"linked,omitempty"`
	// Reveal makes the action show the value at its path through the
	// provider's Revealer, in a dialog ending in Done, as Google's View
	// secret value does from a version row's Actions menu (#1850). The
	// action route never receives it; the reveal route records it.
	Reveal bool `json:"reveal,omitempty"`
	// Page draws the action's form as a page of its own at the resource
	// page's address with ?action=<id>, under the action's Title (or
	// Label), ending in its Submit (or Label) and Cancel, instead of a
	// dialog: Cloud KMS's Create key is a page (#1851), as Google's Secure
	// Source Manager web interface has Create repository (#1856). Cancel
	// and success return to the resource's page, or to Opens'.
	Page bool `json:"page,omitempty"`
	// Menu, on a Section's action, draws it in the ellipsis menu at the
	// top of the tab instead of as a button there, as Google's Cloud Tasks
	// Logs tab has "Click the ellipsis icon > Disable logs" (#2064). The
	// menu is the row menus' own: Escape closes it and gives focus back to
	// its trigger. Any provider's tab may use it.
	Menu bool `json:"menu,omitempty"`
	// Opens, on a Page action, names the field whose value is the ID of
	// the row the action made, which the console opens when it is done:
	// Create repository goes on to the new repository's page.
	Opens string `json:"opens,omitempty"`
	// Column, on a list row's action, draws the row's value in that column
	// as a link performing the action, instead of an item of the row's
	// menu, as Google's Buckets list has the Requester pays column's On or
	// Off open the window that turns it on or off (#1868).
	Column string `json:"column,omitempty"`
}

// PathActor is a provider with actions on the resources inside a resource.
//
// Actor addresses a resource by the name List reported, which reaches exactly
// the top level. A secret version, a Cloud Run revision and a Pub/Sub
// subscription all live below it, and all three have operations that matter.
type PathActor interface {
	// DetailActions returns what can be done to the resource at a path.
	//
	// The server attaches these to the Detail it serves, so the page draws them
	// without a second round trip, and calls this again before performing one —
	// so a request cannot reach an operation the page would not have offered.
	//
	// It takes the project because what is available usually depends on the
	// resource's current state: enabling an enabled secret version and
	// destroying a destroyed one are both buttons that exist only to fail, and
	// deciding that needs a read.
	DetailActions(ctx context.Context, project string, path []string) []Action
	// ActAt performs one. The values are the action's own fields, empty for an
	// action that declared none.
	ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error
}

// ResultActor is a PathActor whose actions can answer with rows.
//
// Pulling from a subscription is an action — it changes what the next pull
// returns — and its whole point is what it returned. Without a result the
// console could only say "pull applied", which is the pull done and its
// messages thrown away.
//
// The rows go to the response only. The operations ledger records that the
// action ran, never what it returned: message data is the application's, and
// the ledger is kept and shown long after the dialog is closed.
type ResultActor interface {
	PathActor
	// ActAtResult performs an action and returns its rows, or nil for an
	// action with nothing to show.
	ActAtResult(ctx context.Context, project string, path []string, action string, values map[string]string) (*Listing, error)
}

// StartingActor is a PathActor with actions that answer once the
// long-running operation they begin has started, as Google's API and its
// console do: a model's Deploy to endpoint returns its operation at once,
// and the deployment goes on, shown in the console's notifications, for as
// long as the container takes to answer its health route. Waiting for it
// inside the request outlasted the page's 70 seconds for a mutation on a
// loaded machine (main CI 44966435794).
//
// The console's own record of the operation stays PENDING until the wait
// StartAt returns has ended, then is SUCCEEDED or FAILED with its error,
// so Activity follows the deployment to its end.
type StartingActor interface {
	PathActor
	// Starts reports whether action is one StartAt performs.
	Starts(action string) bool
	// StartAt begins action and returns the wait for its operation's end,
	// which runs after the response, under the provider's mutation budget.
	StartAt(ctx context.Context, project string, path []string, action string, values map[string]string) (func(context.Context) error, error)
}

// Revealer is a provider that can return a resource's own secret value.
//
// Separate from Detail on purpose. A payload included in a detail response is
// on screen because the page was opened, which means it is in the browser's
// memory and in the network log of anyone who happened to be looking. This is a
// route of its own so that showing a secret is an action somebody took,
// recorded in the operations ledger like any other, and never a side effect of
// navigation.
type Revealer interface {
	// Reveal returns the value at a path. The label names what is being
	// returned, for the dialog that shows it.
	Reveal(ctx context.Context, project string, path []string) (label, value string, err error)
	// CanReveal reports whether the path has a value to show, so the button is
	// absent rather than present and refusing.
	CanReveal(path []string) bool
}

// Editor is a provider whose resources can be changed in place.
//
// Creation and deletion were the only mutations the console could express, so
// every setting a resource has — a queue's rate limits, a subscription's ack
// deadline, a bucket's lifecycle — was readable and then permanently fixed.
// A provider that does not implement this gets no edit button.
type Editor interface {
	// Edit applies changed values to the resource at a path. The values are
	// the ones the form declared; a provider validates them rather than
	// trusting the client to have done it, because the form is a convenience
	// and the API is the authority.
	Edit(ctx context.Context, project string, path []string, values map[string]string) error
}

// Status is what the dashboard reports about the instance.
type Status struct {
	Instance string `json:"instance"`
	// DefaultProject is the project the console selects when the URL names
	// none.
	//
	// Without it the picker opened on "All projects", and the three services
	// that list per project answered with an error apiece — so a fresh
	// console's first screen was a wall of red on an instance that was
	// working perfectly. A console always has a project selected; that is
	// what the picker is for.
	DefaultProject string            `json:"defaultProject,omitempty"`
	Ready          bool              `json:"ready"`
	State          string            `json:"state"`
	Cluster        string            `json:"cluster"`
	Kubernetes     string            `json:"kubernetes,omitempty"`
	Namespace      string            `json:"namespace"`
	Mode           string            `json:"mode"`
	Services       []ServiceStatus   `json:"services"`
	Endpoints      map[string]string `json:"endpoints"`
	Components     map[string]bool   `json:"components,omitempty"`
	// Identity is the service account the generated credentials present, and
	// where they live.
	//
	// The account menu said "cloudburrow-local", hard-coded in the HTML, while
	// the credentials actually written name the project — so on any instance whose
	// project was not the default the console displayed an identity no client
	// would ever present. The menu now shows what the instance issued.
	Identity *Identity `json:"identity,omitempty"`
	// Tunnels reports each forwarder's live state.
	//
	// The component map latched at startup, so a tunnel whose pod went away
	// still read as ready — the dashboard answered "did this ever work"
	// while looking like it answered "is this working".
	Tunnels []TunnelStatus `json:"tunnels,omitempty"`
}

// Identity is what the instance's generated credentials claim to be.
//
// Nothing here is a secret: the email and the file path are what a client would
// print from the ADC fixture, and the private key is never read by the console
// at all. Stating them is the point — a developer debugging an auth problem needs
// to know which identity their tooling picked up.
type Identity struct {
	// ServiceAccount is the email the ADC fixture presents.
	ServiceAccount string `json:"serviceAccount"`
	// Project is the project the fixture is scoped to.
	Project string `json:"project,omitempty"`
	// CredentialsPath is where the fixture was written, so a developer can point
	// tooling at it.
	CredentialsPath string `json:"credentialsPath,omitempty"`
	// Authenticates is false on every CloudBurrow instance and is sent anyway, so
	// the claim is data the screen reads rather than a sentence the screen
	// invents.
	Authenticates bool `json:"authenticates"`
}

// TunnelStatus is one port-forward, as it is right now.
type TunnelStatus struct {
	Name string `json:"name"`
	Host string `json:"host,omitempty"`
	// Running is the current state of the supervised process, not the value
	// it had when the instance started.
	Running bool `json:"running"`
	// Restarts counts re-establishments. Surviving a restart and never
	// noticing one are different states, and a backend that flaps should be
	// visible as flapping rather than merely survivable.
	Restarts int `json:"restarts"`
}

// ServiceStatus is one service's availability.
type ServiceStatus struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Enabled bool   `json:"enabled"`
	// Reason explains a disabled service, so a greyed-out entry is never
	// unexplained.
	Reason string `json:"reason,omitempty"`
}

// StatusSource supplies the instance status.
type StatusSource func(ctx context.Context) Status

// Server serves the console.
type Server struct {
	addr      string
	providers map[string]Provider
	order     []string
	status    StatusSource
	logs      *Recorder
	// playground is never nil; an unconfigured one reports that local AI is
	// off rather than making every call site check.
	playground *Playground
	// prediction is the online prediction screen (#869); never nil, and one
	// with no source offers no screen.
	prediction *Prediction
	// localModels, when set, offers the Local models page (#1306).
	localModels LocalModels
	hfModels    *hfmodels.Manager
	// garden and hfDeploy are Model Garden's Hugging Face deployments
	// (#1840, hfdeploy.go); nil offers no Deploy.
	garden    *modelgarden.Manager
	hfDeploy  HFDeployer
	hfProject string
	// market is the Marketplace (#2149, marketplace.go); nil offers none.
	market *Marketplace
	// hfGKE lists the Kubernetes Engine clusters a model's GKE deployment
	// can go to (#2148), nil when the API is not served.
	hfGKE   HFGKE
	metrics MetricsSource
	// series is the retained history the charts draw. Nil means this
	// instance keeps none, which the endpoint says rather than returning an
	// empty array that looks like an idle cluster.
	series *Series
	// requests feeds the Request Log. Nil shows it empty, with no services.
	requests RequestSource
	// reqMetrics is the request charts' history; nil when not collected.
	reqMetrics *requestSeries
	// faultsAdmin is the admin API's handler, which the fault screen calls
	// in process with the page's own token (#800); nil offers no screen.
	faultsAdmin     http.Handler
	faultsTokenFile string
	// logDeleter is Cloud Logging's DeleteLog, behind the Logs Explorer's
	// Delete log (#799); nil offers none.
	logDeleter LogDeleter
	// logViews reads Cloud Logging through a log view, for the Logs
	// Explorer's view scope (#1410); nil offers none.
	logViews LogViewReader
	// logNames lists a parent's log names, for the Logs Explorer's Log name
	// picker (#1554).
	logNames LogNameLister
	// recentQueries are Cloud Logging's per-user recent queries (#2031).
	recentQueries RecentQueries
	// linter is the IAM API's LintPolicy, for the condition editor's Run
	// Linter (#1756, iamlint.go); nil offers none.
	linter PolicyLinter
	// settings are the console's own server-side settings, such as the
	// upload limit.
	settings settings
	// stateLoadLimit replaces StateLoadLimit when set, so a test can reach
	// the bound without a 5 GiB body.
	stateLoadLimit int64
	// connect is the Connect page's source (#802); nil offers no page.
	connect ConnectSource

	// terminal is the cluster shell behind the top bar's drawer (#781), and
	// termSessions the shells open in it; termMu guards both.
	termMu       sync.Mutex
	terminal     Terminal
	termSessions *terminalSessions

	// jupyter is the Workbench instances' JupyterLab proxy (#2198,
	// jupyterproxy.go).
	jupyter jupyterState

	// instanceSrc performs the Instance page's state save and load, reset
	// and seed through the admin API, with the page's own token (#801); nil
	// offers no page. instanceTokenFile is where the token is, not the token.
	instanceSrc InstanceSource
	// mail is the local mail sink (mail.go), or nil; clocks the Instance
	// page's service clocks.
	mail   MailSource
	clocks []Clock
	// communication is the Communication page's preferences
	// (communication.go, #2480), or nil.
	communication     CommunicationSource
	instanceTokenFile string
	// computeSrc is where the instance's compute runs (#2209); nil is this
	// machine's Docker.
	computeSrc ComputeSource
	// emulatorBuilds reports which emulator builds the instance runs
	// (#2392); nil when the console is not attached to an instance.
	emulatorBuilds func() []emulatorbuild.Build

	// cloud is bring your own cloud (#2209): Settings > Compute and
	// Compute capacity; nil offers no page. cloudAuth checks the admin
	// token; nil uses instanceSrc's.
	cloud         *byoc.Manager
	cloudInstance string
	cloudAuth     ComputeAuthorizer
	// mover runs Compute capacity's Move (cloudmove.go); nil offers none.
	mover ComputeMover

	// signin is the instance's browser sign-in (#3392, signin.go): when
	// set, the console is served only to a signed-in browser.
	signin *browsersession.Store

	mu   sync.Mutex
	ln   net.Listener
	srv  *http.Server
	done chan struct{}
}

// New returns a console server bound to addr.
func New(addr string, status StatusSource, providers ...Provider) *Server {
	s := &Server{
		addr: addr, providers: map[string]Provider{}, status: status,
		logs:       NewRecorder(DefaultLogLimit, nil),
		playground: &Playground{},
		prediction: &Prediction{},
	}
	for _, p := range providers {
		if p == nil {
			continue
		}
		s.providers[p.ID()] = p
		s.order = append(s.order, p.ID())
	}
	return s
}

func (s *Server) Name() string { return "console" }

// Logs exposes the recorder, so the process can feed it what it observes.
func (s *Server) Logs() *Recorder { return s.logs }

// Addr returns the resolved address, or "" before Start.
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// URL returns the address a developer opens, or "" before Start.
func (s *Server) URL() string {
	if addr := s.Addr(); addr != "" {
		return "http://" + addr
	}
	return ""
}

// Handler builds the routes. Exported so tests drive it without a listener.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/status", s.handleStatus)
	mux.HandleFunc("GET /api/services", s.handleServices)
	mux.HandleFunc("GET /api/resources/{service}", s.handleResources)
	mux.HandleFunc("GET /api/detail/{service}", s.handleDetail)
	mux.HandleFunc("POST /api/resources/{service}", s.handleCreate)
	mux.HandleFunc("POST /api/resources/{service}/check", s.handleCreateCheck)
	mux.HandleFunc("GET /api/createform/{service}", s.handleCreateFormFor)
	mux.HandleFunc("DELETE /api/resources/{service}", s.handleDelete)
	mux.HandleFunc("POST /api/actions/{service}", s.handleAction)
	mux.HandleFunc("POST /api/actions/{service}/upload", s.handleActionUpload)
	mux.HandleFunc("PATCH /api/resources/{service}", s.handleEdit)
	mux.HandleFunc("POST /api/reveal/{service}", s.handleReveal)
	mux.HandleFunc("POST /api/permissions/{service}", s.handlePermissions)
	mux.HandleFunc("POST /api/iam/lint", s.handleLintCondition)
	mux.HandleFunc("GET /api/page/{service}", s.handlePage)
	mux.HandleFunc("POST /api/query/{service}", s.handleQuery)
	mux.HandleFunc("POST /api/studio/{service}", s.handleStudio)
	mux.HandleFunc("GET /api/logs", s.handleLogs)
	mux.HandleFunc("GET /api/logs/buckets", s.handleLogBuckets)
	mux.HandleFunc("GET /api/logs/names", s.handleLogNames)
	mux.HandleFunc("GET /api/logs/scopes", s.handleLogScopes)
	mux.HandleFunc("GET /api/logs/recent-queries", s.handleRecentQueries)
	mux.HandleFunc("POST /api/logs/recent-queries", s.handleRecentQueries)
	mux.HandleFunc("DELETE /api/logs", s.handleDeleteLog)
	mux.HandleFunc("GET /api/operations", s.handleOperations)
	mux.HandleFunc("GET /api/instance", s.handleInstance)
	mux.HandleFunc("GET /api/instance/compute", s.handleCompute)
	mux.HandleFunc("GET /api/instance/emulators", s.handleEmulatorBuilds)
	mux.HandleFunc("POST /api/instance/compute/reconnect", s.handleComputeReconnect)
	mux.HandleFunc("POST /api/instance/save", s.handleStateSave)
	mux.HandleFunc("POST /api/instance/load", s.handleStateLoad)
	mux.HandleFunc("POST /api/instance/reset", s.handleInstanceReset)
	mux.HandleFunc("POST /api/instance/seed", s.handleInstanceSeed)
	s.cloudRoutes(mux)
	mux.HandleFunc("GET /api/mail", s.handleMail)
	mux.HandleFunc("GET /api/communication", s.handleCommunication)
	mux.HandleFunc("POST /api/communication", s.handleCommunicationSet)
	mux.HandleFunc("GET /api/mail/{id}", s.handleMailMessage)
	mux.HandleFunc("GET /api/mail/{id}/attachments/{n}", s.handleMailAttachment)
	mux.HandleFunc("DELETE /api/mail", s.handleMailDelete)
	mux.HandleFunc("GET /api/clocks", s.handleClocks)
	mux.HandleFunc("GET /api/myip", s.handleMyIP)
	mux.HandleFunc("POST /api/clocks/{id}", s.handleClockAdvance)
	mux.HandleFunc("GET /api/metrics", s.handleMetrics)
	mux.HandleFunc("GET /api/metrics/series", s.handleSeries)
	mux.HandleFunc("GET /api/metrics/requests", s.handleRequestMetrics)
	mux.HandleFunc("GET /api/search", s.handleSearch)
	mux.HandleFunc("GET /api/ai/playground", s.handlePlayground)
	mux.HandleFunc("POST /api/ai/playground", s.handlePlaygroundGenerate)
	mux.HandleFunc("POST /api/ai/playground/tokens", s.handlePlaygroundTokens)
	mux.HandleFunc("/api/ai/playground/caches", s.handlePlaygroundCaches)
	mux.HandleFunc("GET /api/ai/embeddings", s.handleEmbeddingsStatus)
	mux.HandleFunc("POST /api/ai/embeddings", s.handleEmbeddingsPredict)
	mux.HandleFunc("GET /api/ai/local-models", s.handleLocalModels)
	mux.HandleFunc("GET /api/ai/model-garden", s.handleModelGarden)
	mux.HandleFunc("GET /api/ai/agent-garden", s.handleAgentGarden)
	mux.HandleFunc("GET /api/ai/hf-models", s.handleHFModels)
	mux.HandleFunc("GET /api/ai/hf-models/lookup", s.handleHFLookup)
	mux.HandleFunc("GET /api/ai/hf-hub/models", s.handleHFHubSearch)
	mux.HandleFunc("GET /api/ai/hf-hub/model", s.handleHFHubCard)
	mux.HandleFunc("GET /api/ai/hf-hub/gke", s.handleHFGKEPlan)
	mux.HandleFunc("POST /api/ai/hf-hub/gke-deploy", s.handleHFGKEDeploy)
	mux.HandleFunc("POST /api/ai/hf-models/{action}", s.handleHFAction)
	mux.HandleFunc("GET /api/ai/hf-deployments", s.handleHFDeployments)
	mux.HandleFunc("POST /api/ai/hf-deployments/{action}", s.handleHFDeploymentAction)
	s.marketplaceRoutes(mux)
	mux.HandleFunc("POST /api/ai/local-models/{id}/{action}", s.handleLocalModelAction)
	mux.HandleFunc("GET /api/ai/predict", s.handlePredictStatus)
	mux.HandleFunc("POST /api/ai/predict", s.handlePredict)
	mux.HandleFunc("POST /api/ai/predict/direct-raw", s.handleDirectRawPredict)
	mux.HandleFunc("POST /api/ai/predict/explain", s.handleExplain)
	mux.HandleFunc("GET /api/stream", s.handleStream)
	mux.HandleFunc("GET /api/requests", s.handleRequests)
	mux.HandleFunc("GET /api/faults", s.handleFaults)
	mux.HandleFunc("POST /api/faults", s.handleAddFault)
	mux.HandleFunc("DELETE /api/faults", s.handleDeleteFault)
	mux.HandleFunc("GET /api/settings", s.handleSettings)
	mux.HandleFunc("PUT /api/settings", s.handleSettings)
	mux.HandleFunc("POST /api/objects/{service}/upload", s.handleUpload)
	mux.HandleFunc("GET /api/objects/{service}/download", s.handleDownload)
	mux.HandleFunc("GET /api/objects/{service}/preview", s.handlePreview)
	mux.HandleFunc("GET /api/objects/{service}/media", s.handleMedia)
	mux.HandleFunc("GET /api/objects/{service}/versions", s.handleVersions)
	mux.HandleFunc("DELETE /api/objects/{service}", s.handleDeleteObject)
	mux.HandleFunc("GET /api/terminal", s.handleTerminalStatus)
	mux.HandleFunc("GET /api/terminal/socket", s.handleTerminalSocket)
	mux.HandleFunc("POST /api/workbench/open", s.handleWorkbenchOpen)
	mux.HandleFunc("GET /api/about", s.handleAbout)
	mux.HandleFunc("GET /api/connect", s.handleConnect)
	mux.HandleFunc("GET /api/diagnose", s.handleDiagnose)

	ui, err := fs.Sub(assets, "assets")
	if err != nil {
		// The assets are embedded at build time; a failure here means the
		// binary is malformed, and serving a console with no UI would be
		// worse than saying so.
		panic("console assets are missing from the binary: " + err.Error())
	}
	files := http.FileServer(http.FS(ui))

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// Every non-asset path serves the shell, so a deep link opened
		// directly renders rather than 404ing. The client router then reads
		// the path.
		if isAsset(r.URL.Path) {
			files.ServeHTTP(w, r)
			return
		}
		// Vertex AI's pages moved when Google renamed it Agent Platform
		// (#1839); an address saved before then still lands on its page.
		if to, ok := RenamedAIPath(r.URL.Path); ok {
			if r.URL.RawQuery != "" {
				to += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, to, http.StatusMovedPermanently)
			return
		}
		s.serveShell(w, r)
	})

	// The Host check runs first: sameOriginOnly compares Origin with Host,
	// which proves nothing when both name a rebound attacker domain (#676).
	// A Workbench instance's proxy host is its JupyterLab (#2198), which
	// has its own session, granted only through this console's API. Every
	// other request needs the browser's sign-in (#3392), checked after the
	// cross-site refusal so a sign-in link cannot be used by another site.
	return hostguard.Wrap(s.withJupyter(sameOriginOnly(s.signedIn(noStore(withScope(mux))))))
}

func isAsset(path string) bool {
	for _, ext := range []string{".css", ".js", ".svg", ".png", ".ico", ".woff2", ".map"} {
		if strings.HasSuffix(path, ext) {
			return true
		}
	}
	return false
}

func (s *Server) serveShell(w http.ResponseWriter, r *http.Request) {
	body, err := assets.ReadFile("assets/index.html")
	if err != nil {
		http.Error(w, "console assets are missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// A console that loaded remote code would defeat the point of shipping
	// the assets: it would stop working offline and would widen what the page
	// can reach. The policy is enforced rather than merely intended.
	w.Header().Set("Content-Security-Policy",
		"default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; "+
			"connect-src 'self'; font-src 'self'; object-src 'none'; base-uri 'none'; "+
			"form-action 'none'; frame-ancestors 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	_, _ = w.Write(body)
}

// noStore keeps the browser from caching live state.
//
// A cached resource list is worse than a slow one: it shows a developer a
// bucket they deleted and lets them conclude the delete did not work.
func noStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

// sameOriginOnly rejects cross-site requests to the API.
//
// The console binds loopback, but loopback is reachable from any page the
// developer's browser has open. Without this, a visited website could drive
// the API — including deletes — because the browser would send the request
// happily. Sec-Fetch-Site is checked because it cannot be set by script.
func sameOriginOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			next.ServeHTTP(w, r)
			return
		}
		switch r.Header.Get("Sec-Fetch-Site") {
		case "", "same-origin", "none":
			// Empty covers clients that send no fetch metadata at all, such
			// as curl, which is not a browser and cannot be driven by a
			// visited page.
		default:
			http.Error(w, "cross-site requests to the console API are refused",
				http.StatusForbidden)
			return
		}
		// A cross-origin browser request also carries Origin; anything other
		// than our own is refused even if fetch metadata was stripped.
		if origin := r.Header.Get("Origin"); origin != "" {
			if !sameHost(origin, r.Host) {
				http.Error(w, "cross-origin requests to the console API are refused",
					http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func sameHost(origin, host string) bool {
	trimmed := strings.TrimPrefix(strings.TrimPrefix(origin, "http://"), "https://")
	return trimmed == host
}

// readBudget bounds every read the console serves.
//
// A hung backend has to surface as an error the screen can show. An unbounded
// read leaves a skeleton shimmering with no elapsed time, no cancel and no
// eventual failure — the one state that fails invisibly, which is exactly what
// this console is not allowed to do.
const readBudget = 20 * time.Second

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if s.status == nil {
		writeJSON(w, http.StatusOK, Status{})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), readBudget)
	defer cancel()
	writeJSON(w, http.StatusOK, s.status(ctx))
}

func (s *Server) handleServices(w http.ResponseWriter, r *http.Request) {
	out := make([]map[string]any, 0, len(s.order))
	for _, id := range s.order {
		p := s.providers[id]
		caps := s.capabilitiesOf(p)
		out = append(out, map[string]any{
			"id": p.ID(), "title": p.Title(),
			"create": caps.Create, "delete": caps.Delete, "detail": caps.Detail,
			"query": caps.Query, "edit": caps.Edit, "reveal": caps.Reveal,
			"deleteLabel": caps.DeleteLabel, "deleteConfirm": caps.DeleteConfirm,
			"deleteSelected": caps.DeleteSelected, "deleteSubmit": caps.DeleteSubmit, "deleteTitle": caps.DeleteTitle, "editRow": caps.EditRow, "editRowFirst": caps.EditRowFirst,
			"deleteIcon": caps.DeleteIcon, "rowMenuOrder": caps.RowMenuOrder, "page": caps.Page, "scope": caps.Scope, "filters": caps.Filters,
		})
		// A provider whose mutations outlast the default minute says how
		// long, so the page's own deadline on them is that budget plus its
		// slack rather than the default 70 s, which cut a Cloud Run deploy
		// still pulling its image short (#2259).
		if b := budgetFor(p); b > mutationBudget {
			out[len(out)-1]["mutationBudgetMs"] = b.Milliseconds()
		}
	}
	// The playground is advertised only when local AI is configured, so the
	// navigation never offers a screen that cannot work. It is not a
	// provider — it has no listing — so it is appended rather than being
	// forced into the provider interface.
	if s.playground.Configured() {
		out = append(out, map[string]any{
			"id": "playground", "title": "AI Playground", "create": false, "delete": false,
		})
	}
	if s.playground.embeddingsConfigured() {
		out = append(out, map[string]any{
			"id": "ai-embed", "title": "Embeddings", "create": false, "delete": false,
		})
	}
	if s.localModels != nil {
		out = append(out, map[string]any{
			"id": "ai-local", "title": "Local models", "create": false, "delete": false,
		})
	}
	// Online prediction likewise, only where Cloud Run can run a prediction
	// container (#869).
	if s.prediction.Configured() {
		out = append(out, map[string]any{
			"id": "ai-predict", "title": "Online prediction", "create": false, "delete": false,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"services": out})
}

func (s *Server) handleResources(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("service")
	p, ok := s.providers[id]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error": fmt.Sprintf("no such service %q", id),
		})
		return
	}
	project := r.URL.Query().Get("project")

	// A bounded read: a hung backend must surface as an error the screen can
	// show, not as a request that never returns.
	ctx, cancel := context.WithTimeout(r.Context(), readBudget)
	defer cancel()

	var listing Listing
	var err error
	filter := r.URL.Query().Get("filter")
	if fl, ok := p.(FilterLister); ok {
		listing, err = fl.ListFiltered(ctx, project, filter)
	} else if filter != "" {
		// A filter this screen cannot apply is refused, not ignored: every
		// row would come back and read as a filter that matched them all.
		err = fmt.Errorf("%s takes no filter", p.Title())
	} else {
		listing, err = p.List(ctx, project)
	}
	if err != nil {
		// Reported as an unavailable listing rather than an HTTP error, so
		// the screen can render its error state with the cause instead of
		// showing an empty table. The collections are still empty arrays
		// rather than null, so a client that iterates before checking does
		// not fall over on top of the failure it was about to report.
		writeJSON(w, http.StatusOK, Listing{
			Unavailable: userMessage(err),
			Columns:     []string{}, Items: []Resource{},
		})
		return
	}
	if listing.Items == nil {
		listing.Items = []Resource{}
	}
	if listing.Columns == nil {
		listing.Columns = []string{}
	}
	// Per-resource actions are attached here rather than by the client, so
	// an action only appears when the provider actually offers it.
	if actor, ok := p.(Actor); ok {
		for i := range listing.Items {
			listing.Items[i].Actions = actor.Actions(listing.Items[i])
		}
	}
	listing.Actions = listActions(ctx, p, project)
	if marked := listSelectActions(ctx, p, project); len(marked) > 0 {
		listing.SelectActions = append(listing.SelectActions, marked...)
		listing.SelectMarked = true
	}
	writeJSON(w, http.StatusOK, listing)
}

// userMessage renders an error for a screen.
//
// A gRPC error stringifies as `rpc error: code = AlreadyExists desc = Topic
// already exists`, which puts the transport in front of the thing the
// developer needs to read. The code still matters — it says whether this is
// their mistake or ours — so it is kept and the envelope is dropped.
func userMessage(err error) string {
	if err == nil {
		return ""
	}
	// A deadline says nothing about what went wrong, so it is translated into
	// the only fact the user has: nothing came back. "context deadline
	// exceeded" on a screen sends a developer looking for a bug in their own
	// code. No duration is quoted here because the budgets differ by handler,
	// and one of them being wrong on screen is worse than neither being there.
	if errors.Is(err, context.DeadlineExceeded) {
		return "the local instance did not answer in time"
	}
	if st, ok := status.FromError(err); ok && st.Code() != codes.Unknown && st.Code() != codes.OK {
		if st.Code() == codes.DeadlineExceeded {
			return "the local instance did not answer in time"
		}
		return fmt.Sprintf("%s: %s", st.Code(), st.Message())
	}
	return err.Error()
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// Start binds the listener and serves. It does not block.
func (s *Server) Start(ctx context.Context) error {
	ln, err := portrange.ListenContext(ctx, "tcp", s.addr)
	if err != nil {
		return fmt.Errorf("bind console address %s: %w", s.addr, err)
	}

	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	done := make(chan struct{})

	s.mu.Lock()
	s.ln, s.srv, s.done = ln, srv, done
	s.mu.Unlock()

	go func() {
		defer close(done)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			_ = err
		}
	}()
	return nil
}

// Stop shuts the console down.
func (s *Server) Stop(ctx context.Context) error {
	s.mu.Lock()
	srv, done := s.srv, s.done
	s.srv = nil
	s.mu.Unlock()

	// A terminal's connection is hijacked, so Shutdown neither waits for
	// nor closes it; the shells are ended here.
	s.sessions().closeAll()
	if srv == nil {
		return nil
	}
	err := srv.Shutdown(ctx)
	if err != nil {
		_ = srv.Close()
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
	return err
}

// capabilities describes what a provider supports, so the client renders only
// controls that will work.
type capabilities struct {
	Create *createForm `json:"create,omitempty"`
	// Query means a statement can be run against this service's resources.
	Query  *queryCapability `json:"query,omitempty"`
	Delete bool             `json:"delete,omitempty"`
	// DeleteLabel is the Delete item's label where the provider names it
	// (DeleteLabeler), and EditRow the label of the rows' Edit item
	// (RowEditor), empty for none.
	DeleteLabel string `json:"deleteLabel,omitempty"`
	// DeleteConfirm is how the delete dialog is confirmed, as Google's
	// console confirms this kind's (deleteconfirm.go): "delete", "DELETE",
	// "confirm" (Delete alone), or empty for the name typed back.
	DeleteConfirm string `json:"deleteConfirm,omitempty"`
	// DeleteSelected and DeleteSubmit are a DeleteWorder's labels for the
	// checked rows' Delete and the confirmation's button (#1848).
	DeleteSelected string `json:"deleteSelected,omitempty"`
	DeleteSubmit   string `json:"deleteSubmit,omitempty"`
	DeleteTitle    string `json:"deleteTitle,omitempty"`
	EditRow        string `json:"editRow,omitempty"`
	// EditRowFirst puts the rows' Edit first in their menus (RowEditLeader).
	EditRowFirst bool `json:"editRowFirst,omitempty"`
	// RowMenuOrder is RowMenuOrderer's order of a row's menu.
	RowMenuOrder []string `json:"rowMenuOrder,omitempty"`
	// DeleteIcon draws the rows' Delete as a trash icon (RowDeleteIconer).
	DeleteIcon bool `json:"deleteIcon,omitempty"`
	// Detail means a row can be opened to show what is inside it.
	Detail bool `json:"detail,omitempty"`
	// Edit means a resource's detail page can offer an edit form. The form
	// itself comes from the resource, because what may be changed about a
	// queue is not what may be changed about a subscription.
	Edit bool `json:"edit,omitempty"`
	// Reveal means a resource can be asked for its own secret value. Whether a
	// particular resource has one is the resource's answer, not the service's.
	Reveal bool `json:"reveal,omitempty"`
	// Page means a listing that reports more rows can be continued. Whether a
	// particular listing can is said by that listing, with a cursor.
	Page bool `json:"page,omitempty"`
	// Scope is the query parameter a Scoper's screens carry on every request
	// and link, empty for a service scoped by the project alone.
	Scope string `json:"scope,omitempty"`
	// Filters are the query parameters a Filterer's screens carry with
	// the scope (Listing.Filters).
	Filters []string `json:"filters,omitempty"`
}

// QuerySpec is a query surface: either a statement box or a form.
//
// Exactly one of Hint and Fields is set. The client draws whichever it is given
// rather than deciding, because "does this database have a query language" is
// not a question the browser can answer.
type QuerySpec struct {
	Hint   string  `json:"hint,omitempty"`
	Fields []Field `json:"fields,omitempty"`
	Label  string  `json:"label,omitempty"`
	// TabLabels name the run button while a tab of the form's tab strip
	// shows, as Google's Query by GQL runs with Run query where Query by
	// kind runs with Run (#1846); Label otherwise. ClearLabel names the
	// button that clears the results, "Clear results" when empty.
	TabLabels  map[string]string `json:"tabLabels,omitempty"`
	ClearLabel string            `json:"clearLabel,omitempty"`
	// Write is the statement box's read-write mode, where this resource has
	// one. Set per resource by the server from the provider's WriteSpec, so a
	// page offers the mode exactly where the query route will accept it.
	Write *WriteSpec `json:"write,omitempty"`
}

// queryCapability describes a provider's query surface to the client.
//
// Exactly one of Hint and Fields is set. Hint means a statement box, Fields
// means a form; the client draws whichever it is given rather than deciding,
// because "does this database have a query language" is not a question the
// browser can answer.
type queryCapability = QuerySpec

type createForm struct {
	Label  string  `json:"label"`
	Fields []Field `json:"fields"`
	// Title is the create page's heading when it differs from the button,
	// as Google's "Create a bucket" page ends in Create (CreateTitler).
	Title string `json:"title,omitempty"`
	// Submit is the create page's submit label when it differs from the
	// button that opens it (CreateSubmitter).
	Submit string `json:"submit,omitempty"`
	// Page means the form is rendered at its own address instead of in a
	// dialog. Decided here rather than in the client so that "long enough to
	// deserve a page" has one definition.
	Page bool `json:"page,omitempty"`
	// Layout is CreateLayouter's: "page", or empty for numbered steps.
	Layout string `json:"layout,omitempty"`
	// Checks are CreateChecker's buttons.
	Checks []CreateCheck `json:"checks,omitempty"`
	// PerProject means the fields are the selected project's: the page
	// reads them from /api/createform/{service}?project= each time it
	// opens (ProjectCreateFormer), not from these, read once per load.
	PerProject bool `json:"perProject,omitempty"`
	// Then is CreateThener's: the action the made resource's page opens.
	Then string `json:"then,omitempty"`
	// Href is CreateHrefer's: the console page the create button opens.
	Href string `json:"href,omitempty"`
	// CommitStep is CreateCommitter's: the step whose Continue creates.
	CommitStep int `json:"commitStep,omitempty"`
	// Copies is CreateCopier's: the page opened with ?from= is the copy
	// of that resource, its fields read from /api/createform/{service}.
	Copies bool `json:"copies,omitempty"`
}

// ProjectCreateFormer is a Creator whose fields depend on the project, as
// Create trigger's Repository lists the selected project's linked
// repositories (#1854).
type ProjectCreateFormer interface {
	Creator
	CreateFormFor(ctx context.Context, project string) []Field
}

// CreateCopier is a Creator whose create page opens as the copy of one of
// its resources, named by the address's from parameter: Google's Services
// list has Copy, which opens "the service copy page", the create form
// holding the checked service's settings (#1852). CreateFormFrom is that
// form; an error is why the resource cannot be copied.
type CreateCopier interface {
	Creator
	CreateFormFrom(ctx context.Context, project, from string) ([]Field, error)
}

// handleCreateFormFor is a ProjectCreateFormer's fields for a project, or
// a CreateCopier's for the copy of the resource named by from.
func (s *Server) handleCreateFormFor(w http.ResponseWriter, r *http.Request) {
	p, ok := s.providers[r.PathValue("service")]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such service"})
		return
	}
	if from := r.URL.Query().Get("from"); from != "" {
		cc, ok := p.(CreateCopier)
		if !ok {
			writeJSON(w, http.StatusNotImplemented, map[string]string{"error": p.Title() + " has no copy form"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), budgetFor(p))
		defer cancel()
		fields, err := cc.CreateFormFrom(ctx, r.URL.Query().Get("project"), from)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": userMessage(err)})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"fields": fields})
		return
	}
	pf, ok := p.(ProjectCreateFormer)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": p.Title() + " has no per-project create form"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), budgetFor(p))
	defer cancel()
	writeJSON(w, http.StatusOK, map[string]any{"fields": pf.CreateFormFor(ctx, r.URL.Query().Get("project"))})
}

// createPageThreshold is the number of fields past which a create form stops
// being a dialog. Three is the largest form that fits the dialog without
// scrolling at the width the stylesheet gives it.
const createPageThreshold = 3

func (s *Server) capabilitiesOf(p Provider) capabilities {
	var c capabilities
	if creator, ok := p.(Creator); ok {
		label, fields := creator.CreateForm()
		c.Create = &createForm{Label: label, Fields: fields}
		c.Create.Page = len(fields) > createPageThreshold
		if pc, ok := p.(PageCreator); ok && pc.CreateOnPage() {
			c.Create.Page = true
		}
		if ct, ok := p.(CreateTitler); ok {
			c.Create.Title = ct.CreateTitle()
		}
		if cl, ok := p.(CreateLayouter); ok && (cl.CreateLayout() == CreateLayoutPage || cl.CreateLayout() == CreateLayoutNext) {
			c.Create.Layout = cl.CreateLayout()
		}
		if cc, ok := p.(CreateChecker); ok {
			c.Create.Checks = cc.CreateChecks()
		}
		if cs, ok := p.(CreateSubmitter); ok {
			c.Create.Submit = cs.CreateSubmit()
		}
		if _, ok := p.(ProjectCreateFormer); ok {
			c.Create.PerProject = true
		}
		if ct, ok := p.(CreateThener); ok {
			c.Create.Then = ct.CreateThen()
		}
		if cc, ok := p.(CreateCommitter); ok {
			c.Create.CommitStep = cc.CreateCommitStep()
		}
		if _, ok := p.(CreateCopier); ok {
			c.Create.Copies = true
		}
		if ch, ok := p.(CreateHrefer); ok && ch.CreateHref() != "" {
			c.Create.Href = ch.CreateHref()
			c.Create.Page = true
		}
	}
	if e, ok := p.(Executor); ok {
		c.Query = &queryCapability{Hint: e.QueryHint()}
	}
	if b, ok := p.(Builder); ok {
		// The form is per resource, so the capability only says that one
		// exists; the detail page carries the fields for the resource being
		// looked at. A nil path asks the provider for its general shape, which
		// is what the list screen can advertise.
		label, fields := b.QueryForm(nil)
		if len(fields) > 0 {
			c.Query = &queryCapability{Label: label, Fields: fields}
		}
	}
	if _, ok := p.(Deleter); ok {
		c.Delete = true
	}
	if dl, ok := p.(DeleteLabeler); ok {
		c.DeleteLabel = dl.DeleteLabel()
	}
	if c.Delete {
		c.DeleteConfirm = deleteConfirmOf(p)
	}
	if dw, ok := p.(DeleteWorder); ok {
		w := dw.DeleteWords()
		c.DeleteSelected, c.DeleteSubmit, c.DeleteTitle = w.Selected, w.Submit, w.Title
	}
	if rl, ok := p.(RowEditLeader); ok {
		c.EditRowFirst = rl.RowEditFirst()
	}
	if ro, ok := p.(RowMenuOrderer); ok {
		c.RowMenuOrder = ro.RowMenuOrder()
	}
	if di, ok := p.(RowDeleteIconer); ok && c.Delete {
		c.DeleteIcon = di.RowDeleteIcon()
	}
	if re, ok := p.(RowEditor); ok {
		c.EditRow = re.RowEditLabel()
	}
	// Asked of the instance when it can answer, because the interface alone
	// speaks for the type.
	if d, ok := p.(OptionalDriller); ok {
		c.Detail = d.CanDrill()
	} else if _, ok := p.(Driller); ok {
		c.Detail = true
	}
	if _, ok := p.(Editor); ok {
		c.Edit = true
	}
	if _, ok := p.(Revealer); ok {
		c.Reveal = true
	}
	if _, ok := p.(Pager); ok {
		c.Page = true
	}
	if sc, ok := p.(Scoper); ok {
		c.Scope = sc.ScopeKey()
	}
	if f, ok := p.(Filterer); ok {
		c.Filters = f.FilterKeys()
	}
	return c
}

// handleCreate creates a resource through the provider's own API.
func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	p, ok := s.providers[r.PathValue("service")]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such service"})
		return
	}
	creator, ok := p.(Creator)
	if !ok {
		// Unimplemented rather than a generic error: the service exists and
		// creation is simply not offered for it.
		writeJSON(w, http.StatusNotImplemented, map[string]string{
			"error": p.Title() + " cannot be created from the console",
		})
		return
	}

	var values map[string]string
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&values); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "malformed request: " + err.Error(),
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), budgetFor(p))
	defer cancel()

	project := r.URL.Query().Get("project")
	opID := s.logs.StartOperation("create", p.Title(), project)

	name, once, err := create(ctx, creator, project, values)
	if err != nil {
		// The verdict comes from the backend, never from the console's own
		// optimism: an operation is not successful because a call returned.
		s.logs.FinishOperation(opID, OperationFailed, userMessage(err))
		s.logs.Log(Entry{
			Severity: SeverityError, Source: p.ID(), Project: project,
			OperationID: opID, Message: "create failed: " + userMessage(err),
		})
		// The API's own message reaches the screen. A generic "could not
		// create" hides the constraint the caller actually violated. The
		// operation id goes with it: a failure is a record like any other,
		// and without the id the client cannot tell the server's copy of it
		// from its own and shows the failure twice.
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": userMessage(err), "operation": opID,
		})
		return
	}
	s.logs.NameOperation(opID, name)
	s.logs.FinishOperation(opID, OperationSucceeded, "")
	s.logs.Log(Entry{
		Severity: SeverityInfo, Source: p.ID(), Project: project,
		Resource: name, OperationID: opID, Message: "created " + name,
	})
	res := map[string]any{"name": name, "operation": opID}
	// A value shown once goes to this response only (onetime.go).
	if once != nil {
		res["oneTime"] = once
	}
	if cn, ok := p.(CreateNexter); ok {
		if path, action := cn.CreateNext(values, name); len(path) > 0 {
			res["next"] = map[string]any{"path": path, "action": action}
		}
	}
	writeJSON(w, http.StatusOK, res)
}

// handleCreateCheck runs one of a create page's checks (CreateChecker): it
// creates nothing, so it is not an operation, and answers with the check's
// verdict, or its refusal as a 400 with the API's message.
func (s *Server) handleCreateCheck(w http.ResponseWriter, r *http.Request) {
	p, ok := s.providers[r.PathValue("service")]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such service"})
		return
	}
	checker, ok := p.(CreateChecker)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{
			"error": p.Title() + " offers no checks on its create page",
		})
		return
	}
	var req struct {
		Check  string            `json:"check"`
		Values map[string]string `json:"values"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "malformed request: " + err.Error()})
		return
	}
	known := false
	for _, c := range checker.CreateChecks() {
		known = known || c.ID == req.Check
	}
	if !known {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("no check %q on this create page", req.Check)})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), budgetFor(p))
	defer cancel()
	msg, err := checker.CheckCreate(ctx, r.URL.Query().Get("project"), req.Check, req.Values)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": userMessage(err)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": msg})
}

// handleDelete removes a resource.
func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	p, ok := s.providers[r.PathValue("service")]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such service"})
		return
	}
	deleter, ok := p.(Deleter)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{
			"error": p.Title() + " cannot be deleted from the console",
		})
		return
	}
	name := r.URL.Query().Get("name")
	if name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "name is required; refusing to delete without one",
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), budgetFor(p))
	defer cancel()

	project := r.URL.Query().Get("project")
	opID := s.logs.StartOperation("delete", name, project)

	if err := deleter.Delete(ctx, project, name); err != nil {
		s.logs.FinishOperation(opID, OperationFailed, userMessage(err))
		s.logs.Log(Entry{
			Severity: SeverityError, Source: p.ID(), Project: project, Resource: name,
			OperationID: opID, Message: "delete failed: " + userMessage(err),
		})
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": userMessage(err), "operation": opID,
		})
		return
	}
	s.logs.FinishOperation(opID, OperationSucceeded, "")
	s.logs.Log(Entry{
		Severity: SeverityInfo, Source: p.ID(), Project: project, Resource: name,
		OperationID: opID, Message: "deleted " + name,
	})
	writeJSON(w, http.StatusOK, map[string]string{"deleted": name, "operation": opID})
}

// handleAction performs a named per-resource action.
func (s *Server) handleAction(w http.ResponseWriter, r *http.Request) {
	p, ok := s.providers[r.PathValue("service")]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such service"})
		return
	}
	// The body is read before the provider is checked, because which interface
	// has to be satisfied depends on how the request addresses its target: a
	// row sends a name and needs Actor, a detail page sends a path and needs
	// PathActor. Checking Actor first refused every path-addressed action on a
	// provider that only implements the second.
	var req struct {
		Name, Action string
		// Path addresses a resource inside a resource. A row on the list
		// screen sends Name; a detail page sends Path, because a secret
		// version has no name the top-level list ever reported.
		Path []string
		// Values are the action's own fields, for an action that declared any.
		Values map[string]string
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if req.Action == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "action, and one of name or path, are required",
		})
		return
	}
	// Neither a name nor a path is the list screen's own action
	// (ListActor), on no existing resource: Spanner's Create instance.
	if len(req.Path) > 0 || req.Name == "" {
		s.actAtPath(w, r, p, req.Path, req.Action, req.Values)
		return
	}
	actor, ok := p.(Actor)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{
			"error": p.Title() + " has no actions",
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), budgetFor(p))
	defer cancel()

	// Instrumented exactly as create and delete are. An action is a mutation:
	// Cloud Tasks' purge destroys a queue's contents, and it was producing no
	// record in the operations ledger, in Activity or in the logs — so a
	// developer asking later where the tasks went found an empty history and
	// concluded nothing had happened.
	project := r.URL.Query().Get("project")
	opID := s.logs.StartOperation(req.Action, req.Name, project)

	// A row's action that starts a long-running operation answers once it
	// has started, as the same action on the resource's own page does: a
	// Colab Enterprise runtime's Start from its row outlasted the page's 70
	// seconds on a loaded runner (main CI 45422957668).
	if sa, ok := p.(StartingActor); ok && sa.Starts(req.Action) {
		s.startAtPath(ctx, w, p, sa, project, []string{req.Name}, req.Name, req.Action, nil, opID)
		return
	}

	if err := actor.Act(ctx, project, req.Name, req.Action); err != nil {
		s.logs.FinishOperation(opID, OperationFailed, userMessage(err))
		s.logs.Log(Entry{
			Severity: SeverityError, Source: p.ID(), Project: project, Resource: req.Name,
			OperationID: opID, Message: req.Action + " failed: " + userMessage(err),
		})
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": userMessage(err), "operation": opID,
		})
		return
	}
	s.logs.FinishOperation(opID, OperationSucceeded, "")
	s.logs.Log(Entry{
		Severity: SeverityInfo, Source: p.ID(), Project: project, Resource: req.Name,
		OperationID: opID, Message: req.Action + " applied to " + req.Name,
	})
	writeJSON(w, http.StatusOK, map[string]string{"applied": req.Action, "operation": opID})
}

// actAtPath performs an action on a resource inside a resource.
//
// Split out rather than folded into handleAction so the two addressing modes
// stay visibly separate: a name-addressed action reaches Actor, a
// path-addressed one reaches PathActor, and neither silently falls through to
// the other.
func (s *Server) actAtPath(w http.ResponseWriter, r *http.Request, p Provider, path []string, action string, values map[string]string) {
	actor, ok := p.(PathActor)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{
			"error": p.Title() + " has no actions on the resources inside a resource",
		})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), budgetFor(p))
	defer cancel()
	project := r.URL.Query().Get("project")

	// The action must be one the page would have offered. Without this check
	// the route is a way to invoke any action name the provider happens to
	// understand on any path, which is wider than the UI it serves.
	offers := append(listActions(ctx, p, project), listSelectActions(ctx, p, project)...)
	if len(path) > 0 {
		offers = actor.DetailActions(ctx, project, path)
	}
	offered := false
	for _, a := range offers {
		// A list action that takes a file goes to the upload route, unless
		// its file is one choice of several (requiresFile).
		if a.ID == action && (len(path) > 0 || !requiresFile(a)) {
			offered = true
			break
		}
	}
	if !offered {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": action + " is not available on this resource",
		})
		return
	}

	// The whole path names the target in the ledger: the first segment alone
	// would say "enable demo-secret" when a version was enabled.
	name := strings.Join(path, "/")
	if name == "" {
		name = p.Title()
	}
	opID := s.logs.StartOperation(action, name, project)

	if sa, ok := actor.(StartingActor); ok && sa.Starts(action) {
		s.startAtPath(ctx, w, p, sa, project, path, name, action, values, opID)
		return
	}

	var result *Listing
	var err error
	if ra, ok := actor.(ResultActor); ok {
		result, err = ra.ActAtResult(ctx, project, path, action, values)
	} else {
		err = actor.ActAt(ctx, project, path, action, values)
	}
	if err != nil {
		s.logs.FinishOperation(opID, OperationFailed, userMessage(err))
		s.logs.Log(Entry{
			Severity: SeverityError, Source: p.ID(), Project: project, Resource: name,
			OperationID: opID, Message: action + " failed: " + userMessage(err),
		})
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": userMessage(err), "operation": opID,
		})
		return
	}
	s.logs.FinishOperation(opID, OperationSucceeded, "")
	s.logs.Log(Entry{
		Severity: SeverityInfo, Source: p.ID(), Project: project, Resource: name,
		OperationID: opID, Message: action + " applied to " + name,
	})
	if result != nil {
		if result.Items == nil {
			result.Items = []Resource{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"applied": action, "operation": opID, "result": result})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"applied": action, "operation": opID})
}

// startAtPath performs an action of a StartingActor: it answers once the
// action's operation has started, with "pending", and its record opID is
// finished when the operation ends, as the wait reports it.
func (s *Server) startAtPath(ctx context.Context, w http.ResponseWriter, p Provider, sa StartingActor, project string, path []string, name, action string, values map[string]string, opID string) {
	fail := func(err error) {
		s.logs.FinishOperation(opID, OperationFailed, userMessage(err))
		s.logs.Log(Entry{
			Severity: SeverityError, Source: p.ID(), Project: project, Resource: name,
			OperationID: opID, Message: action + " failed: " + userMessage(err),
		})
	}
	wait, err := sa.StartAt(ctx, project, path, action, values)
	if err != nil {
		fail(err)
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": userMessage(err), "operation": opID,
		})
		return
	}
	s.logs.Log(Entry{
		Severity: SeverityInfo, Source: p.ID(), Project: project, Resource: name,
		OperationID: opID, Message: action + " started on " + name,
	})
	if wait != nil {
		// The request's context ends with its response; the wait has the
		// provider's budget of its own.
		budget := budgetFor(p)
		go func() {
			wctx, cancel := context.WithTimeout(context.Background(), budget)
			defer cancel()
			if err := wait(wctx); err != nil {
				fail(err)
				return
			}
			s.logs.FinishOperation(opID, OperationSucceeded, "")
			s.logs.Log(Entry{
				Severity: SeverityInfo, Source: p.ID(), Project: project, Resource: name,
				OperationID: opID, Message: action + " applied to " + name,
			})
		}()
	} else {
		s.logs.FinishOperation(opID, OperationSucceeded, "")
	}
	writeJSON(w, http.StatusOK, map[string]any{"applied": action, "operation": opID, "pending": wait != nil})
}

// handlePage continues a listing past its first page.
//
// A GET, because it reads: a page of rows is addressable, cacheable and safe to
// retry, and a POST would say otherwise.
func (s *Server) handlePage(w http.ResponseWriter, r *http.Request) {
	p, ok := s.providers[r.PathValue("service")]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such service"})
		return
	}
	pager, ok := p.(Pager)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{
			"error": p.Title() + " cannot be paged",
		})
		return
	}
	cursor := r.URL.Query().Get("cursor")
	if cursor == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a cursor is required"})
		return
	}
	var path []string
	for _, segment := range r.URL.Query()["name"] {
		if segment = strings.TrimSpace(segment); segment != "" {
			path = append(path, segment)
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), readBudget)
	defer cancel()

	listing, err := pager.Page(ctx, r.URL.Query().Get("project"), path, cursor)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": userMessage(err)})
		return
	}
	if listing.Items == nil {
		listing.Items = []Resource{}
	}
	if listing.Columns == nil {
		listing.Columns = []string{}
	}
	writeJSON(w, http.StatusOK, listing)
}

// handleReveal returns a resource's secret value, once, on request.
//
// Every reveal is an operation in the ledger with the path it named, because
// "who looked at this secret and when" is the question an audit asks. The value
// itself is never logged.
func (s *Server) handleReveal(w http.ResponseWriter, r *http.Request) {
	p, ok := s.providers[r.PathValue("service")]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such service"})
		return
	}
	revealer, ok := p.(Revealer)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{
			"error": p.Title() + " has no values to show",
		})
		return
	}

	var req struct{ Path []string }
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if len(req.Path) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path is required"})
		return
	}
	if !revealer.CanReveal(req.Path) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "this resource has no value to show",
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	project := r.URL.Query().Get("project")
	name := strings.Join(req.Path, "/")
	opID := s.logs.StartOperation("access", name, project)

	label, value, err := revealer.Reveal(ctx, project, req.Path)
	if err != nil {
		s.logs.FinishOperation(opID, OperationFailed, userMessage(err))
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": userMessage(err), "operation": opID,
		})
		return
	}
	s.logs.FinishOperation(opID, OperationSucceeded, "")
	// The entry records the access, never the value. A log that carried the
	// payload would put the secret in the one place the console keeps history.
	s.logs.Log(Entry{
		Severity: SeverityWarning, Source: p.ID(), Project: project, Resource: name,
		OperationID: opID, Message: "the value of " + name + " was shown in the console",
	})
	writeJSON(w, http.StatusOK, map[string]string{
		"label": label, "value": value, "operation": opID,
	})
}

// handleEdit applies a change to one resource.
//
// PATCH rather than PUT: the form carries the fields the provider declared
// editable, not the whole resource, and a PUT would claim the absent fields
// were being cleared.
func (s *Server) handleEdit(w http.ResponseWriter, r *http.Request) {
	p, ok := s.providers[r.PathValue("service")]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such service"})
		return
	}
	editor, ok := p.(Editor)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{
			"error": p.Title() + " cannot be edited from the console",
		})
		return
	}

	var req struct {
		Path   []string
		Values map[string]string
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "malformed request: " + err.Error(),
		})
		return
	}
	if len(req.Path) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path is required"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), budgetFor(p))
	defer cancel()

	project := r.URL.Query().Get("project")
	name := strings.Join(req.Path, "/")
	opID := s.logs.StartOperation("update", name, project)

	if err := editor.Edit(ctx, project, req.Path, req.Values); err != nil {
		s.logs.FinishOperation(opID, OperationFailed, userMessage(err))
		s.logs.Log(Entry{
			Severity: SeverityError, Source: p.ID(), Project: project, Resource: name,
			OperationID: opID, Message: "update failed: " + userMessage(err),
		})
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": userMessage(err), "operation": opID,
		})
		return
	}
	s.logs.FinishOperation(opID, OperationSucceeded, "")
	s.logs.Log(Entry{
		Severity: SeverityInfo, Source: p.ID(), Project: project, Resource: name,
		OperationID: opID, Message: "updated " + name,
	})
	writeJSON(w, http.StatusOK, map[string]string{"updated": name, "operation": opID})
}

// handleQuery runs a statement the user wrote.
//
// Shaped exactly like handleAction: the same 404, the same 501 for a provider
// that does not offer it, the same bounded body, the same operations ledger.
// A query is a mutation as far as the record is concerned — it is something
// the user did, and Activity should show it.
func (s *Server) handleQuery(w http.ResponseWriter, r *http.Request) {
	p, ok := s.providers[r.PathValue("service")]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such service"})
		return
	}
	var req struct {
		Path      []string
		Statement string
		// Values are a structured query's fields, for a provider with no query
		// language. A request carries one or the other, never both.
		Values map[string]string
		// Mode is "read-write" for a statement that changes data, and empty
		// or "read-only" otherwise. Named by the request rather than inferred
		// from the statement, so the user's switch decides.
		Mode string
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if len(req.Path) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "the resource to query is required",
		})
		return
	}
	// Which interface the request needs depends on how it asks: a statement
	// reaches Executor, a set of values reaches Builder. Checking one before
	// reading the body would refuse every structured query against a provider
	// that has no query language — which is the whole set of providers Builder
	// exists for.
	statement := strings.TrimSpace(req.Statement)
	executor, canExecute := p.(Executor)
	builder, canBuild := p.(Builder)
	if !canExecute && !canBuild {
		// Unimplemented rather than a generic error: the service exists and
		// querying is simply not offered for it.
		writeJSON(w, http.StatusNotImplemented, map[string]string{
			"error": p.Title() + " cannot be queried from the console",
		})
		return
	}
	switch {
	case statement != "" && !canExecute:
		writeJSON(w, http.StatusNotImplemented, map[string]string{
			"error": p.Title() + " takes a query form, not a statement",
		})
		return
	case statement == "" && !canBuild:
		// A provider that only accepts statements was sent none. That is a bad
		// request, not a missing capability.
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "a statement is required",
		})
		return
	}

	switch req.Mode {
	case "", "read-only":
	case "read-write":
		s.handleWriteStatement(w, r, p, req.Path, statement)
		return
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": fmt.Sprintf("unknown mode %q: read-only or read-write", req.Mode),
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), readBudget)
	defer cancel()

	project := r.URL.Query().Get("project")
	target := strings.Join(req.Path, "/")
	opID := s.logs.StartOperation("query", target, project)

	var listing Listing
	var err error
	if statement != "" {
		listing, err = executor.Query(ctx, project, req.Path, statement)
	} else {
		listing, err = builder.Build(ctx, project, req.Path, req.Values)
	}
	if err != nil {
		s.logs.FinishOperation(opID, OperationFailed, userMessage(err))
		// The statement is deliberately not logged. It is the user's text and
		// may carry a literal they would not choose to keep; the operations
		// ledger records that a query ran and what the backend said about it.
		s.logs.Log(Entry{
			Severity: SeverityError, Source: p.ID(), Project: project, Resource: target,
			OperationID: opID, Message: "query failed: " + userMessage(err),
		})
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": userMessage(err), "operation": opID,
		})
		return
	}
	s.logs.FinishOperation(opID, OperationSucceeded, "")
	s.logs.Log(Entry{
		Severity: SeverityInfo, Source: p.ID(), Project: project, Resource: target,
		OperationID: opID, Message: fmt.Sprintf("query returned %d rows", len(listing.Items)),
	})
	if listing.Items == nil {
		listing.Items = []Resource{}
	}
	if listing.Columns == nil {
		listing.Columns = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"listing": listing, "operation": opID})
}

// handleWriteStatement runs a read-write statement for handleQuery.
//
// Offered only where the provider's WriteSpec says so, which is the same call
// the page's switch comes from; anywhere else is 501, as for a provider that
// cannot be queried at all. Recorded like any other change, and, like a
// query, without the statement.
func (s *Server) handleWriteStatement(w http.ResponseWriter, r *http.Request, p Provider, path []string, statement string) {
	sw, ok := p.(StatementWriter)
	if !ok || sw.WriteSpec(path) == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{
			"error": p.Title() + " cannot write from the query editor here",
		})
		return
	}
	if statement == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a statement is required"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), readBudget)
	defer cancel()

	project := r.URL.Query().Get("project")
	target := strings.Join(path, "/")
	opID := s.logs.StartOperation("write", target, project)
	var rows int64
	var report string
	var err error
	if wr, ok := sw.(WriteReporter); ok {
		report, err = wr.WriteReport(ctx, project, path, statement)
	} else {
		rows, err = sw.Write(ctx, project, path, statement)
	}
	if err != nil {
		s.logs.FinishOperation(opID, OperationFailed, userMessage(err))
		s.logs.Log(Entry{
			Severity: SeverityError, Source: p.ID(), Project: project, Resource: target,
			OperationID: opID, Message: "write failed: " + userMessage(err),
		})
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": userMessage(err), "operation": opID,
		})
		return
	}
	s.logs.FinishOperation(opID, OperationSucceeded, "")
	if report != "" {
		s.logs.Log(Entry{
			Severity: SeverityInfo, Source: p.ID(), Project: project, Resource: target,
			OperationID: opID, Message: report,
		})
		writeJSON(w, http.StatusOK, map[string]any{"message": report, "operation": opID})
		return
	}
	s.logs.Log(Entry{
		Severity: SeverityInfo, Source: p.ID(), Project: project, Resource: target,
		OperationID: opID, Message: fmt.Sprintf("statement changed %d rows", rows),
	})
	writeJSON(w, http.StatusOK, map[string]any{"rowCount": rows, "operation": opID})
}

// SetPlayground configures the local AI playground.
//
// Absent configuration the screen is not offered at all, which is the
// requirement: missing AI must not break the console.
func (s *Server) SetPlayground(p *Playground) {
	if p == nil {
		p = &Playground{}
	}
	s.playground = p
}

// NodeMetrics is one node's measured utilisation.
//
// Capacity comes from the node object and usage from the kubelet's own
// summary, so both halves are the cluster's numbers rather than an estimate
// made here.
type NodeMetrics struct {
	Name string `json:"name"`
	// CPUUsedCores is instantaneous usage, not an average over a window.
	CPUUsedCores     float64 `json:"cpuUsedCores"`
	CPUCapacityCores float64 `json:"cpuCapacityCores"`
	MemoryUsedBytes  int64   `json:"memoryUsedBytes"`
	MemoryTotalBytes int64   `json:"memoryTotalBytes"`
	Pods             int     `json:"pods"`
	Ready            bool    `json:"ready"`
	// CPUCoreNanoSeconds is the kubelet's cumulative counter. A rate computed
	// from two of these is an average over the interval between them, which
	// is a different and more honest number than the instantaneous reading
	// above — and the only one a chart should draw.
	CPUCoreNanoSeconds uint64 `json:"cpuCoreNanoSeconds,omitempty"`
	// At is the kubelet's own timestamp for this reading, not the host's wall
	// clock when it was decoded. A rate divided by the wrong interval is
	// wrong by however long the read took.
	At string `json:"at,omitempty"`
	// NetworkRxBytes and NetworkTxBytes are node-scoped cumulative counters.
	NetworkRxBytes int64 `json:"networkRxBytes,omitempty"`
	NetworkTxBytes int64 `json:"networkTxBytes,omitempty"`
	// FilesystemUsedBytes and FilesystemCapacityBytes describe the node's own
	// filesystem, not any pod's.
	FilesystemUsedBytes     int64 `json:"filesystemUsedBytes,omitempty"`
	FilesystemCapacityBytes int64 `json:"filesystemCapacityBytes,omitempty"`
}

// PodMetrics is one pod's reading, as the kubelet reported it.
//
// Measured on this cluster before being built: all 23 pods on the kind node
// return both cpu and memory, with usageCoreNanoSeconds and the kubelet's own
// time, and so does every container. Recorded in docs/console-verification.md.
type PodMetrics struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	// CPUUsedCores is the kubelet's instantaneous usage.
	CPUUsedCores       float64 `json:"cpuUsedCores"`
	CPUCoreNanoSeconds uint64  `json:"cpuCoreNanoSeconds,omitempty"`
	// MemoryWorkingSetBytes is the working set, which is what the kubelet
	// itself uses for eviction decisions.
	MemoryWorkingSetBytes int64 `json:"memoryWorkingSetBytes"`
	// EphemeralStorageUsedBytes is the pod's ephemeral storage in use (its
	// containers' writable layers, logs and emptyDir volumes), as the
	// kubelet's summary reports it; zero where it reported none (#2070).
	EphemeralStorageUsedBytes int64  `json:"ephemeralStorageUsedBytes,omitempty"`
	At                        string `json:"at,omitempty"`
}

// Key identifies a pod across reads.
func (p PodMetrics) Key() string { return p.Namespace + "/" + p.Name }

// Metrics is the cluster's measured state.
type Metrics struct {
	Nodes []NodeMetrics `json:"nodes"`
	// Pods are the per-pod readings the same kubelet call already returned
	// and which were being counted and thrown away.
	Pods []PodMetrics `json:"pods,omitempty"`
	// Collected is when these numbers were read, so a stalled panel is
	// visible as stale rather than as current.
	Collected string `json:"collected"`
	// Unavailable explains why there are no numbers, which is different from
	// a cluster that is idle.
	Unavailable string `json:"unavailable,omitempty"`
}

// MetricsSource reads cluster utilisation.
type MetricsSource func(ctx context.Context) Metrics

// SetMetrics installs the source for the dashboard's utilisation panel.
func (s *Server) SetMetrics(src MetricsSource) { s.metrics = src }

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if s.metrics == nil {
		writeJSON(w, http.StatusOK, Metrics{
			Unavailable: "cluster metrics are not configured for this instance",
		})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), readBudget)
	defer cancel()
	writeJSON(w, http.StatusOK, s.metrics(ctx))
}

// handleDetail lists what is inside one resource.
func (s *Server) handleDetail(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("service")
	p, ok := s.providers[id]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error": fmt.Sprintf("no such service %q", id),
		})
		return
	}
	driller, ok := p.(Driller)
	if !ok {
		writeJSON(w, http.StatusNotImplemented, map[string]string{
			"error": fmt.Sprintf("%s rows cannot be opened", p.Title()),
		})
		return
	}
	// Repeated rather than slash-joined, so a segment containing a slash — an
	// object key, which routinely does — survives the round trip without a
	// second escaping convention on top of the URL's own.
	var path []string
	for _, segment := range r.URL.Query()["name"] {
		if segment = strings.TrimSpace(segment); segment != "" {
			path = append(path, segment)
		}
	}
	if len(path) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), readBudget)
	defer cancel()
	ctx = withSectionFilters(ctx, r.URL.Query())
	ctx = withSectionPicks(ctx, r.URL.Query())

	detail, err := driller.Detail(ctx, r.URL.Query().Get("project"), path)
	if err != nil {
		// The provider's own message reaches the screen: which query failed
		// is the useful part, and a generic error would hide it.
		writeJSON(w, http.StatusOK, Detail{Unavailable: userMessage(err)})
		return
	}
	// The page's own actions. Attached here rather than left to each
	// provider's Detail so that the list the page draws and the list the
	// action route checks against are the same call, and a provider cannot
	// offer one it will then refuse.
	if actor, ok := p.(PathActor); ok && detail.Actions == nil {
		detail.Actions = actor.DetailActions(ctx, r.URL.Query().Get("project"), path)
	}
	// Whether this resource has a value to show is the provider's answer, and
	// the same call the reveal route makes — so the button and the route agree
	// by construction rather than by two lists being kept in step.
	if revealer, ok := p.(Revealer); ok && detail.Reveal == "" && revealer.CanReveal(path) {
		detail.Reveal = "View secret value"
	}
	// The form for this resource, from the same call the query route validates
	// against — so a control the page draws is one the route will accept.
	if b, ok := p.(Builder); ok && detail.Query == nil {
		if label, fields := b.QueryForm(path); len(fields) > 0 {
			detail.Query = &QuerySpec{Label: label, Fields: fields}
		}
	}
	// The read-write mode, from the same call the query route checks.
	if sw, ok := p.(StatementWriter); ok && detail.Query == nil {
		if spec := sw.WriteSpec(path); spec != nil {
			detail.Query = &QuerySpec{Hint: sw.QueryHint(), Write: spec}
		}
	}
	// The IAM policy's tab, read here so that every one carries the note
	// that nothing is enforced, whichever provider serves it (#793).
	// A provider can place the tab among its own with a placeholder
	// section (ID "permissions", Kind KindPermissions, no content), as
	// Google's bucket page puts Permissions third (#1843); otherwise it is
	// appended. A placeholder with no policy behind it is dropped.
	slot := -1
	for i, sec := range detail.Sections {
		if sec.ID == "permissions" && sec.Kind == KindPermissions && sec.Permissions == nil {
			slot = i
			break
		}
	}
	placed := false
	if pe, ok := p.(PolicyEditor); ok && detail.Unavailable == "" && detail.Prompt == "" {
		if target := pe.PolicyOn(ctx, path); target != nil {
			sec := permissionsSection(ctx, pe, r.URL.Query().Get("project"), path, target)
			if slot >= 0 {
				// The placeholder's own actions and note stay with the
				// tab: a bucket's access control and Switch to (#1843).
				sec.Actions, sec.Note = detail.Sections[slot].Actions, detail.Sections[slot].Note
				detail.Sections[slot] = sec
			} else {
				detail.Sections = append(detail.Sections, sec)
			}
			placed = true
		}
	}
	if slot >= 0 && !placed {
		detail.Sections = append(detail.Sections[:slot], detail.Sections[slot+1:]...)
	}
	// Collections are arrays rather than null, so a client that iterates
	// before checking does not fall over on top of the failure it was about
	// to report.
	if detail.Sections == nil {
		detail.Sections = []Section{}
	}
	dropBlankProperties(&detail)
	normalizeSections(detail.Sections)
	writeJSON(w, http.StatusOK, detail)
}
