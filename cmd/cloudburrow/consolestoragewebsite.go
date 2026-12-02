package main

// Two bucket settings Google's Buckets list changes in place (#1868):
//
//   - Requester pays: the list's Requester pays column, whose value (On or
//     Off) is clicked to open a window with Turn on or Turn off, as
//     <https://docs.cloud.google.com/storage/docs/using-requester-pays>
//     describes ("Click the current state of Requester Pays for the bucket.
//     In the window that appears, click Turn on or Turn off").
//   - Edit website configuration: the bucket overflow menu's item, a dialog
//     of the main page and the error page ending in Save
//     (<https://docs.cloud.google.com/storage/docs/hosting-static-website>,
//     "Assign specialty pages").
//
// Both are buckets.patch of the bucket's billing and website, which the
// storage server stores and nothing acts on (docs/compatibility.md, "Bucket
// fields"): nothing is billed, and no website is served. The dialogs say so.

import (
	"context"
	"errors"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/console"
)

// bucketRequesterPaysColumn is the Buckets list's Requester pays column.
const bucketRequesterPaysColumn = "Requester pays"

// requesterPaysText is the column's value, Google's On or Off.
func (b bucketMeta) requesterPaysText() string {
	if b.requesterPays() {
		return "On"
	}
	return "Off"
}

func (b bucketMeta) requesterPays() bool { return b.Billing != nil && b.Billing.RequesterPays }

// requesterPaysAction is the window the column's value opens: Turn on or
// Turn off, whichever changes the bucket.
func requesterPaysAction(b bucketMeta) console.Action {
	turn, note := "Turn on", "Requesters will be charged for requests to this bucket and for the data they download. "
	if b.requesterPays() {
		turn, note = "Turn off", "The bucket's project will be charged for requests to this bucket again. "
	}
	return console.Action{
		// A window titled Requester pays whose button is Turn on or Turn
		// off; nothing is typed back.
		ID: "requesterpays", Label: turn, ConfirmTitle: "Requester pays", ConfirmStyle: "confirm", Submit: turn,
		Column:  bucketRequesterPaysColumn,
		Confirm: note + "Stored as billing.requesterPays: this instance bills nothing, and accepts any userProject.",
		Fields: []console.Field{
			{Name: "metageneration", Type: "hidden", Default: b.Metageneration},
			{Name: "requesterPays", Type: "hidden", Default: requesterPaysWord(!b.requesterPays())},
		},
	}
}

func requesterPaysWord(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

// websiteAction is the bucket overflow menu's Edit website configuration.
func websiteAction(b bucketMeta) console.Action {
	var main, notFound string
	if b.Website != nil {
		main, notFound = b.Website.MainPageSuffix, b.Website.NotFoundPage
	}
	return console.Action{
		ID: "editwebsite", Label: "Edit website configuration", Title: "Edit website configuration", Submit: "Save",
		Fields: []console.Field{
			{Name: "metageneration", Type: "hidden", Default: b.Metageneration},
			{Name: "mainPageSuffix", Label: "Index (main) page suffix", Type: "text", Default: main,
				Help: "The object served for the bucket's root and each directory, such as index.html. Empty for none."},
			{Name: "notFoundPage", Label: "Error (404 not found) page", Type: "text", Default: notFound,
				Help: "The object served when a requested object does not exist, such as 404.html. Empty for none. " +
					"Stored as the bucket's website configuration: this instance serves no website."},
		},
	}
}

// websiteText is the Configuration tab's website configuration.
func (b bucketMeta) websiteText() (main, notFound string) {
	main, notFound = "None", "None"
	if b.Website != nil {
		if b.Website.MainPageSuffix != "" {
			main = b.Website.MainPageSuffix
		}
		if b.Website.NotFoundPage != "" {
			notFound = b.Website.NotFoundPage
		}
	}
	return main, notFound
}

// actOnBucketSettings performs Turn on, Turn off and Edit website
// configuration, on a bucket's row or its page.
func (p storageProvider) actOnBucketSettings(ctx context.Context, path []string, action string, values map[string]string) (bool, error) {
	if action != "requesterpays" && action != "editwebsite" {
		return false, nil
	}
	if len(path) != 1 || strings.HasPrefix(path[0], "_") {
		return true, errors.New("this is changed on a bucket's row or page")
	}
	bucket, gen := path[0], values["metageneration"]
	if action == "requesterpays" {
		v := values["requesterPays"]
		if v != "true" && v != "false" {
			return true, errors.New("requester pays is turned on (true) or off (false)")
		}
		return true, p.patchBucket(ctx, bucket, gen, map[string]any{"billing": map[string]any{"requesterPays": v == "true"}})
	}
	main, notFound := strings.TrimSpace(values["mainPageSuffix"]), strings.TrimSpace(values["notFoundPage"])
	if main == "" && notFound == "" {
		// Both cleared: the bucket has no website configuration.
		return true, p.patchBucket(ctx, bucket, gen, map[string]any{"website": nil})
	}
	site := map[string]any{"mainPageSuffix": nil, "notFoundPage": nil}
	if main != "" {
		site["mainPageSuffix"] = main
	}
	if notFound != "" {
		site["notFoundPage"] = notFound
	}
	return true, p.patchBucket(ctx, bucket, gen, map[string]any{"website": site})
}
