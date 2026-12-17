package main

// Dataplex Universal Catalog's Manage lakes pages (#3041), as Google's
// console has them (read 2026-12-16:
// https://docs.cloud.google.com/dataplex/docs/create-lake,
// .../add-zone and .../manage-assets): the project's lakes in every
// region (Create lake: ID, display name, description, region, labels); a
// lake's page with its Details and Zones (Add zone: ID, display name,
// type RAW or CURATED, location type, labels), Edit and Delete; a zone's
// page with its Details, Assets (Add asset: ID, display name, type, the
// bucket or dataset, read access mode) and Entities (the metadata API's
// tables and filesets), Edit and Delete; an asset's and an entity's
// pages, an entity's with its Schema and Partitions. Paths are
// [lake name], [lake, zone ID], [lake, zone ID, "assets"|"entities", ID].
// Discovery is not served (#3041 part one), so the forms create zones and
// assets with discovery off and say so.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	pb "cloud.google.com/go/dataplex/apiv1/dataplexpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/dataplex"
)

type dataplexLakesProvider struct {
	srv *dataplex.Server
}

func (p dataplexLakesProvider) ID() string    { return "dataplex-lakes" }
func (p dataplexLakesProvider) Title() string { return "Manage lakes" }

func (p dataplexLakesProvider) api() (*dataplex.Server, error) {
	if p.srv == nil {
		return nil, errors.New("Dataplex has not started")
	}
	return p.srv, nil
}

const dataplexIDPattern = `^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`

const dataplexIDHelp = "Lowercase letters, numbers and hyphens; starts with a letter and ends with a letter or a number; at most 63 characters."

func dataplexLabelField(def string) console.Field {
	return console.Field{Name: "labels", Label: "Labels", Type: "map", Default: def,
		KeyPattern: `^\p{Ll}[\p{Ll}\p{Lo}\p{N}_\-]{0,62}$`, ValuePattern: `^[\p{Ll}\p{Lo}\p{N}_\-]{0,63}$`,
		KeyHelp:   "A key is 1 to 63 lowercase letters, digits, _ and -, starting with a lowercase letter.",
		ValueHelp: "A value is 0 to 63 lowercase letters, digits, _ and -.", MaxEntries: 64}
}

func (p dataplexLakesProvider) lakes(ctx context.Context, project string) ([]*pb.Lake, error) {
	s, err := p.api()
	if err != nil {
		return nil, err
	}
	var out []*pb.Lake
	for _, loc := range dataplex.Regions() {
		r, err := s.ListLakes(ctx, &pb.ListLakesRequest{Parent: "projects/" + project + "/locations/" + loc})
		if err != nil {
			return nil, err
		}
		out = append(out, r.GetLakes()...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetName() < out[j].GetName() })
	return out, nil
}

func dataplexState(s pb.State) string {
	switch s {
	case pb.State_ACTIVE:
		return "Active"
	case pb.State_CREATING:
		return "Creating"
	case pb.State_DELETING:
		return "Deleting"
	case pb.State_ACTION_REQUIRED:
		return "Action required"
	}
	return "—"
}

func (p dataplexLakesProvider) List(ctx context.Context, project string) (console.Listing, error) {
	listing := console.Listing{Columns: []string{"Display name", "Region", "Zones", "Assets", "Created"}, NameColumn: "Lake", Noun: "lakes"}
	if project == "" {
		listing.Prompt = "Dataplex lists lakes per project. Choose one in the toolbar."
		return listing, nil
	}
	lakes, err := p.lakes(ctx, project)
	if err != nil {
		return console.Listing{}, err
	}
	s, _ := p.api()
	for _, l := range lakes {
		zones := 0
		if r, err := s.ListZones(ctx, &pb.ListZonesRequest{Parent: l.GetName()}); err == nil {
			zones = len(r.GetZones())
		}
		listing.Items = append(listing.Items, console.Resource{Name: l.GetName(), Status: dataplexState(l.GetState()), Fields: map[string]string{
			"Display name": kmsOrDash(l.GetDisplayName()), "Region": kmsLocation(l.GetName()), "Zones": fmt.Sprint(zones),
			"Assets": fmt.Sprint(l.GetAssetStatus().GetActiveAssets()), "Created": kmsTime(l.GetCreateTime())}})
	}
	listing.Total = len(listing.Items)
	listing.RowsOpenable = true
	return listing, nil
}

func (p dataplexLakesProvider) CreateForm() (string, []console.Field) {
	return "Create lake", []console.Field{
		{Name: "displayName", Label: "Display name", Type: "text"},
		{Name: "lakeId", Label: "ID", Type: "text", Required: true, Pattern: dataplexIDPattern, Help: dataplexIDHelp},
		{Name: "description", Label: "Description", Type: "textarea"},
		{Name: "region", Label: "Region", Type: "select", Required: true, Options: dataplex.Regions(), Default: "us-central1",
			Help: "The lake's region; it cannot be changed later."},
		dataplexLabelField(""),
	}
}

func (p dataplexLakesProvider) Create(ctx context.Context, project string, values map[string]string) (string, error) {
	s, err := p.api()
	if err != nil {
		return "", err
	}
	if project == "" {
		return "", fmt.Errorf("choose a project before creating a lake")
	}
	labels, err := console.ParseMap(values["labels"])
	if err != nil {
		return "", err
	}
	op, err := s.CreateLake(ctx, &pb.CreateLakeRequest{Parent: "projects/" + project + "/locations/" + values["region"], LakeId: strings.TrimSpace(values["lakeId"]),
		Lake: &pb.Lake{DisplayName: values["displayName"], Description: values["description"], Labels: labels}})
	if err != nil {
		return "", err
	}
	md := &pb.OperationMetadata{}
	_ = op.GetMetadata().UnmarshalTo(md)
	return md.GetTarget(), nil
}

// lake reads the lake path[0] names, checking it is the project's.
func (p dataplexLakesProvider) lake(ctx context.Context, project, name string) (*pb.Lake, error) {
	s, err := p.api()
	if err != nil {
		return nil, err
	}
	if err := kmsOwned(project, name); err != nil {
		return nil, err
	}
	return s.GetLake(ctx, &pb.GetLakeRequest{Name: name})
}

func dataplexZoneType(t pb.Zone_Type) string {
	switch t {
	case pb.Zone_RAW:
		return "Raw"
	case pb.Zone_CURATED:
		return "Curated"
	}
	return "—"
}

func dataplexLocationType(t pb.Zone_ResourceSpec_LocationType) string {
	switch t {
	case pb.Zone_ResourceSpec_SINGLE_REGION:
		return "Single-region"
	case pb.Zone_ResourceSpec_MULTI_REGION:
		return "Multi-region"
	}
	return "—"
}

func dataplexAssetType(t pb.Asset_ResourceSpec_Type) string {
	switch t {
	case pb.Asset_ResourceSpec_STORAGE_BUCKET:
		return "Cloud Storage bucket"
	case pb.Asset_ResourceSpec_BIGQUERY_DATASET:
		return "BigQuery dataset"
	}
	return "—"
}

func dataplexLabels(m map[string]string) string {
	if len(m) == 0 {
		return "—"
	}
	return console.FormatMap(m)
}

func (p dataplexLakesProvider) Detail(ctx context.Context, project string, path []string) (console.Detail, error) {
	if len(path) == 0 || len(path) == 3 || len(path) > 4 {
		return console.DeeperThan(4, path), nil
	}
	l, err := p.lake(ctx, project, path[0])
	if err != nil {
		return console.Detail{Unavailable: "cannot read the lake: " + consoleErr(err)}, nil
	}
	s, _ := p.api()
	if len(path) == 1 {
		zones := console.Listing{Columns: []string{"Display name", "Type", "Location type", "Assets", "Created"}, NameColumn: "Zone", Noun: "zones", RowsOpenable: true}
		if r, err := s.ListZones(ctx, &pb.ListZonesRequest{Parent: l.GetName()}); err != nil {
			zones.Unavailable = consoleErr(err)
		} else {
			for _, z := range r.GetZones() {
				zones.Items = append(zones.Items, console.Resource{Name: lastSegment(z.GetName()), Status: dataplexState(z.GetState()), Fields: map[string]string{
					"Display name": kmsOrDash(z.GetDisplayName()), "Type": dataplexZoneType(z.GetType()),
					"Location type": dataplexLocationType(z.GetResourceSpec().GetLocationType()),
					"Assets":        fmt.Sprint(z.GetAssetStatus().GetActiveAssets()), "Created": kmsTime(z.GetCreateTime())}})
			}
			zones.Total = len(zones.Items)
		}
		return console.Detail{
			Summary: []console.Property{{Label: "Region", Value: kmsLocation(l.GetName())}, {Label: "State", Value: dataplexState(l.GetState())}},
			Sections: []console.Section{
				{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Heading: "Lake", Properties: []console.Property{
					{Label: "Name", Value: l.GetName()}, {Label: "Display name", Value: kmsOrDash(l.GetDisplayName())},
					{Label: "Description", Value: kmsOrDash(l.GetDescription())}, {Label: "Region", Value: kmsLocation(l.GetName())},
					{Label: "State", Value: dataplexState(l.GetState())}, {Label: "Service account", Value: kmsOrDash(l.GetServiceAccount())},
					{Label: "Unique ID", Value: l.GetUid()}, {Label: "Labels", Value: dataplexLabels(l.GetLabels())},
					{Label: "Created", Value: kmsTime(l.GetCreateTime())}, {Label: "Last updated", Value: kmsTime(l.GetUpdateTime())}}}}},
				{ID: "zones", Label: "Zones", Listing: zones},
			},
		}, nil
	}
	zoneName := l.GetName() + "/zones/" + path[1]
	z, err := s.GetZone(ctx, &pb.GetZoneRequest{Name: zoneName})
	if err != nil {
		return console.Detail{Unavailable: "cannot read the zone: " + consoleErr(err)}, nil
	}
	if len(path) == 2 {
		assets := console.Listing{Columns: []string{"Display name", "Type", "Resource", "Created"}, NameColumn: "Asset", Noun: "assets"}
		if r, err := s.ListAssets(ctx, &pb.ListAssetsRequest{Parent: zoneName}); err != nil {
			assets.Unavailable = consoleErr(err)
		} else {
			for _, a := range r.GetAssets() {
				id := lastSegment(a.GetName())
				assets.Items = append(assets.Items, console.Resource{Name: id, Status: dataplexState(a.GetState()), Opens: []string{path[0], path[1], "assets", id},
					Fields: map[string]string{"Display name": kmsOrDash(a.GetDisplayName()), "Type": dataplexAssetType(a.GetResourceSpec().GetType()),
						"Resource": a.GetResourceSpec().GetName(), "Created": kmsTime(a.GetCreateTime())}})
			}
			assets.Total = len(assets.Items)
		}
		entities := console.Listing{Columns: []string{"Type", "System", "Asset", "Data path", "Format"}, NameColumn: "Entity", Noun: "entities"}
		if r, err := s.Metadata().ListEntities(ctx, &pb.ListEntitiesRequest{Parent: zoneName, PageSize: 500}); err != nil {
			entities.Unavailable = consoleErr(err)
		} else {
			for _, e := range r.GetEntities() {
				id := lastSegment(e.GetName())
				entities.Items = append(entities.Items, console.Resource{Name: e.GetId(), Opens: []string{path[0], path[1], "entities", id},
					Fields: map[string]string{"Type": e.GetType().String(), "System": e.GetSystem().String(), "Asset": e.GetAsset(),
						"Data path": e.GetDataPath(), "Format": e.GetFormat().GetFormat().String()}})
			}
			entities.Total = len(entities.Items)
		}
		return console.Detail{
			Summary: []console.Property{{Label: "Type", Value: dataplexZoneType(z.GetType())}, {Label: "State", Value: dataplexState(z.GetState())}},
			Sections: []console.Section{
				{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Heading: "Zone", Properties: []console.Property{
					{Label: "Name", Value: z.GetName()}, {Label: "Display name", Value: kmsOrDash(z.GetDisplayName())},
					{Label: "Description", Value: kmsOrDash(z.GetDescription())}, {Label: "Type", Value: dataplexZoneType(z.GetType())},
					{Label: "Location type", Value: dataplexLocationType(z.GetResourceSpec().GetLocationType())},
					{Label: "Discovery", Value: map[bool]string{true: "Enabled", false: "Disabled"}[z.GetDiscoverySpec().GetEnabled()]},
					{Label: "Unique ID", Value: z.GetUid()}, {Label: "Labels", Value: dataplexLabels(z.GetLabels())},
					{Label: "Created", Value: kmsTime(z.GetCreateTime())}, {Label: "Last updated", Value: kmsTime(z.GetUpdateTime())}}}}},
				{ID: "assets", Label: "Assets", Listing: assets},
				{ID: "entities", Label: "Entities", Listing: entities},
			},
		}, nil
	}
	if path[2] == "assets" {
		a, err := s.GetAsset(ctx, &pb.GetAssetRequest{Name: zoneName + "/assets/" + path[3]})
		if err != nil {
			return console.Detail{Unavailable: "cannot read the asset: " + consoleErr(err)}, nil
		}
		return console.Detail{
			Summary: []console.Property{{Label: "Type", Value: dataplexAssetType(a.GetResourceSpec().GetType())}, {Label: "State", Value: dataplexState(a.GetState())}},
			Sections: []console.Section{{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Heading: "Asset", Properties: []console.Property{
				{Label: "Name", Value: a.GetName()}, {Label: "Display name", Value: kmsOrDash(a.GetDisplayName())},
				{Label: "Description", Value: kmsOrDash(a.GetDescription())}, {Label: "Type", Value: dataplexAssetType(a.GetResourceSpec().GetType())},
				{Label: "Resource", Value: a.GetResourceSpec().GetName()}, {Label: "Read access mode", Value: a.GetResourceSpec().GetReadAccessMode().String()},
				{Label: "Resource status", Value: a.GetResourceStatus().GetState().String()}, {Label: "Security status", Value: a.GetSecurityStatus().GetState().String()},
				{Label: "Discovery", Value: a.GetDiscoveryStatus().GetState().String()},
				{Label: "Labels", Value: dataplexLabels(a.GetLabels())}, {Label: "Created", Value: kmsTime(a.GetCreateTime())}}}}}},
		}, nil
	}
	if path[2] != "entities" {
		return console.DeeperThan(2, path), nil
	}
	e, err := s.Metadata().GetEntity(ctx, &pb.GetEntityRequest{Name: zoneName + "/entities/" + path[3], View: pb.GetEntityRequest_FULL})
	if err != nil {
		return console.Detail{Unavailable: "cannot read the entity: " + consoleErr(err)}, nil
	}
	schema := console.Listing{Columns: []string{"Type", "Mode", "Description"}, NameColumn: "Field", Noun: "fields"}
	var add func(prefix string, fs []*pb.Schema_SchemaField)
	add = func(prefix string, fs []*pb.Schema_SchemaField) {
		for _, f := range fs {
			schema.Items = append(schema.Items, console.Resource{Name: prefix + f.GetName(), Fields: map[string]string{
				"Type": f.GetType().String(), "Mode": f.GetMode().String(), "Description": kmsOrDash(f.GetDescription())}})
			add(prefix+f.GetName()+".", f.GetFields())
		}
	}
	add("", e.GetSchema().GetFields())
	for _, f := range e.GetSchema().GetPartitionFields() {
		schema.Items = append(schema.Items, console.Resource{Name: f.GetName(), Fields: map[string]string{"Type": f.GetType().String(), "Mode": "Partition key", "Description": "—"}})
	}
	schema.Total = len(schema.Items)
	parts := console.Listing{Columns: []string{"Values", "Location"}, NameColumn: "Partition", Noun: "partitions"}
	if r, err := s.Metadata().ListPartitions(ctx, &pb.ListPartitionsRequest{Parent: e.GetName(), PageSize: 500}); err != nil {
		parts.Unavailable = consoleErr(err)
	} else {
		for _, pt := range r.GetPartitions() {
			parts.Items = append(parts.Items, console.Resource{Name: strings.TrimPrefix(pt.GetName(), e.GetName()+"/partitions/"),
				Fields: map[string]string{"Values": strings.Join(pt.GetValues(), ", "), "Location": pt.GetLocation()}})
		}
		parts.Total = len(parts.Items)
	}
	return console.Detail{
		Summary: []console.Property{{Label: "Type", Value: e.GetType().String()}, {Label: "System", Value: e.GetSystem().String()}},
		Sections: []console.Section{
			{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{{Heading: "Entity", Properties: []console.Property{
				{Label: "Name", Value: e.GetName()}, {Label: "ID", Value: e.GetId()}, {Label: "Display name", Value: kmsOrDash(e.GetDisplayName())},
				{Label: "Description", Value: kmsOrDash(e.GetDescription())}, {Label: "Asset", Value: e.GetAsset()},
				{Label: "Data path", Value: e.GetDataPath()}, {Label: "Format", Value: e.GetFormat().GetFormat().String()},
				{Label: "Mime type", Value: kmsOrDash(e.GetFormat().GetMimeType())}, {Label: "Compression", Value: e.GetFormat().GetCompressionFormat().String()},
				{Label: "User-managed schema", Value: fmt.Sprint(e.GetSchema().GetUserManaged())},
				{Label: "BigQuery compatible", Value: fmt.Sprint(e.GetCompatibility().GetBigquery().GetCompatible())},
				{Label: "Hive Metastore compatible", Value: fmt.Sprint(e.GetCompatibility().GetHiveMetastore().GetCompatible())},
				{Label: "Created", Value: kmsTime(e.GetCreateTime())}, {Label: "Last updated", Value: kmsTime(e.GetUpdateTime())}}}}},
			{ID: "schema", Label: "Schema", Listing: schema},
			{ID: "partitions", Label: "Partitions", Listing: parts},
		},
	}, nil
}

func (p dataplexLakesProvider) DetailActions(ctx context.Context, project string, path []string) []console.Action {
	s, err := p.api()
	if err != nil || len(path) == 0 {
		return nil
	}
	l, err := p.lake(ctx, project, path[0])
	if err != nil {
		return nil
	}
	switch len(path) {
	case 1:
		return []console.Action{
			{ID: "add-zone", Label: "Add zone", Title: "Add zone", Submit: "Create", Page: true, Fields: []console.Field{
				{Name: "displayName", Label: "Display name", Type: "text"},
				{Name: "zoneId", Label: "ID", Type: "text", Required: true, Pattern: dataplexIDPattern, Help: dataplexIDHelp + " Unique across the project's lakes; not default or global-temp."},
				{Name: "description", Label: "Description", Type: "textarea"},
				{Name: "type", Label: "Type", Type: "radio", Required: true, Options: []string{"RAW", "CURATED"}, Default: "RAW",
					OptionLabels: map[string]string{"RAW": "Raw zone", "CURATED": "Curated zone"},
					Help:         "A raw zone holds data in its raw format; a curated zone structured data (Parquet, Avro, ORC, BigQuery tables)."},
				{Name: "locationType", Label: "Data locations", Type: "radio", Required: true, Options: []string{"SINGLE_REGION", "MULTI_REGION"}, Default: "SINGLE_REGION",
					OptionLabels: map[string]string{"SINGLE_REGION": "Regional", "MULTI_REGION": "Multi-region"}, Help: "It cannot be changed later."},
				dataplexLabelField(""),
			}, Unavailable: ""},
			{ID: "edit", Label: "Edit", Title: "Edit lake", Submit: "Save", Page: true, Fields: []console.Field{
				{Name: "displayName", Label: "Display name", Type: "text", Default: l.GetDisplayName()},
				{Name: "description", Label: "Description", Type: "textarea", Default: l.GetDescription()},
				dataplexLabelField(console.FormatMap(l.GetLabels())),
			}},
			{ID: "delete", Label: "Delete", Destructive: true, Leaves: true, Confirm: "A lake can be deleted only when it has no zones."},
		}
	case 2:
		z, err := s.GetZone(ctx, &pb.GetZoneRequest{Name: l.GetName() + "/zones/" + path[1]})
		if err != nil {
			return nil
		}
		return []console.Action{
			{ID: "add-asset", Label: "Add asset", Title: "Add asset", Submit: "Add", Page: true, Fields: []console.Field{
				{Name: "displayName", Label: "Display name", Type: "text"},
				{Name: "assetId", Label: "ID", Type: "text", Required: true, Pattern: dataplexIDPattern, Help: dataplexIDHelp},
				{Name: "description", Label: "Description", Type: "textarea"},
				{Name: "type", Label: "Type", Type: "radio", Required: true, Options: []string{"STORAGE_BUCKET", "BIGQUERY_DATASET"}, Default: "STORAGE_BUCKET",
					OptionLabels: map[string]string{"STORAGE_BUCKET": "Storage bucket", "BIGQUERY_DATASET": "BigQuery dataset"}},
				{Name: "resource", Label: "Bucket or dataset", Type: "text", Required: true,
					Help: "A bucket's name, or projects/PROJECT/buckets/BUCKET; a dataset as projects/PROJECT/datasets/DATASET. A bucket or dataset belongs to one asset."},
				{Name: "readAccessMode", Label: "Read access mode", Type: "select", Options: []string{"DIRECT", "MANAGED"}, Default: "DIRECT", ShowWhen: "type=STORAGE_BUCKET"},
				dataplexLabelField(""),
			}},
			{ID: "edit", Label: "Edit", Title: "Edit zone", Submit: "Save", Page: true, Fields: []console.Field{
				{Name: "displayName", Label: "Display name", Type: "text", Default: z.GetDisplayName()},
				{Name: "description", Label: "Description", Type: "textarea", Default: z.GetDescription()},
				dataplexLabelField(console.FormatMap(z.GetLabels())),
			}},
			{ID: "delete", Label: "Delete", Destructive: true, Leaves: true, Confirm: "A zone can be deleted only when it has no assets."},
		}
	case 4:
		if path[2] == "assets" {
			a, err := s.GetAsset(ctx, &pb.GetAssetRequest{Name: l.GetName() + "/zones/" + path[1] + "/assets/" + path[3]})
			if err != nil {
				return nil
			}
			return []console.Action{
				{ID: "edit", Label: "Edit", Title: "Edit asset", Submit: "Save", Page: true, Fields: []console.Field{
					{Name: "displayName", Label: "Display name", Type: "text", Default: a.GetDisplayName()},
					{Name: "description", Label: "Description", Type: "textarea", Default: a.GetDescription()},
					dataplexLabelField(console.FormatMap(a.GetLabels())),
				}},
				{ID: "delete", Label: "Delete", Destructive: true, Leaves: true, Confirm: "The bucket or dataset is detached, not deleted; the asset's entities are removed."},
			}
		}
	}
	return nil
}

func (p dataplexLakesProvider) ActAt(ctx context.Context, project string, path []string, action string, values map[string]string) error {
	s, err := p.api()
	if err != nil {
		return err
	}
	if len(path) == 0 {
		return fmt.Errorf("no lake")
	}
	l, err := p.lake(ctx, project, path[0])
	if err != nil {
		return err
	}
	labels, err := console.ParseMap(values["labels"])
	if err != nil {
		return err
	}
	mask := &fieldmaskpb.FieldMask{Paths: []string{"display_name", "description", "labels"}}
	switch {
	case len(path) == 1 && action == "add-zone":
		_, err := s.CreateZone(ctx, &pb.CreateZoneRequest{Parent: l.GetName(), ZoneId: strings.TrimSpace(values["zoneId"]), Zone: &pb.Zone{
			DisplayName: values["displayName"], Description: values["description"], Labels: labels,
			Type:          pb.Zone_Type(pb.Zone_Type_value[values["type"]]),
			ResourceSpec:  &pb.Zone_ResourceSpec{LocationType: pb.Zone_ResourceSpec_LocationType(pb.Zone_ResourceSpec_LocationType_value[values["locationType"]])},
			DiscoverySpec: &pb.Zone_DiscoverySpec{Enabled: false}}})
		return err
	case len(path) == 1 && action == "edit":
		_, err := s.UpdateLake(ctx, &pb.UpdateLakeRequest{UpdateMask: mask, Lake: &pb.Lake{Name: l.GetName(), DisplayName: values["displayName"], Description: values["description"], Labels: labels}})
		return err
	case len(path) == 1 && action == "delete":
		_, err := s.DeleteLake(ctx, &pb.DeleteLakeRequest{Name: l.GetName()})
		return err
	case len(path) == 2:
		zoneName := l.GetName() + "/zones/" + path[1]
		switch action {
		case "add-asset":
			spec := &pb.Asset_ResourceSpec{Name: strings.TrimSpace(values["resource"]), Type: pb.Asset_ResourceSpec_Type(pb.Asset_ResourceSpec_Type_value[values["type"]])}
			if spec.Type == pb.Asset_ResourceSpec_STORAGE_BUCKET {
				spec.ReadAccessMode = pb.Asset_ResourceSpec_AccessMode(pb.Asset_ResourceSpec_AccessMode_value[values["readAccessMode"]])
			}
			_, err := s.CreateAsset(ctx, &pb.CreateAssetRequest{Parent: zoneName, AssetId: strings.TrimSpace(values["assetId"]), Asset: &pb.Asset{
				DisplayName: values["displayName"], Description: values["description"], Labels: labels, ResourceSpec: spec,
				DiscoverySpec: &pb.Asset_DiscoverySpec{Enabled: false}}})
			return err
		case "edit":
			_, err := s.UpdateZone(ctx, &pb.UpdateZoneRequest{UpdateMask: mask, Zone: &pb.Zone{Name: zoneName, DisplayName: values["displayName"], Description: values["description"], Labels: labels}})
			return err
		case "delete":
			_, err := s.DeleteZone(ctx, &pb.DeleteZoneRequest{Name: zoneName})
			return err
		}
	case len(path) == 4 && path[2] == "assets":
		assetName := l.GetName() + "/zones/" + path[1] + "/assets/" + path[3]
		switch action {
		case "edit":
			_, err := s.UpdateAsset(ctx, &pb.UpdateAssetRequest{UpdateMask: mask, Asset: &pb.Asset{Name: assetName, DisplayName: values["displayName"], Description: values["description"], Labels: labels}})
			return err
		case "delete":
			_, err := s.DeleteAsset(ctx, &pb.DeleteAssetRequest{Name: assetName})
			return err
		}
	}
	return fmt.Errorf("unknown action %q", action)
}
