package components

import "strings"

// Cloud SQL maintenance versions (#2416). Cloud SQL names each release of
// an instance's software a maintenance version, "the current software
// version on the instance" (the sqladmin v1 reference's maintenanceVersion),
// spelled as the engine's minor version, an R and the release's date, and
// a build number: POSTGRES_16_9.R20250302.00_31, MYSQL_5_7_38.R20220809.02_00,
// SQLSERVER_2019_STANDARD_CU16_GDR.R20220821.00_00 (Google's
// self-service-maintenance pages and maintenance page, read 2026-12-03:
// "To determine its release date, check the name of the maintenance
// version").
//
// Here a release is one digest-pinned official image of the version's
// engine: the minor version is the server's own, the date is the image's
// build date (its config's created time, docker buildx imagetools inspect,
// 2026-12-03), and the build number is 00_00. UNVERIFIED (re-read 2026-12-03:
// Google's build numbers name its own builds; CloudBurrow has none): the 00_00.
//
// A version's releases are oldest first; the last is the image a new
// instance of the version gets (CloudSQLVersionImages). An older release
// stays listed with its image, so an instance on it keeps running it until
// self-service maintenance (or a maintenance event) moves it to a newer one.

// CloudSQLRelease is one maintenance version of a databaseVersion and the
// image that runs it.
type CloudSQLRelease struct {
	MaintenanceVersion string
	Image              string
}

// CloudSQLPostgres1614Image is PostgreSQL 16.14, POSTGRES_16's release
// before 16.15 (CloudSQLPostgres16Image): the official postgres:16.14-alpine,
// last built 2026-07-08, pinned by its index's digest (docker buildx
// imagetools inspect, 2026-12-03).
const CloudSQLPostgres1614Image = "postgres:16.14-alpine@sha256:57c72fd2a128e416c7fcc499958864df5301e940bca0a56f58fddf30ffc07777" // 16.14

// The older releases of the current majors (#2432), so an instance of
// each has a maintenance version to move to. Each is the official image's
// earlier build, pinned by its index's digest, with its config's created
// time as the release date (docker buildx imagetools inspect, 2026-12-03).
// A MySQL instance's self-service maintenance keeps its minor version, so
// MYSQL_8_4's is an earlier build of 8.4.11 itself: the index mysql:8.4.11
// pointed at on 2026-09-12 (docker-library/repo-info's
// repos/mysql/remote/8.4.11.md at 0f0c69aaf, MYSQL_VERSION=8.4.11-1.el9).
const (
	CloudSQLPostgres1710Image   = "postgres:17.10-alpine@sha256:742f40ea20b9ff2ff31db5458d127452988a2164df9e17441e191f3b72252193" // 17.10, built 2026-07-07
	CloudSQLPostgres184Image    = "postgres:18.4-alpine@sha256:9a8afca54e7861fd90fab5fdf4c42477a6b1cb7d293595148e674e0a3181de15"  // 18.4, built 2026-07-07
	CloudSQLMySQL8411PriorImage = "mysql:8.4.11@sha256:85b9bf2e29cf836ecb8c2a15a935d4ba0c606631dff1dd79531a11983c638f2a"          // 8.4.11, built 2026-09-12
)

// CloudSQLMaintenanceReleases are each served databaseVersion's
// maintenance versions, oldest first.
var CloudSQLMaintenanceReleases = map[string][]CloudSQLRelease{
	"POSTGRES_9_6": {{"POSTGRES_9_6_24.R20220104.00_00", CloudSQLPostgres96Image}},
	"POSTGRES_10":  {{"POSTGRES_10_23.R20221112.00_00", CloudSQLPostgres10Image}},
	"POSTGRES_11":  {{"POSTGRES_11_22.R20231208.00_00", CloudSQLPostgres11Image}},
	"POSTGRES_12":  {{"POSTGRES_12_22.R20241206.00_00", CloudSQLPostgres12Image}},
	"POSTGRES_13":  {{"POSTGRES_13_23.R20251114.00_00", CloudSQLPostgres13Image}},
	"POSTGRES_14":  {{"POSTGRES_14_24.R20260921.00_00", CloudSQLPostgres14Image}},
	"POSTGRES_15":  {{"POSTGRES_15_19.R20260921.00_00", CloudSQLPostgres15Image}},
	"POSTGRES_16": {
		{"POSTGRES_16_14.R20260708.00_00", CloudSQLPostgres1614Image},
		{"POSTGRES_16_15.R20260921.00_00", CloudSQLPostgres16Image},
	},
	"POSTGRES_17": {
		{"POSTGRES_17_10.R20260707.00_00", CloudSQLPostgres1710Image},
		{"POSTGRES_17_11.R20260921.00_00", CloudSQLImage},
	},
	"POSTGRES_18": {
		{"POSTGRES_18_4.R20260707.00_00", CloudSQLPostgres184Image},
		{"POSTGRES_18_6.R20260920.00_00", CloudSQLPostgres18Image},
	},
	"MYSQL_5_6": {{"MYSQL_5_6_51.R20211221.00_00", CloudSQLMySQL56Image}},
	"MYSQL_5_7": {{"MYSQL_5_7_44.R20231212.00_00", CloudSQLMySQL57Image}},
	"MYSQL_8_0": {{"MYSQL_8_0_46.R20260504.00_00", CloudSQLMySQL80Image}},
	"MYSQL_8_4": {
		{"MYSQL_8_4_11.R20260912.00_00", CloudSQLMySQL8411PriorImage},
		{"MYSQL_8_4_11.R20260921.00_00", CloudSQLMySQLImage},
	},
	"MYSQL_9_7": {{"MYSQL_9_7_4.R20261214.00_00", CloudSQLMySQL97Image}},
}

// CloudSQLMaintenanceImage is the image of version's maintenance version
// mv, "" for one version has not.
func CloudSQLMaintenanceImage(version, mv string) string {
	for _, r := range CloudSQLMaintenanceReleases[version] {
		if r.MaintenanceVersion == mv {
			return r.Image
		}
	}
	return ""
}

// CloudSQLLatestMaintenance is version's newest maintenance version, ""
// for a version with none.
func CloudSQLLatestMaintenance(version string) string {
	rs := CloudSQLMaintenanceReleases[version]
	if len(rs) == 0 {
		return ""
	}
	return rs[len(rs)-1].MaintenanceVersion
}

// CloudSQLMaintenanceMinor is mv's minor version, the part before the
// release: POSTGRES_16_15 for POSTGRES_16_15.R20260921.00_00.
func CloudSQLMaintenanceMinor(mv string) string {
	minor, _, _ := strings.Cut(mv, ".R")
	return minor
}
