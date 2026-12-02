package main

// Cloud Storage objects in the console, past upload and delete (#790): an
// object's own page with its metadata, and Copy, Move or rename, Edit
// metadata, Edit storage class and, on objects checked in a bucket, Compose.
//
// Every one goes to the storage server's own API, the calls an application
// makes: Copy and Edit storage class through the official client's Copier
// (objects.rewrite), Move through ObjectHandle.Move (objects.move) and Compose
// through the Composer (objects.compose); Edit metadata is objects.patch on the
// JSON API, since the client cannot remove one custom key. A refusal is the
// API's own message.
//
// Nothing is replaced unless asked for. Copy, Move and Compose send
// ifGenerationMatch=0, so a destination that exists is refused with the API's
// precondition failure; the form's "Replace" checkbox drops the condition,
// and the console asks for the destination's name back before sending it.

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	urlpkg "net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/storage"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// objectPage is the first segment of an object's page path, [objectPage,
// bucket, object name]. An object and a folder can share a name ("logs" and
// "logs/"), so an object cannot be addressed in the folders' path space; a
// bucket name cannot begin with an underscore, so this segment is never a
// bucket. Google's console addresses an object's page as _details/ too.
const objectPage = "_details"

// stamp is a time as the object page shows it, empty for none.
func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// objectPath is the page path of one object.
func objectPath(bucket, name string) []string {
	return []string{objectPage, bucket, name}
}

// objectJSON is an object as objects.list returns it, the fields the console
// shows and prefills its forms from.
type objectJSON struct {
	Name               string            `json:"name"`
	Size               string            `json:"size"`
	ContentType        string            `json:"contentType"`
	CacheControl       string            `json:"cacheControl"`
	ContentDisposition string            `json:"contentDisposition"`
	StorageClass       string            `json:"storageClass"`
	Updated            string            `json:"updated"`
	Metadata           map[string]string `json:"metadata"`
	Contexts           *struct {
		Custom map[string]struct {
			Value string `json:"value"`
		} `json:"custom"`
	} `json:"contexts"`
}

func (o objectJSON) meta() objectMeta {
	var contexts map[string]string
	if o.Contexts != nil {
		contexts = map[string]string{}
		for k, v := range o.Contexts.Custom {
			contexts[k] = v.Value
		}
	}
	return objectMeta{
		Name: o.Name, ContentType: o.ContentType, CacheControl: o.CacheControl,
		ContentDisposition: o.ContentDisposition, StorageClass: o.StorageClass, Metadata: o.Metadata,
		Contexts: contexts,
	}
}

// objectMeta is what the action forms are prefilled from, read from a listing
// row or from the object itself.
type objectMeta struct {
	Name, ContentType, CacheControl, ContentDisposition, StorageClass string
	Metadata, Contexts                                                map[string]string
}

func attrsMeta(a *storage.ObjectAttrs) objectMeta {
	return objectMeta{
		Name: a.Name, ContentType: a.ContentType, CacheControl: a.CacheControl,
		ContentDisposition: a.ContentDisposition, StorageClass: a.StorageClass, Metadata: a.Metadata,
		Contexts: contextValues(a.Contexts),
	}
}

// contextValues are an object's contexts.custom as key=value (#1345).
func contextValues(c *storage.ObjectContexts) map[string]string {
	if c == nil || len(c.Custom) == 0 {
		return nil
	}
	out := make(map[string]string, len(c.Custom))
	for k, v := range c.Custom {
		out[k] = v.Value
	}
	return out
}

// bucketNamePattern is the Create form's bucket name rule.
const bucketNamePattern = `^[a-z0-9][a-z0-9._\-]{1,61}[a-z0-9]$`

// objectStorageClasses are the classes Edit storage class offers: the ones the
// storage server accepts that are not legacy.
const objectStorageClasses = "STANDARD, NEARLINE, COLDLINE or ARCHIVE"

// replaceField is the checkbox that lifts ifGenerationMatch=0.
func replaceField() console.Field {
	return console.Field{
		Name: "replace", Label: "Replace the destination if it exists", Type: "checkbox",
		Help:        "Off, an existing destination is refused and left as it is.",
		Confirm:     "The object at the destination is replaced. In a bucket without versioning its bytes and metadata are gone.",
		ConfirmWith: "destination",
	}
}

// objectActions are what can be done to one object, with forms prefilled
// from it. One list serves the row's menu and the object's page, and the
// action route checks against it.
func objectActions(bucket string, o objectMeta) []console.Action {
	return []console.Action{
		{ID: "copy", Label: "Copy", Fields: objectCopyFields(bucket, o.Name)},
		{ID: "move", Label: "Move or rename", Fields: objectMoveFields(o.Name)},
		{ID: "editmetadata", Label: "Edit metadata", Fields: objectMetadataFields(o)},
		{ID: "storageclass", Label: "Edit storage class", Fields: objectStorageClassFields(o.StorageClass)},
	}
}

func objectCopyFields(bucket, name string) []console.Field {
	return []console.Field{
		{Name: "bucket", Label: "Destination bucket", Type: "text", Required: true, Default: bucket,
			Pattern: bucketNamePattern, Help: "The bucket the copy is made in; this one or another."},
		{Name: "destination", Label: "Destination name", Type: "text", Required: true, Default: name,
			Help: "The copy's full object name, folders included."},
		replaceField(),
	}
}

func objectMoveFields(name string) []console.Field {
	return []console.Field{
		{Name: "destination", Label: "New name", Type: "text", Required: true, Default: name,
			Help: "The full object name in this bucket, folders included. A move stays in its bucket."},
		replaceField(),
	}
}

func objectMetadataFields(o objectMeta) []console.Field {
	return []console.Field{
		{Name: "contentType", Label: "Content-Type", Type: "text", Default: o.ContentType,
			Help: "Empty removes it."},
		{Name: "cacheControl", Label: "Cache-Control", Type: "text", Default: o.CacheControl,
			Help: "Optional, such as no-cache or public, max-age=3600."},
		{Name: "contentDisposition", Label: "Content-Disposition", Type: "text", Default: o.ContentDisposition,
			Help: "Optional, such as attachment; filename=report.pdf."},
		{Name: "metadata", Label: "Custom metadata", Type: "map", Default: console.FormatMap(o.Metadata),
			Help: "One key=value per line. A key removed here is removed from the object."},
		{Name: "contexts", Label: "Object contexts", Type: "map", Default: console.FormatMap(o.Contexts),
			Help: "One key=value per line; keys and values of 1 to 256 characters, starting with a letter or digit. A key removed here is removed from the object."},
	}
}

func objectStorageClassFields(class string) []console.Field {
	return []console.Field{
		{Name: "storageClass", Label: "Storage class", Type: "text", Required: true, Default: class,
			Pattern: `^(STANDARD|NEARLINE|COLDLINE|ARCHIVE)$`,
			Help:    "One of " + objectStorageClasses + ". Rewrites the object as a new generation with the same bytes."},
	}
}

// composeAction is Compose on a bucket or folder page, taking the objects
// checked in its listing.
func composeAction(prefix string) console.Action {
	return console.Action{
		ID: "compose", Label: "Compose", SelectionField: "sources",
		Fields: []console.Field{
			{Name: "sources", Label: "Source objects", Type: "textarea", Required: true,
				Help: "Full object names in this bucket, one per line, joined in this order; 1 to 32."},
			{Name: "destination", Label: "Destination name", Type: "text", Required: true, Default: prefix,
				Help: "The composed object's full name in this bucket, folders included."},
			{Name: "contentType", Label: "Content-Type", Type: "text",
				Help: "Optional. Empty is application/octet-stream."},
			replaceField(),
		},
	}
}

// DetailActions implements console.PathActor.
func (p storageProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	if len(path) == 0 {
		return nil
	}
	if path[0] == softObjectPage {
		return p.softDeletedActions(ctx, path)
	}
	if path[0] == softBucketPage {
		return p.softBucketActions(ctx, project, path)
	}
	if path[0] == managedFolderPage {
		return p.managedFolderActions(ctx, path)
	}
	if path[0] == rapidCachePage {
		return p.rapidActions(ctx, path)
	}
	switch path[0] {
	case folderPage:
		return p.hnsFolderActions(ctx, path)
	case operationPage:
		// An operation is done when it is returned: nothing to do to it.
		return nil
	}
	if actions, ok := p.notificationActions(ctx, path); ok {
		return actions
	}
	if actions, ok := p.channelActions(path); ok {
		return actions
	}
	if actions, ok := aclEntryActions(path); ok {
		return actions
	}
	if actions, ok := p.lifecycleRuleActions(ctx, path); ok {
		return actions
	}
	if path[0] != objectPage {
		prefix := ""
		if len(path) > 1 {
			prefix = strings.Join(path[1:], "/") + "/"
		}
		b, err := p.readBucket(ctx, path[0])
		// Create folder: a real one in a bucket with hierarchical namespace
		// (#1203), an empty "name/" object otherwise (#1843); and Create
		// managed folder.
		actions := append([]console.Action{composeAction(prefix)},
			objectsTabActions(path[0], prefix, err == nil && b.hierarchical())...)
		// A bucket's own page also offers Lock retention policy, while its
		// policy is there and unlocked (#789), Add a rule (#1843) and Create
		// notification (#791).
		if len(path) == 1 {
			if err == nil {
				actions = append(actions, lockRetentionAction(b)...)
				actions = append(actions, addLifecycleRuleAction(b.Metageneration))
				actions = append(actions, bucketTabActions(b)...)
				actions = append(actions, bucketACLActions(b)...)
				actions = append(actions, bulkRestoreAction(), filterOperationsAction())
				actions = append(actions, cacheActions()...)
				actions = append(actions, createRapidAction(), ipFilterAction(b))
				actions = append(actions, websiteAction(b), requesterPaysAction(b))
			}
			actions = append(actions, p.bucketNotificationActions(ctx, project, path[0])...)
		}
		return actions
	}
	// An object's page, or one generation's (#853).
	return p.objectPageActions(ctx, path)
}

// ActAt implements console.PathActor.
func (p storageProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	if handled, err := p.actOnNotifications(ctx, project, path, action, values); handled {
		return err
	}
	if handled, err := p.actOnChannels(ctx, path, action); handled {
		return err
	}
	if handled, err := p.actOnACL(ctx, path, action, values); handled {
		return err
	}
	if handled, err := p.actOnLifecycle(ctx, path, action, values); handled {
		return err
	}
	if handled, err := p.actOnBucketTabs(ctx, path, action, values); handled {
		return err
	}
	if handled, err := p.actOnBucketSettings(ctx, path, action, values); handled {
		return err
	}
	if len(path) > 0 && path[0] == softBucketPage {
		return p.restoreSoftBucket(ctx, path, action, values)
	}
	if action == "createsimplefolder" {
		return p.createSimpleFolder(ctx, path, values)
	}
	c, err := p.storageClient(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	if action == "compose" {
		if len(path) == 0 || path[0] == objectPage {
			return errors.New("compose is made on a bucket's page")
		}
		return composeObjects(ctx, c.Bucket(path[0]), values)
	}
	switch action {
	case "lockretention":
		if len(path) != 1 {
			return errors.New("a retention policy is locked on its bucket's page")
		}
		return lockRetention(ctx, c, path[0])
	case "runlifecycle", "bulkrestore", "filteroperations":
		_, err := p.ActAtResult(ctx, project, path, action, values)
		return err
	case "restore":
		return restoreObject(ctx, c, path)
	case "createmanagedfolder":
		return p.createManagedFolder(ctx, path, values)
	case "editmanagedfolder":
		return p.editManagedFolder(ctx, path, values)
	case "editipfilter":
		return p.editIPFilter(ctx, path, values)
	case "createrapidcache", "editrapidcache", "disablerapidcache":
		_, err := p.ActAtResult(ctx, project, path, action, values)
		return err
	case "deletemanagedfolder":
		if len(path) > 0 && path[0] == folderPage {
			_, err := p.actOnFolder(ctx, path, action, values)
			return err
		}
		return p.deleteManagedFolder(ctx, path)
	case "createfolder":
		return p.createFolder(ctx, path, values)
	case "renamefolder", "deletefolder", "deletefolderrecursive":
		_, err := p.actOnFolder(ctx, path, action, values)
		return err
	}
	if handled, err := p.actOnObjectPage(ctx, c, path, action, values); handled {
		return err
	}
	if len(path) != 3 || path[0] != objectPage {
		return fmt.Errorf("%s acts on one object", action)
	}
	src := c.Bucket(path[1]).Object(path[2])
	switch action {
	case "copy":
		dst, err := destination(c, strings.TrimSpace(values["bucket"]), values)
		if err != nil {
			return err
		}
		_, err = dst.CopierFrom(src).Run(ctx)
		return err
	case "move":
		name := strings.TrimSpace(values["destination"])
		if name == "" {
			return errors.New("name the object's new name")
		}
		dest := storage.MoveObjectDestination{Object: name}
		if values["replace"] != "true" {
			dest.Conditions = &storage.Conditions{DoesNotExist: true}
		}
		_, err := src.Move(ctx, dest)
		return err
	case "editmetadata":
		return p.editObjectMetadata(ctx, path[1], path[2], values)
	case "storageclass":
		return rewriteStorageClass(ctx, src, values["storageClass"])
	}
	return fmt.Errorf("%s is not an object action", action)
}

// destination is the object a copy or compose writes, refused if it exists
// unless the form asked to replace it.
func destination(c *storage.Client, bucket string, values map[string]string) (*storage.ObjectHandle, error) {
	name := strings.TrimSpace(values["destination"])
	if bucket == "" || name == "" {
		return nil, errors.New("name the destination bucket and object")
	}
	dst := c.Bucket(bucket).Object(name)
	if values["replace"] != "true" {
		dst = dst.If(storage.Conditions{DoesNotExist: true})
	}
	return dst, nil
}

func composeObjects(ctx context.Context, b *storage.BucketHandle, values map[string]string) error {
	var srcs []*storage.ObjectHandle
	for _, line := range strings.Split(values["sources"], "\n") {
		if name := strings.TrimSpace(line); name != "" {
			srcs = append(srcs, b.Object(name))
		}
	}
	if len(srcs) == 0 {
		return errors.New("name at least one source object")
	}
	name := strings.TrimSpace(values["destination"])
	if name == "" {
		return errors.New("name the composed object")
	}
	dst := b.Object(name)
	if values["replace"] != "true" {
		dst = dst.If(storage.Conditions{DoesNotExist: true})
	}
	comp := dst.ComposerFrom(srcs...)
	comp.ContentType = strings.TrimSpace(values["contentType"])
	_, err := comp.Run(ctx)
	return err
}

// editObjectMetadata is objects.patch with the four fields the form holds,
// on the JSON API an SDK calls. Custom metadata is replaced, not merged: a key
// the form no longer holds is sent as null, which is how a patch removes one
// (the Go client's ObjectAttrsToUpdate can only clear them all).
func (p storageProvider) editObjectMetadata(ctx context.Context, bucket, name string, values map[string]string) error {
	want, err := console.ParseMap(values["metadata"])
	if err != nil {
		return fmt.Errorf("custom metadata: %w", err)
	}
	objURL := p.objectURL(bucket, name)
	wantContexts, err := console.ParseMap(values["contexts"])
	if err != nil {
		return fmt.Errorf("object contexts: %w", err)
	}
	var cur struct {
		Metageneration string            `json:"metageneration"`
		Metadata       map[string]string `json:"metadata"`
		Contexts       struct {
			Custom map[string]any `json:"custom"`
		} `json:"contexts"`
	}
	if err := getJSON(ctx, objURL, &cur); err != nil {
		return fmt.Errorf("cannot read %s/%s: %w", bucket, name, err)
	}
	meta := map[string]any{}
	for k := range cur.Metadata {
		meta[k] = nil // removed unless the form keeps it
	}
	for k, v := range want {
		if strings.TrimSpace(k) == "" {
			return errors.New("custom metadata: a key cannot be empty")
		}
		meta[k] = v
	}
	// An empty field is a removal, sent as null.
	field := func(key string) any {
		if v := strings.TrimSpace(values[key]); v != "" {
			return v
		}
		return nil
	}
	body := map[string]any{
		"contentType":        field("contentType"),
		"cacheControl":       field("cacheControl"),
		"contentDisposition": field("contentDisposition"),
	}
	if len(meta) > 0 {
		body["metadata"] = meta
	}
	// Object contexts the same way: a key the form drops is sent as null.
	custom := map[string]any{}
	for k := range cur.Contexts.Custom {
		custom[k] = nil
	}
	for k, v := range wantContexts {
		custom[k] = map[string]any{"value": v}
	}
	if len(custom) > 0 {
		body["contexts"] = map[string]any{"custom": custom}
	}
	// Against the metageneration just read, so an edit made meanwhile by
	// something else is refused rather than overwritten.
	return p.patchObject(ctx, bucket, name, urlpkg.Values{"ifMetagenerationMatch": {cur.Metageneration}}, body)
}

// rewriteStorageClass rewrites an object onto itself in another class,
// against the generation just read.
func rewriteStorageClass(ctx context.Context, o *storage.ObjectHandle, class string) error {
	class = strings.ToUpper(strings.TrimSpace(class))
	switch class {
	case "STANDARD", "NEARLINE", "COLDLINE", "ARCHIVE":
	default:
		return fmt.Errorf("storage class %q is not one of %s", class, objectStorageClasses)
	}
	cur, err := o.Attrs(ctx)
	if err != nil {
		return err
	}
	if cur.StorageClass == class {
		return fmt.Errorf("%s is already %s", cur.Name, class)
	}
	cp := o.If(storage.Conditions{GenerationMatch: cur.Generation}).CopierFrom(o)
	cp.StorageClass = class
	_, err = cp.Run(ctx)
	return err
}

// objectDetail is an object's page, or one generation's (#853): what the
// server holds for it.
func (p storageProvider) objectDetail(ctx context.Context, project string, path []string) (console.Detail, error) {
	bucket, name, gen, err := objectTarget(path)
	if err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	c, err := p.storageClient(ctx)
	if err != nil {
		return console.Detail{}, err
	}
	defer func() { _ = c.Close() }()
	a, err := objectHandle(c, bucket, name, gen).Attrs(ctx)
	switch {
	case errors.Is(err, storage.ErrObjectNotExist) && gen > 0:
		return console.Detail{Unavailable: fmt.Sprintf(
			"%s holds no generation %d of %s: it was deleted, or never existed", bucket, gen, name)}, nil
	case errors.Is(err, storage.ErrObjectNotExist):
		// What a page opened on an object just moved or deleted shows.
		return console.Detail{Unavailable: fmt.Sprintf(
			"%s holds no object named %s: it was moved, renamed or deleted, or never existed", bucket, name)}, nil
	case err != nil:
		return console.Detail{Unavailable: fmt.Sprintf("cannot read %s/%s: %v", bucket, name, err)}, nil
	}
	state := ""
	if gen > 0 {
		state = "Live"
		if !a.Deleted.IsZero() {
			state = "Noncurrent since " + stamp(a.Deleted)
		}
	}
	retention := ""
	if r := a.Retention; r != nil {
		retention = r.Mode + " until " + stamp(r.RetainUntil)
	}

	onOff := func(v bool) string {
		if v {
			return "On"
		}
		return "Off"
	}
	props := func(pairs ...string) []console.Property {
		var out []console.Property
		for i := 0; i+1 < len(pairs); i += 2 {
			if pairs[i+1] != "" {
				out = append(out, console.Property{Label: pairs[i], Value: pairs[i+1]})
			}
		}
		return out
	}
	size := strconv.FormatInt(a.Size, 10) + " bytes"
	if a.Size > 0 {
		size = formatBytes(a.Size) + " (" + size + ")"
	}

	md5 := ""
	if len(a.MD5) > 0 {
		md5 = base64.StdEncoding.EncodeToString(a.MD5)
	}
	var crc [4]byte
	binary.BigEndian.PutUint32(crc[:], a.CRC32C)
	custom := make([]console.Property, 0, len(a.Metadata))
	for k, v := range a.Metadata {
		if v == "" {
			v = "(empty value)"
		}
		custom = append(custom, console.Property{Label: k, Value: v})
	}
	sort.Slice(custom, func(i, j int) bool { return custom[i].Label < custom[j].Label })
	if len(custom) == 0 {
		custom = []console.Property{{Label: "Keys", Value: "None"}}
	}
	contexts := make([]console.Property, 0)
	if a.Contexts != nil {
		for k, v := range a.Contexts.Custom {
			contexts = append(contexts, console.Property{Label: k, Value: v.Value + " (created " + stamp(v.CreateTime) + ", updated " + stamp(v.UpdateTime) + ")"})
		}
	}
	sort.Slice(contexts, func(i, j int) bool { return contexts[i].Label < contexts[j].Label })
	if len(contexts) == 0 {
		contexts = []console.Property{{Label: "Keys", Value: "None"}}
	}
	components := ""
	if a.ComponentCount > 0 {
		components = strconv.FormatInt(a.ComponentCount, 10)
	}

	groups := []console.PropertyGroup{
		// Google's Overview: the object's addresses, each with its Copy
		// button (#1843). The public URL is this instance's storage server,
		// where Google's is storage.googleapis.com, and the authenticated
		// one this console's download, where Google's is
		// storage.cloud.google.com.
		{Heading: "Overview", Properties: p.objectAddresses(project, bucket, name, gen)},
		{Heading: "Object", Properties: props(
			"Size", size,
			"Content-Type", a.ContentType,
			"Content-Encoding", a.ContentEncoding,
			"Content-Language", a.ContentLanguage,
			"Cache-Control", a.CacheControl,
			"Content-Disposition", a.ContentDisposition,
			"Storage class", a.StorageClass,
			"Encryption", objectEncryptionText(a),
			"Created", stamp(a.Created),
			"Updated", stamp(a.Updated),
			"Finalized", finalizedText(a.Finalized),
			"Custom time", stamp(a.CustomTime),
			"Composite components", components,
		)},
		{Heading: "Version", Properties: props(
			"Generation", strconv.FormatInt(a.Generation, 10),
			"Metageneration", strconv.FormatInt(a.Metageneration, 10),
			"State", state,
		)},
		{Heading: "Hashes", Properties: props(
			"MD5", md5,
			"CRC32C", base64.StdEncoding.EncodeToString(crc[:]),
		)},
		{Heading: "Custom metadata", Properties: custom},
		{Heading: "Object contexts", Properties: contexts},
		{Heading: "Protection", Properties: props(
			"Event-based hold", onOff(a.EventBasedHold),
			"Temporary hold", onOff(a.TemporaryHold),
			"Retention expires", stamp(a.RetentionExpirationTime),
			"Object retention", retention,
		)},
	}

	// The trail is the bucket and its folders, not the page path, whose
	// first segment is only how the page is addressed.
	trail := []console.Crumb{{Label: bucket, Path: []string{bucket}}}
	parts := strings.Split(name, "/")
	for i := 0; i < len(parts)-1; i++ {
		if parts[i] == "" {
			break // "a//b" has no folder page past the empty segment
		}
		trail = append(trail, console.Crumb{Label: parts[i], Path: append([]string{bucket}, parts[:i+1]...)})
	}
	leaf := parts[len(parts)-1]
	if leaf == "" {
		leaf = name // a folder placeholder, "a/", is named in full
	}
	if gen > 0 {
		// A generation's page leads to its object's; the object may have no
		// live version, and its page then says so.
		trail = append(trail, console.Crumb{Label: leaf, Path: objectPath(bucket, name)})
		leaf = "Generation " + strconv.FormatInt(gen, 10)
	}
	trail = append(trail, console.Crumb{Label: leaf})

	sections := []console.Section{{ID: "metadata", Label: "Metadata", Kind: console.KindProperties,
		Groups: groups}}
	// The live object's ACL, while uniform access is off (#1233), and
	// Google's Version history tab (#1843).
	if gen == 0 {
		sections = append(sections, p.versionHistory(ctx, bucket, name)...)
		if acl, ok := p.objectACLSection(ctx, bucket, name); ok {
			sections = append(sections, acl)
		}
	}
	return console.Detail{
		Summary: props("Bucket", bucket, "Name", name, "Size", size, "Content-Type", a.ContentType,
			"Generation", strconv.FormatInt(a.Generation, 10), "State", state),
		Sections: sections,
		Trail:    trail,
		Object:   objectPageTarget(bucket, name, gen),
	}, nil
}

var _ console.PathActor = storageProvider{}

// finalizedText is an object's finalize time, or, for an appendable object
// still open (#1443), that it is not finalized: it is appended to and
// finalized over the gRPC API's BidiWriteObject, as on Google's console,
// which has no append either.
func finalizedText(t time.Time) string {
	if t.IsZero() {
		return "Not finalized: an appendable object, open for appends over gRPC"
	}
	return stamp(t)
}

// objectEncryptionText is how an object is encrypted (#1938): its Cloud
// KMS key version, a customer-supplied key, or Google-managed.
func objectEncryptionText(a *storage.ObjectAttrs) string {
	switch {
	case a.KMSKeyName != "":
		return "Customer-managed: " + a.KMSKeyName
	case a.CustomerKeySHA256 != "":
		return "Customer-supplied (SHA-256 " + a.CustomerKeySHA256 + ")"
	}
	return "Google-managed"
}
