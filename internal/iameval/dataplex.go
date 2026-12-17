package iameval

// Dataplex is Dataplex Universal Catalog's API v1 table, as far as #3041
// and #3064 serve it: lakes, zones, assets, their actions, the metadata
// API's entities and partitions, data scans and their jobs, and the
// operations. A data scan's or a job's FULL view needs
// dataplex.datascans.getData instead of dataplex.datascans.get, and
// cancelling a job dataplex.datascans.cancel, as the reference's data
// scan table has them; GenerateDataQualityRules, which that table leaves
// out, reads a profile's results, so it takes getData (UNVERIFIED). Each method's permission
// is its own, as the IAM permissions reference lists Dataplex's
// (https://docs.cloud.google.com/dataplex/docs/iam-permissions,
// re-read 2026-12-16): dataplex.COLLECTION.VERB on the parent (create, list) or
// the resource. Google's wording of a denial is UNVERIFIED: its generic
// "The caller does not have permission" (re-read 2026-12-16).
var Dataplex = &Service{
	Name: "dataplex.googleapis.com",
	Types: map[string]string{"lakes": "dataplex.googleapis.com/Lake", "zones": "dataplex.googleapis.com/Zone",
		"assets": "dataplex.googleapis.com/Asset", "entities": "dataplex.googleapis.com/Entity",
		"partitions": "dataplex.googleapis.com/Partition", "dataScans": "dataplex.googleapis.com/DataScan",
		"jobs": "dataplex.googleapis.com/DataScanJob"},
	Methods: merge(methodRows("/google.cloud.dataplex.v1.DataplexService/", map[string]Method{
		"CreateLake":       {Permission: "dataplex.lakes.create", Field: "parent"},
		"GetLake":          {Permission: "dataplex.lakes.get", Field: "name"},
		"ListLakes":        {Permission: "dataplex.lakes.list", Field: "parent"},
		"UpdateLake":       {Permission: "dataplex.lakes.update", Field: "lake.name"},
		"DeleteLake":       {Permission: "dataplex.lakes.delete", Field: "name"},
		"ListLakeActions":  {Permission: "dataplex.lakeActions.list", Field: "parent"},
		"CreateZone":       {Permission: "dataplex.zones.create", Field: "parent"},
		"GetZone":          {Permission: "dataplex.zones.get", Field: "name"},
		"ListZones":        {Permission: "dataplex.zones.list", Field: "parent"},
		"UpdateZone":       {Permission: "dataplex.zones.update", Field: "zone.name"},
		"DeleteZone":       {Permission: "dataplex.zones.delete", Field: "name"},
		"ListZoneActions":  {Permission: "dataplex.zoneActions.list", Field: "parent"},
		"CreateAsset":      {Permission: "dataplex.assets.create", Field: "parent"},
		"GetAsset":         {Permission: "dataplex.assets.get", Field: "name"},
		"ListAssets":       {Permission: "dataplex.assets.list", Field: "parent"},
		"UpdateAsset":      {Permission: "dataplex.assets.update", Field: "asset.name"},
		"DeleteAsset":      {Permission: "dataplex.assets.delete", Field: "name"},
		"ListAssetActions": {Permission: "dataplex.assetActions.list", Field: "parent"},
	}), methodRows("/google.cloud.dataplex.v1.MetadataService/", map[string]Method{
		"CreateEntity":    {Permission: "dataplex.entities.create", Field: "parent"},
		"GetEntity":       {Permission: "dataplex.entities.get", Field: "name"},
		"ListEntities":    {Permission: "dataplex.entities.list", Field: "parent"},
		"UpdateEntity":    {Permission: "dataplex.entities.update", Field: "entity.name"},
		"DeleteEntity":    {Permission: "dataplex.entities.delete", Field: "name"},
		"CreatePartition": {Permission: "dataplex.partitions.create", Field: "parent"},
		"GetPartition":    {Permission: "dataplex.partitions.get", Field: "name"},
		"ListPartitions":  {Permission: "dataplex.partitions.list", Field: "parent"},
		"DeletePartition": {Permission: "dataplex.partitions.delete", Field: "name"},
	}), methodRows("/google.cloud.dataplex.v1.DataScanService/", map[string]Method{
		"CreateDataScan": {Permission: "dataplex.datascans.create", Field: "parent"},
		"GetDataScan": {Permission: "dataplex.datascans.get", Field: "name",
			ByValue: &ByValue{Field: "view", Values: []string{"FULL", "10"}, Permission: "dataplex.datascans.getData"}},
		"ListDataScans":  {Permission: "dataplex.datascans.list", Field: "parent"},
		"UpdateDataScan": {Permission: "dataplex.datascans.update", Field: "data_scan.name"},
		"DeleteDataScan": {Permission: "dataplex.datascans.delete", Field: "name"},
		"RunDataScan":    {Permission: "dataplex.datascans.run", Field: "name"},
		"GetDataScanJob": {Permission: "dataplex.datascans.get", Field: "name",
			ByValue: &ByValue{Field: "view", Values: []string{"FULL", "10"}, Permission: "dataplex.datascans.getData"}},
		"ListDataScanJobs":         {Permission: "dataplex.datascans.get", Field: "parent"},
		"CancelDataScanJob":        {Permission: "dataplex.datascans.cancel", Field: "name"},
		"GenerateDataQualityRules": {Permission: "dataplex.datascans.getData", Field: "name"},
	})),
	Deny: func(permission, resource string) error {
		return grpcDenied("The caller does not have permission", permission, resource, true)
	},
}

func init() {
	Services["google.cloud.dataplex.v1.DataplexService"] = Dataplex
	Services["google.cloud.dataplex.v1.MetadataService"] = Dataplex
	Services["google.cloud.dataplex.v1.DataScanService"] = Dataplex
}
