# Backup and DR

CloudBurrow serves the Backup and DR Service API v1 (`backupdr.googleapis.com`, #1433) as far as
Cloud SQL's and Compute Engine's integrations use it: backup vaults, backup plans with their rules,
backup plan associations that enroll a Cloud SQL instance, a Compute Engine VM or a disk, the data
sources they make in the plan's vault, and the backups taken of them. Cloud SQL restores its
backups, and recovers a data source's instance to a point in time (`instances.pointInTimeRestore`,
#1425); `backups.restore` restores a VM's or a disk's backup to a new VM or disk
([Compute Engine VMs and disks](#compute-engine-vms-and-disks-2075)). AlloyDB clusters and
Filestore instances are protected too, and restored by their own APIs
([AlloyDB clusters and Filestore instances](#alloydb-clusters-and-filestore-instances-1524)).

It is opt-in, beside a Cloud SQL, Compute Engine, AlloyDB or Filestore service:

```sh
cloudburrow up --services cloudsql,cloudsql-mysql,storage,backupdr
```

Add `compute` to back up Compute Engine VMs and disks, `alloydb` for AlloyDB clusters and
`filestore` for Filestore instances.

It runs in the CLI process on `--port-backupdr` (default `9024`, moved by `--port-base`), bound
only when `backupdr` and one of `cloudsql`, `cloudsql-mysql`, `compute`, `alloydb` or `filestore`
are enabled. `cloudburrow env` exports
`CLOUDBURROW_BACKUPDR_ENDPOINT` and `CLOUDSDK_API_ENDPOINT_OVERRIDES_BACKUPDR`, `cloudburrow
gcloud-setup` writes the `backupdr` override for `gcloud backup-dr`, and `cloudburrow terraform`
sets the provider's `backup_dr_custom_endpoint`. No client library reads the variable, so pass
`http://<it>/` to `option.WithEndpoint` of `google.golang.org/api/backupdr/v1`:

```go
svc, _ := backupdr.NewService(ctx,
    option.WithEndpoint("http://"+os.Getenv("CLOUDBURROW_BACKUPDR_ENDPOINT")+"/")) // application default credentials: the fixture after cloudburrow env (#3413)
```

Per-method status is generated in [coverage/backupdr.md](coverage/backupdr.md); the claims and
their tests are in [compatibility.md](compatibility.md#backup-and-dr-service--backupdrgoogleapiscom-v1).

## What is served

Everything is under `projects/{project}/locations/{location}`; `locations.list` and `get` answer
the regions CloudBurrow lists, and `-` lists every location's vaults, plans and associations.

| Resource | Methods | What it does |
|---|---|---|
| `backupVaults` | `create`, `get`, `list`, `delete` | `backupMinimumEnforcedRetentionDuration` is required (`"86400s"`), `accessRestriction` defaults to `WITHIN_ORGANIZATION`. `backupCount` and `deletable` are read from what the vault holds. Deleting a vault a plan uses is FAILED_PRECONDITION; one holding data sources needs `force=true`, which deletes their backups too. `allowMissing=true` makes a missing vault a done delete. |
| `backupPlans` | `create`, `get`, `list`, `delete` | `resourceType` is `sqladmin.googleapis.com/Instance`, `compute.googleapis.com/Instance` or `Disk`, `alloydb.googleapis.com/Cluster` or `file.googleapis.com/Instance`, each checked against its documented limits ([below](#alloydb-clusters-and-filestore-instances-1524)); `backupVault` must exist; at least one rule, each with a unique `ruleId`, a positive `backupRetentionDays` and a `standardSchedule` (`recurrenceType` HOURLY, DAILY, WEEKLY, MONTHLY or YEARLY, an IANA `timeZone`, `hourlyFrequency` for HOURLY, an optional `backupWindow`). `logRetentionDays` is kept and reported. A plan an association applies cannot be deleted. |
| `backupPlanAssociations` | `create`, `get`, `list`, `delete`, `triggerBackup` | `resource` is `projects/{project}/instances/{instance}` (with or without `//sqladmin.googleapis.com/`), `resourceType` `sqladmin.googleapis.com/Instance`; the instance must exist. An instance is protected by one association at a time. Creating it makes a data source in the plan's vault (or reuses the one an earlier association left there); `rulesConfigInfo` reports each rule's last backup. Deleting it stops protection; the data source and its backups stay. `triggerBackup` with a `ruleId` takes an on-demand backup, kept for the rule's retention or `customRetentionDays`. |
| `backupVaults.dataSources` | `get`, `list` | The instance protected (`dataSourceGcpResource.cloudSqlInstanceDatasourceProperties`: name, version, tier, create time), `backupCount`, and `backupConfigInfo` (last backup state and consistency time, the plan and association). `configState` is ACTIVE while an association applies, PASSIVE after. |
| `backupVaults.dataSources.backups` | `get`, `list`, `delete` | `state` CREATING, ACTIVE or ERROR from the Cloud SQL backup underneath, `backupType` SCHEDULED or ON_DEMAND, `consistencyTime` when it finished, `expireTime` from the retention, `cloudSqlInstanceBackupProperties` and `gcpBackupPlanInfo`. `-` as the data source lists a vault's every backup. `delete` inside the backup's `enforcedRetentionEndTime` is FAILED_PRECONDITION: "you can delete a backup only after it has exceeded its minimum enforced retention period" (#1844). |
| Updates (#1462) | `backupVaults.patch`, `backupPlans.patch`, `backupPlanAssociations.patch`, `dataSources.patch`, `backups.patch` | `updateMask` is required (camelCase or snake_case); a field outside these is 400. A vault: description, labels, `backupMinimumEnforcedRetentionDuration`, `accessRestriction`, `effectiveTime`, with `validateOnly`. A plan: description, labels, `backupRules`, `logRetentionDays`, checked as on create. An association: `backupPlan` only, as Google documents; a plan in another vault gives the instance a data source there, and the old one goes PASSIVE. A data source: labels, with `allowMissing` an upsert (#2413, below). A backup: `expireTime`, `enforcedRetentionEndTime` (extended, never reduced; `expireTime` cannot come before it), labels, description. |
| `backupPlans.revisions` | `get`, `list` | Each create and patch of a plan is a revision, `v0`, `v1`, …, newest first: the current one ACTIVE, the others INACTIVE, each with its `backupPlanSnapshot`. The plan reports `revisionId` and `revisionName`; associations and data sources name the current one, and each backup the one it was taken under. |
| Views (#1462) | `backupVaults.fetchUsable`, `backupVaults.testIamPermissions`, `backupPlanAssociations.fetchForResourceType`, `backups.fetchForResourceType`, `dataSourceReferences.get`, `list`, `fetchForResourceType` | Over what the service holds; a resource type other than `sqladmin.googleapis.com/Instance` lists nothing. `testIamPermissions` returns every permission asked (IAM is not enforced). A data source reference is `{location}/dataSourceReferences/{data source id}`, the project-level view of the data source. |
| `operations` | `get`, `list`, `cancel`, `delete` | `cancel` sets `requestedCancellation` on a running operation (a backup already being dumped still finishes); `delete` forgets the record. Every mutation returns a `google.longrunning.Operation` with `OperationMetadata`: done at once, with the resource as its response, except `triggerBackup`, whose operation runs until the backup is taken (or fails, with the error). Operations are kept in memory. |

The records are kept in the instance directory (`backupdr.json`) for a persistent instance, and
in memory for an ephemeral one.

## Backups are real Cloud SQL backups

A Backup and DR backup is a Cloud SQL backup run of the instance (#1330, #1380): each
application database dumped with the engine's own tools, with a point-in-time recovery base. The
Cloud SQL Admin API keeps it marked as the Backup and DR Service's, so:

- `backupRuns.list` and `get` do not show it, as Cloud SQL lists only its own backups;
- deleting the instance does not delete it, as a vault's backup outlives its instance;
- deleting the Backup and DR backup, or its expiry, deletes its dump.

**Scheduled backups.** Once a minute each association's rules are checked: a backup is due when
the time, in the rule's `timeZone`, is inside its `backupWindow` (all day without one), on a day
the schedule names (`daysOfWeek` for WEEKLY, `daysOfMonth` for MONTHLY, `months` and
`daysOfMonth` for YEARLY), and the rule has taken none since this window opened (for HOURLY,
none in the last `hourlyFrequency` hours). A backup whose time passes while CloudBurrow is not
running is taken at the next check inside its window, not afterwards. Expired backups are
deleted by the same check.

## Restoring

Cloud SQL restores its Backup and DR backups, as it does at Google:

- **A backup into an instance:** `instances.restoreBackup` on the target instance with
  `backupdrBackup` set to the backup's name
  (`projects/…/locations/…/backupVaults/…/dataSources/…/backups/…`), instead of
  `restoreBackupContext` (giving both is 400). The target's databases are dropped and the
  backup's loaded, as any restore; the source instance may since have been deleted.
- **A backup into a new instance (#1922):** the same call on an instance name that does not
  exist yet (gcloud `sql backups restore BACKUP --restore-instance NEW --region R`; the console's
  Restore, "Restore to a new instance"). The instance is created with the backup's settings, as
  Google's "creates a new instance based on the configuration stored in your backup" says,
  overridden by `restoreInstanceSettings`, and the backup is loaded into it. Refused as Google
  refuses them: a different major `databaseVersion` (400, "You can't change the instance's major
  database version"), a `restoreInstanceSettings.name` other than the instance restored to (400),
  a read replica's fields (400), a backup that does not exist (404), and a
  `restoreBackupContext` into a missing instance (404). A smaller `dataDiskSizeGb` is raised to
  the backup's, as Cloud SQL's restore guide says. Terraform's `google_sql_database_instance`
  with `backupdr_backup` inserts the instance and then restores the backup into it
  (`TestBackupDRRestoreToANewInstance`).
- **A point in time into a new instance:** `instances.pointInTimeRestore` (gcloud `sql
  instances point-in-time-restore DATASOURCE TARGET POINT_IN_TIME`) with the data source. The
  request is checked as Google checks it (#1425), the data source is resolved to the instance it
  protects, and the target is created by the clone-to-a-time path (#1330): the instance's
  settings, recovered from its newest base before that time and its log. The instance needs
  point-in-time recovery (PostgreSQL) or the binary log (MySQL) on, and the time must be in its
  recovery window, as for `instances.clone` with `pointInTime`. The target is made in the
  request's parent project, which may be another project than the data source's instance's
  (#1524): there it takes `privateNetwork`, `allocatedIpRange`, `preferredZone` and
  `preferredSecondaryZone` from the request, and, with no `privateNetwork`, a public IP (the
  source's private network and Private Service Connect settings are its own project's) and an
  empty `allocatedIpRange` (`TestCloudSQLCrossProjectPointInTimeRestore1524`, PostgreSQL 17 and
  MySQL 8.4).

Without `--services backupdr`, both answer 501 saying the Backup and DR Service is not served.

## Job logs (#1924)

Each backup and restore job is written to this instance's Cloud Logging (start `logging` beside
`backupdr`) as Google writes it
(<https://docs.cloud.google.com/backup-disaster-recovery/docs/monitor-reports/backupvault-backup-recovery-jobs>):

- `backupdr.googleapis.com/bdr_backup_restore_jobs`, on the monitored resource
  `backupdr.googleapis.com/BackupDRProject` (`resource_container`, `location`): each scheduled
  and on-demand backup, each restore (`instances.restoreBackup` with `backupdrBackup`) and each
  point-in-time restore, once RUNNING when it starts and once SUCCESSFUL or FAILED when it ends,
  with one `jobId`. The `jsonPayload` holds `jobCategory` (`SCHEDULED_BACKUP`,
  `ON_DEMAND_BACKUP`, `RESTORE`, `PITR`), `jobStatus`, `startTime`, `endTime`, `duration`,
  `sourceResourceName`, `sourceResourceId`, `sourceResourceLocation`, `resourceType`,
  `backupRule`, `backupVaultName`, `backupPlanName`, `dataSourceName`, `backupName`,
  `incrementalBackupSizeGib`, `restoreResourceName`, `recoveryPointTime`, and, when it failed,
  `errorType`, `errorCode` and `errorMessage` (a backup of a deleted instance is `NOT_FOUND`,
  code 5). A failed entry's severity is ERROR.
- `backupdr.googleapis.com/bdr_backup_plan_jobs`, on `backupdr.googleapis.com/BackupPlan`:
  each backup plan and backup plan association create, update and delete.

The entries go through Cloud Logging's own write path, so a sink routes them to BigQuery. The
console's **Jobs** page lists the same jobs: backup and restore jobs on its Jobs tab, with
**Current failures** (per error type, the resources whose last backup job failed), plan and
association jobs on System Jobs, and Google's time range (1h, 6h, 12h, 24h by default, 7d or
14d; any other is refused). Google's Reports, Looker Studio over that BigQuery sink, are not
run. `TestBackupDRJobLogsStoredBytesAndOnDemandRetention` and `TestBackupDRRestoreToANewInstance`
read the entries through `cloud.google.com/go/logging/logadmin`;
`TestBackupDRRestoreToANewInstanceAndJobsThroughThePages` drives the Jobs page.

## Compute Engine VMs and disks (#2075)

With `compute` beside `backupdr`, a plan's `resourceType` may also be
`compute.googleapis.com/Instance` or `compute.googleapis.com/Disk`, with the same rules, windows
and retention as Cloud SQL's. An association's `resource` is
`projects/{project}/zones/{zone}/instances/{vm}` or `.../disks/{disk}` (or the
`//compute.googleapis.com/` or `https://www.googleapis.com/compute/v1/` form); it must exist. No
management server is needed, as Google's vaulted backups of Compute Engine use none.

A backup snapshots each disk (every disk attached to the VM, or the one disk) through the
instance's Compute Engine API, into snapshots only the vault reaches: the project's
`snapshots.list` and `get` do not show them, and deleting the backup, its expiry or a forced vault
delete deletes them. A VM's backup keeps its configuration as it was (machine type, network
interfaces, metadata, labels, tags, scheduling, service accounts and each disk), reported as
`computeInstanceBackupProperties`; a disk's as `diskBackupProperties`. The data source reports
`computeInstanceDatasourceProperties` or `diskDatasourceProperties`.

`backups.restore` makes a new resource, as Google's restore pages describe
(<https://docs.cloud.google.com/backup-disaster-recovery/docs/cloud-console/compute/compute-instance-restore>,
<https://docs.cloud.google.com/backup-disaster-recovery/docs/cloud-console/compute/disk-restore>):

- a VM's backup with `computeInstanceTargetEnvironment` (`project`, `zone`) and
  `computeInstanceRestoreProperties` (a required `name`, and overrides such as `machineType`,
  `networkInterfaces`, `metadata`, `labels`, `tags`, `scheduling`, `serviceAccounts`): a new VM
  with a new disk from each disk's snapshot;
- a disk's backup, or one disk of a VM's (`diskRestoreProperties.instanceBackupSource` with
  `bootDisk` or `sourceDeviceName`), with `diskTargetEnvironment` and `diskRestoreProperties`
  (`name`, a `sizeGb` no smaller than the backup's, `type`, `description`, `labels`): a new disk.

The restored disks hold the backup's data. A disk's backup into a VM, or a Cloud SQL backup, is
400 (a Cloud SQL backup is restored with `instances.restoreBackup` and `backupdrBackup`). Neither
page documents an in-place restore of a vaulted backup, so none is offered. The restore is logged
as a RESTORE job.

## AlloyDB clusters and Filestore instances (#1524)

A plan of `resourceType` `alloydb.googleapis.com/Cluster` or `file.googleapis.com/Instance`
protects a cluster or an instance of this instance's AlloyDB or Filestore, in process, as Google's
guides lay it out
([AlloyDB](https://docs.cloud.google.com/backup-disaster-recovery/docs/cloud-console/alloydb/alloydb-backup),
[Filestore](https://docs.cloud.google.com/backup-disaster-recovery/docs/cloud-console/filestore/filestore-instance-backup)):

- **The association** names the cluster (`projects/P/locations/L/clusters/C`) or the instance
  (`projects/P/locations/L/instances/I`, a zonal one also as `projects/P/zones/Z/instances/I`), in
  the plan's region; a Filestore instance must be Zonal, Regional or Enterprise ("enhanced
  backups" are not offered for the basic tiers). It carries
  `alloydbClusterBackupPlanAssociationProperties.clusterUid` or
  `filestoreInstanceBackupPlanAssociationProperties.instanceCreateTime`, and the data source
  `alloyDbClusterDatasourceProperties` (`name`, `clusterUid`, `pitrWindows`) or
  `filestoreInstanceDatasourceProperties`.
- **Attaching a plan to a cluster** turns its own automated and continuous backups off, as Google
  does, and records them in the cluster's `backupdrInfo.currentWindow` (the association, the data
  source, the log retention, and what was on before); removing the association moves that to
  `previousWindows` and gives the cluster its settings back. A plan with `logRetentionDays` keeps
  the primary's WAL, so the data source can be recovered to any time inside its window. A plan
  change must keep the vault ("The new plan must use the same backup vault"); the cluster is
  protected again with the new plan's log retention.
- **A backup** of a cluster is a dump of its primary's databases and users (and, with log
  retention, a base backup the WAL replays onto), with `alloyDbBackupProperties` (`storedBytes`,
  `chainId`, `databaseVersion`); of an instance, a copy of its share's files, with
  `filestoreInstanceBackupProperties.sourceInstance`. Each is kept apart from the project's own
  AlloyDB and Filestore backups and outlives the resource. "You can only run one backup job at a
  time": a second while one runs is FAILED_PRECONDITION, "Unable to queue the operation".
- **Restoring** always makes a new resource, as Google's do. AlloyDB's `clusters.restore` takes
  `backupdrBackupSource.backup` (a vault's backup) or `backupdrPitrSource` (`dataSource` and
  `pointInTime`, inside a window); the new cluster carries `backupdrBackupSource`, and a primary
  is then created on it. Filestore's `instances.create` takes `fileShares[].sourceBackupdrBackup`;
  the new instance's capacity must be at least the source's, and its tier not basic.
  `backups.restore` of either is 400 naming that call. Each restore is logged as a RESTORE job.

Those fields are in AlloyDB's and Filestore's REST discovery documents
(`google.golang.org/api/alloydb/v1`, `file/v1`) but in no published `alloydbpb` or `filestorepb`,
so they are served over JSON; gRPC sees the messages as published.

Plans enforce the limits the [backup plans overview](https://docs.cloud.google.com/backup-disaster-recovery/docs/concepts/backup-plan)
gives each type: an HOURLY rule repeats every 1 to 23 hours (6 to 23 for Cloud SQL); a rule's
retention is within its type's range for its recurrence (AlloyDB: hourly 1-90, daily 1-186, weekly
7-365, monthly 30-365 days; Filestore, Cloud SQL and disks: 1-90, 1-186, 7-366, 30-732; Compute
Engine VMs: 1-366, 1-1827, 7-1827, 30-3653); a backup window must be at least six hours long; and
`logRetentionDays` is "valid only for AlloyDB and Cloud SQL".

## Regional disks (#2206)

A plan for `compute.googleapis.com/RegionDisk` protects a Compute Engine regional disk
(`projects/P/regions/R/disks/D`; a zonal path is refused). Its backup snapshots the disk as a
zonal disk's does, and `diskBackupProperties` carries `region` and `replicaZones` in place of
`zone`. `backups.restore` with `regionDiskTargetEnvironment` (project, region and exactly two
replica zones of that region) makes a new regional disk; with `diskTargetEnvironment` a zonal
one. A VM's backup keeps which of its disks are regional and restores them regional, in the
target zone and the next zone of its region. The six-hour minimum backup window is Google's rule
for every vaulted backup plan ("It must be at least six hours long", backup plan concepts,
re-read 2026-11-24), so it applies to regional disks too.

## Restored disks' encryption keys and `clearOverridesFieldMask` (#1524)

As Google's restore pages and the restore reference document them (re-read 2026-12-02:
<https://docs.cloud.google.com/backup-disaster-recovery/docs/cloud-console/compute/disk-restore>,
<https://docs.cloud.google.com/backup-disaster-recovery/docs/cloud-console/compute/compute-instance-restore>,
<https://docs.cloud.google.com/backup-disaster-recovery/docs/reference/rest/v1/projects.locations.backupVaults.dataSources.backups/restore>):

- **By default a restored disk gets its source disk's key**: "If the source disk used a specific
  CMEK, the restored disk attempts to use that same CMEK"; a Google-managed source disk restores
  Google-managed. A backup records each disk's CryptoKey (without its version), and the restore's
  `disks.insert` (or the VM's `instances.insert`) names it.
- **Another key**: `diskRestoreProperties.diskEncryptionKey`, or a VM's
  `computeInstanceRestoreProperties.disks[].diskEncryptionKey` for the disk its `deviceName`
  names; Compute Engine checks it as it checks any disk's key (its location, its state). gcloud's
  `backups restore disk --kms-key` sends the first; `backups restore compute
  --create-disk=device-name=...,kms-key=...` has not been run (UNVERIFIED, re-read 2026-12-02: <https://docs.cloud.google.com/sdk/gcloud/reference/backup-dr/backups/restore/compute>).
- **`clearOverridesFieldMask`** (501 before): "a field mask used to clear server-side default
  values ... The most common current use case is clearing default encryption keys", with
  Google's paths `computeInstanceRestoreProperties.disks.*.disk_encryption_key` and
  `diskRestoreProperties.disk_encryption_key` (gcloud's `--clear-encryption-key`): the disks
  restore Google-managed unless the request names a key. The other fields a restore takes from
  the backup by default (`description`, `labels`, `tags`, `metadata`, `scheduling`,
  `canIpForward`, `deletionProtection`, `hostname`; a disk's `description` and `labels`) may be
  cleared the same way; any other path, or one naming the other kind of restore's properties,
  is 400 (Google's answer to one is UNVERIFIED, re-read 2026-12-02). Paths are taken in
  camelCase or snake_case. The `cloud.google.com/go/backupdr` client refuses to send a path
  with `*` over REST (its `FieldMask` check), so a VM's mask goes through the discovery client
  (`google.golang.org/api/backupdr/v1`) or gcloud.
- **Console**: Restore has Google's **Encryption** section: **Same as the source disk** (the
  default), **Google-managed encryption key**, or **Customer-managed encryption key (CMEK)** with
  the key, which a VM's restore gives every disk.

`TestBackupDRRestoreEncryptionKeys1524` (official Backup and DR, Compute Engine and Cloud KMS Go
clients, and gcloud) and `TestBackupDRRestoreEncryptionThroughThePage1524` (browser).

## Provisioned IOPS and throughput through a restore (#2424)

A Hyperdisk Balanced High Availability disk's backup records its `provisionedIops` and
`provisionedThroughput` in `diskBackupProperties` ("The number of IOPS provisioned for the source
disk"). A restore gives the new disk:

- `diskRestoreProperties.provisionedIops` and `provisionedThroughput` ("how many IOPS to provision
  for the disk", "how much throughput"), gcloud's `--provisioned-iops` and
  `--provisioned-throughput`, when set;
- otherwise the backed-up disk's, when it is restored as its own type; otherwise the type's
  defaults. Throughput left out is the backed-up (or default) one, brought within the range the
  IOPS allow.

The values must lie within Google's limits for the type (re-read 2026-12-03:
<https://docs.cloud.google.com/compute/docs/disks/hd-types/hyperdisk-balanced-ha>): 3,000 to
100,000 IOPS and at most 500 per GiB (a 4 or 5 GiB volume exactly 500 per GiB), and throughput from
MAX(140, IOPS/256) to MIN(2,400, IOPS/4) MiB/s; outside them the restore is INVALID_ARGUMENT
(wording UNVERIFIED, re-read 2026-12-03). A `pd-*` type (but `pd-extreme`'s IOPS) takes neither, INVALID_ARGUMENT; the
other Hyperdisk types and `pd-extreme` are 501, as Compute Engine here serves their performance
for no disk. A Hyperdisk Balanced High Availability disk is regional: restoring one with
`diskTargetEnvironment` is INVALID_ARGUMENT.

`computeInstanceRestoreProperties.disks[]` (an `AttachedDisk`, whose `initializeParams` has only
`replicaZones` and `diskName`) carries no provisioned performance: a VM's restore gives each such
disk its backed-up IOPS and throughput, also when `disks[].diskSizeGb` grows it (a larger disk only
widens the IOPS range). A restored regional disk takes `initializeParams.replicaZones` (gcloud's
`--create-disk replica-zones=`) when set, else the default ones ("restored with default replica
zones if not specified"): the VM's zone and the region's next; `replicaZones` for a zonal disk is
INVALID_ARGUMENT (wording UNVERIFIED, re-read 2026-12-03: <https://docs.cloud.google.com/backup-disaster-recovery/docs/reference/rest/v1/projects.locations.backupVaults.dataSources.backups/restore>). `TestBackupDRVMRestoreHyperdiskPerf2491`
(official Backup and DR and Compute Engine Go clients, and gcloud `backup-dr backups restore
compute --create-disk`) and `TestVMRestoreHAPerfAndReplicaZones2491` (unit) (#2491).

`TestBackupDRRestoreHyperdiskPerf2424` (official Backup and DR and Compute Engine Go clients, the
discovery `backupdr/v1` client for `diskBackupProperties`, which `cloud.google.com/go/backupdr`'s
protos lack, and gcloud) and `TestRestoreHyperdiskBalancedHAPerf2424` (unit).

### gcloud's restores return at once; a vault deleted during a restore (#2494)

- gcloud `backup-dr backups restore disk` and `restore compute` are `--async` by default
  ("Enabled by default, use `--no-async` to disable",
  <https://docs.cloud.google.com/sdk/gcloud/reference/backup-dr/backups/restore/disk>; Cloud SDK 593.0.0's
  `restore/disk.py` and `compute.py` set the flag's default to true). So they return with the restore's
  operation still running, against Google as here; the operation itself ends only when the disk or VM is
  made. With `--no-async` gcloud polls `operations.get` until it is done, and the restored disk is READY
  when gcloud returns: `TestBackupDRRestoreHyperdiskPerf2424` and `TestBackupDRVMRestoreHyperdiskPerf2491`
  run gcloud that way.
- Google's docs do not say what a restore does when its vault is deleted under it (re-read 2026-12-03:
  <https://docs.cloud.google.com/backup-disaster-recovery/docs/reference/rest/v1/projects.locations.backupVaults/delete>
  documents `force` as "any data source from this backup vault will also be deleted"). They do say a vault
  cannot be deleted until every backup in it is past its enforced retention
  (<https://docs.cloud.google.com/backup-disaster-recovery/docs/cloud-console/backup-vault-create>), which
  `backupVaults.delete` enforces here, with or without `force` (#2498). A restore whose backup's snapshot
  goes before its copy reads it fails at once, NOT_FOUND with Compute Engine's
  "The resource '…/global/snapshots/…' was not found" (wording UNVERIFIED, re-read 2026-12-03: <https://docs.cloud.google.com/backup-disaster-recovery/docs/reference/rest/v1/projects.locations.backupVaults/delete>), and leaves no disk; a copy
  already reading it finishes. Before, such a copy waited out a 10-minute timeout.
  `TestBackupDRRestoreHyperdiskPerf2424` (compat), `TestCopyVerdict2494`, `TestSourceGone2494` and
  `TestWaitComputeNotFound2494` (unit).

## Data sources made by an upsert (#2413)

`dataSources.patch` with `allowMissing` ("Enable upsert") makes the missing data source in its
vault, which must exist (NOT_FOUND otherwise), with the mask's fields (labels) from the body. Its ID
follows the other Backup and DR IDs' rule (1 to 63 lowercase letters, digits and hyphens),
INVALID_ARGUMENT otherwise; `requestId` must be a UUID. Google does not say what an upserted data
source protects (re-read 2026-12-03: the reference says only "Enable upsert"), and only a backup
plan association, or the appliance, points a data source at a resource
(`dataSourceGcpResource.gcpResourcename` is output only). So it protects nothing: `configState`
`PASSIVE` ("no longer protected (but may have backups under it)"), `backupCount` 0, no
`dataSourceGcpResource`. A second patch updates it like any data source, and its vault is deleted
with `force` or `ignoreInactiveDatasources`. `TestBackupDRDataSourceUpsert2413` (official Go
client) and `TestDataSourcePatchAllowMissing2413` (unit). gcloud has no command for it: Cloud SDK
594.0.1's `backup-dr data-sources` has only `describe` and `list` (no `update`, no `--allow-missing`;
checked 2026-12-03, #2491).

## Enforced retention and the project lien (#2498, #2501)

A backup inside its enforced retention (`enforcedRetentionEndTime` still ahead) cannot be deleted,
and neither can its vault, even with `force` and `ignoreBackupPlanReferences`: "You cannot delete a
backup vault until all contained backups meet their enforced retention and are expired or manually
deleted" (<https://docs.cloud.google.com/backup-disaster-recovery/docs/cloud-console/backup-vault-create>).

Its project cannot be deleted either. "Backup and DR automatically applies a project-level lien to any
project containing a backup vault with backups protected by enforced retention" (same page): taking such
a backup places a Resource Manager lien on the vault's project, restricting
`resourcemanager.projects.delete`. `gcloud alpha resource-manager liens list --project=PROJECT` (or
`liens.list`) shows it, and `gcloud projects delete` is refused with "A lien to prevent deletion was
placed on the project by [backupdr.googleapis.com]. Remove the lien to allow deletion." If you delete the
lien, the next backup with enforced retention places it again, as Google documents ("If you create a new
backup with enforced retention in the project, Backup and DR re-applies the lien automatically",
<https://docs.cloud.google.com/backup-disaster-recovery/docs/configuration/project-liens>).

The lien is lifted once no backup in the project is inside its enforced retention: each was deleted,
expired, or is past its `enforcedRetentionEndTime`. Google's pages don't say when Backup and DR lifts it,
nor give the lien's origin or reason, so `backupdr.googleapis.com` and the reason here are UNVERIFIED
(re-read 2026-12-03:
<https://docs.cloud.google.com/backup-disaster-recovery/docs/configuration/project-liens>). A vault with a 0-day minimum enforced retention (the documented minimum) places no lien.

## What is refused

Each answers 501 UNIMPLEMENTED with the reason:

- **A resource type Backup and DR does not protect here**, such as a bucket: 501 naming the
  workload types served. (A Compute Engine, AlloyDB or Filestore plan or association without its
  service is FAILED_PRECONDITION, naming `--services`.)
- **Restore settings Compute Engine here does not serve yet**: restore properties such as
  storage pools (#3054), confidential VMs (#3055) and GPUs (#3056), and
  provisioned IOPS or throughput for a disk type other than Hyperdisk Balanced High Availability.
  Disk keys and `clearOverridesFieldMask` are served since #1524, Hyperdisk Balanced High
  Availability's provisioned performance since #2424 (below), and `instanceEncryptionKey`
  (gcloud's `--instance-kms-key`) since #2568: the restored VM gets the restore's key, checked by
  Compute Engine as any instance's (a backup keeps none, so without one the VM has none;
  `TestBackupDRRestoreInstanceEncryptionKey2568`). `reservationAffinity` (gcloud
  `--reservation-affinity any|none|specific` and `--reservation`) is served since #3053: the
  restored VM consumes a reservation as any new VM does ([compute.md](compute.md#reservations-3053));
  a backup keeps no affinity, so without one the VM consumes any matching reservation, Google's
  default. A specific reservation the VM can't consume fails the restore with Compute Engine's
  "No available resources in specified reservations" (`TestComputeReservationsAndBackupDRRestore3053`).
- **The appliance protocol** (`dataSources.initiateBackup`, `finalizeBackup`, `abandonBackup`,
  `fetchAccessToken`, `setInternalStatus`, `remove`): what a backup/recovery appliance calls. It
  cannot be built locally, for these reasons (re-read 2026-12-01):
  - The reference marks `initiateBackup`, `finalizeBackup`, `abandonBackup` and `fetchAccessToken`
    "Internal only", and none of the six methods is in googleapis' public `backupdr/v1` protos.
  - `fetchAccessToken` hands the appliance "the downscoped token" for a `readLocation` and
    `writeLocation`. Google does not document the storage protocol behind those locations, so no
    local appliance could write a backup's generations there as Google's does.
  - The appliance is a Google-built image. Only Google's console wizard or its Terraform module
    deploys it ("Creating backup/recovery appliances using gcloud CLI is not supported"), and
    Google does not distribute it.
  - Its host agents' data path (iSCSI and NFS) is documented only in fragments.

  Backup vaults and plans protect Cloud SQL, Compute Engine, AlloyDB and Filestore without one.

IAM is not enforced on any of it, as elsewhere (ADR-0004).

## Customer-managed encryption keys and resource backup configs (#1501)

- **`encryptionConfig.kmsKeyName`** on `backupVaults.create`: a CryptoKey of this instance's Cloud
  KMS (start with `kms` in `--services`; without it the create is `FAILED_PRECONDITION`), in the
  vault's location (400 otherwise). The vault gets a data key of its own, 256-bit AES, wrapped by
  the CryptoKey and kept only wrapped; the vault answers `encryptionConfig.kmsKeyName`. The key is
  checked by unwrapping the data key before each backup into the vault (`triggerBackup` and the
  scheduled ones) and each restore from it (`instances.restoreBackup` with `backupdrBackup`):
  while the key's version is disabled or destroyed both fail `FAILED_PRECONDITION` naming the key,
  and they work again once it is enabled. What the key encrypts follows Google's table of
  workloads (docs re-read 2026-11-30:
  <https://docs.cloud.google.com/backup-disaster-recovery/docs/concepts/cmek>):
  - **Compute Engine instance: "Backup vault CMEK"** (#2321), "regardless of the instance's disk
    encryption status". Each disk's snapshot of a VM's backup gets a data key of its own, its
    storage sealed with it (the dm-crypt image Compute Engine's encrypted disks use), and the data
    key is wrapped by a key derived from the vault's data key, so only a restore given that key
    (`backups.restore`, a new VM or one of its disks) opens it. While the vault's key cannot be
    used, the backup and the restore are `FAILED_PRECONDITION` naming the key. Restored disks
    get their source disks' keys, as any restore's do (#1524, below).
  - **Compute Engine disk: "The source disk encryption key"**: a disk's snapshot keeps its
    disk's key, as a snapshot does, and "You must store these backups in a backup vault that is
    not configured with CMEK": `backupPlans.create` for `compute.googleapis.com/Disk` or
    `RegionDisk` in a vault with a key is 400 naming it (#2321; the wording is CloudBurrow's,
    UNVERIFIED (docs re-read 2026-11-30: <https://docs.cloud.google.com/backup-disaster-recovery/docs/concepts/cmek>): Google quotes no error).
  - **Cloud SQL: "The source instance's encryption key"**: the backups are Cloud SQL backup runs,
    the dumps the Cloud SQL Admin API keeps, which inherit the instance's key
    ([cloudsql.md](cloudsql.md#customer-managed-encryption-keys-1538)), not the vault's.
  - **AlloyDB cluster: "Backup vault CMEK key"**: "AlloyDB cluster backups use the Backup and DR
    backup vault key to encrypt the backup, rather than the source cluster key"
    (<https://docs.cloud.google.com/backup-disaster-recovery/docs/cloud-console/alloydb/alloydb-backup>),
    so its dump and users are sealed with a key derived from the vault's data key, and its restore
    (`clusters.restore` with `backupdrBackupSource` or `backupdrPitrSource`) is
    FAILED_PRECONDITION while the vault's key cannot be used
    ([alloydb.md](alloydb.md#customer-managed-encryption-keys-2313)).
  - **Filestore instance: "Backup vault CMEK"** (#2321): the backup's copy of the share is sealed
    (AES-256-GCM chunks, a random salt per file and a key derived from the vault's data key), and
    a restore (`instances.create` with `fileShares[].sourceBackupdrBackup`) is
    FAILED_PRECONDITION, with no instance made, while the vault's key cannot be used: "you cannot
    restore a backup if the Cloud KMS CryptoKey Encrypter/Decrypter ... role is revoked"
    (<https://docs.cloud.google.com/backup-disaster-recovery/docs/cloud-console/filestore/filestore-instance-restore>).
    The restored instance is of Google default encryption unless it names a `kmsKeyName`, as
    that page says.

  A vault without a key keeps Google default encryption for every workload. The console's Create
  backup vault has the key, and a vault's page shows it.
- **`resourceBackupConfigs.list`** answers a `ResourceBackupConfig` for each Cloud SQL instance
  of the project in the location (`-` for every one): `targetResource`
  (`//sqladmin.googleapis.com/projects/P/instances/I`), `targetResourceType`
  `CLOUD_SQL_INSTANCE`, and `backupConfigsDetails`: `CLOUD_SQL_INSTANCE_BACKUP_CONFIG` when the
  instance's automated backups are on, and `BACKUPDR_BACKUP_PLAN` for each backup plan association protecting
  it, with its vault, its rules and their last successful backups; `backupConfigured` and
  `vaulted` follow. Cloud SQL instances are the one workload served, so no other resource is
  listed. A vault's page in the console lists them as Protected resources.

## Fetching resource backup configs, trials and compliance metadata (#1536)

- **`resourceBackupConfigs.fetch`** answers the configs `list` does, in a
  `FetchResourceBackupConfigsResponse`. Both take the `filter` and `orderBy` that
  `gcloud backup-dr resource-backup-config list` sends: the keys `target_resource_display_name`,
  `target_resource_type`, `backup_configured`, `vaulted`,
  `backup_configs_details.backup_config_source_display_name` and `backup_configs_details.type`
  (camelCase too), compared with `=`, `!=` or `:` (a `backup_configs_details` key matches when any
  of the config's details does), joined by `AND` and `OR` (`OR` binding tighter, as in AIP-160) and
  negated with `NOT` or `-`. Parentheses, other keys and other operators are 400. `orderBy` is
  `target_resource_display_name`, with `desc` for the reverse; any other field is 400. `pageSize`
  is 100 by default and at most 500.
- **A folder's and the organization's `resourceBackupConfigs.fetch`**
  (`folders/F/locations/L`, `organizations/100000000001/locations/L`) answer the configs of every
  Cloud SQL instance in every project under the folder, through its subfolders, or under the
  organization, with the same `filter`, `orderBy` and paging; each config keeps its own project's
  name (`projects/P/locations/L/resourceBackupConfigs/…`). Backup and DR runs in the CLI's process
  beside Resource Manager and reads the projects under a folder from its registry, as Cloud
  Logging and Autokey read the hierarchy. A project with no parent is under no folder and not under
  the organization, as Resource Manager reports it. A folder or organization Resource Manager does
  not have is 403 `PERMISSION_DENIED`, as Google answers one you cannot see. The console's Find
  protected resources takes a folder or the organization, and names each row's project.
- **Trials** (`getTrial`, `trial.subscribe`, `trial.end`): the reference's states, per project
  and multi-region (`us`, `eu` or `asia`; another location is 400). A trial is `ELIGIBLE` until
  subscribed, then `SUBSCRIBED` with its `startTime` and an `endTime` 30 days later, after which it
  is `EXPIRED`. `trial.end` with an `endReason` (`MOVE_TO_PAID` or `DISCONTINUED`, required) makes
  it `UNSUBSCRIBED`, ending now. A project subscribes once: subscribing a trial that is not
  `ELIGIBLE`, or ending one that is not `SUBSCRIBED`, is `FAILED_PRECONDITION`. Trials are kept in
  `backupdr.json`. CloudBurrow bills nothing, so a trial changes no other answer.
- **`managementServers.msComplianceMetadata`** answers `isAssuredWorkload: false`: CloudBurrow runs
  no Assured Workloads, so no project is one. `projectId` is required.

The console's Backup and DR page has them as its own actions: **Find protected resources** (a
region, a filter and an order), **Show trial**, **Subscribe to trial**, **End trial** and **Check
Assured Workloads**.

## Management servers and default backup plans (#1524)

**Management servers** (`managementServers.create`, `get`, `list`, `delete`, `getIamPolicy`,
`setIamPolicy`, `testIamPermissions`) are served as the v1 reference describes them (re-read
2026-12-01):

- `managementServerId` is required.
- `requestId` must be a UUID other than the zero UUID.
- `type` is `BACKUP_RESTORE`.
- `networks` is optional, at most one ("only a single network is supported"), and peered by
  `PRIVATE_SERVICE_ACCESS`, the only mode. With Compute Engine served, the network must exist
  and have a private services access connection (a `VPC_PEERING` range connected to
  `servicenetworking.googleapis.com`, #2488); without one, create is `FAILED_PRECONDITION`
  (wording UNVERIFIED, re-read 2026-12-03: Google's pages quote no error, https://docs.cloud.google.com/backup-disaster-recovery/docs/deployment/deployment-plan).
- `description` is 2048 characters or less.
- A management server is `READY` once created. Create and delete return done operations.
- `list` takes a region or `-`.
- The IAM policy is stored with an etag. A stale etag is `ABORTED`, and nothing is enforced
  (ADR-0004).

A project has one management server ("Each Backup and DR deployment includes a single appliance
management console"), so a second one is `ALREADY_EXISTS`. It is created in a region, so a
multi-region is `INVALID_ARGUMENT`. Google quotes neither refusal, so both and their wording are
UNVERIFIED (re-read 2026-12-01).

What is not run is the management console itself: Google's AGM web UI and API, on a
Google-managed VM, which Google does not distribute. The record's `managementUri` names this
service's `/agm/` paths, which answer 501 with that reason. `oauth2ClientId` and `baProxyUri`,
which only the console and its appliances use, are left out.

**`serviceConfig.initialize`** creates the default backup vault and backup plan of a resource
type and answers their names (`backupVaultName`, `backupPlanName`):

- The request's location is the vault's location.
- `backupPlanLocation` is required for a multi-region vault and must be a region inside it.
  Otherwise the plan is in the vault's region.
- `cloudSqlInstanceInitializationConfig.edition` is required for Cloud SQL.
- `validateOnly` creates nothing.

The plans are those of Google's "Default backup plan" page (re-read 2026-12-01):
- **Names:** `default-compute-instance-plan-REGION`, `default-filestore-plan-REGION`,
  `default-alloydb-plan-REGION`, `default-csql-instance-ep-plan-REGION` and
  `default-csql-instance-e-plan-REGION`. A Cloud SQL plan whose vault is a multi-region one adds
  `-bv-MULTI_REGION`.
- **Schedule:** a daily backup between 00:00 and 06:00 in the region's time zone.
- **Retention:** 14 days, or 8 for Cloud SQL and AlloyDB.
- **Vault:** its minimum enforced retention is one day, unlocked. Compute Engine, Filestore and
  AlloyDB use a regional vault.

Initializing again answers the vault and plan already made.

These are UNVERIFIED (re-read 2026-12-01), because Google's pages don't give them:
- the vault's name, `default-backup-vault-LOCATION`;
- the rule's ID, `default-daily-rule`;
- each region's time zone;
- answering again instead of refusing;
- AlloyDB's retention: the page gives both 14 and 8 days;
- every refusal's wording.

Google's page also says both that the default plan "cannot be modified after creation" and that
users "can change the schedule in the backup plan". Here it is an ordinary plan, patched like any
other.

The console's Overview has **Set up management server**, **Show management server**, **Delete
management server** and **Apply default backup plan**.
`TestBackupDRManagementServersAndInitialize1524` covers the official client, gcloud's
`backup-dr management-servers` and `service-config init`, and Terraform's
`google_backup_dr_management_server` and `google_backup_dr_service_config`.
`TestBackupDRManagementServerAndDefaultPlanThroughThePage1524` covers the console.

## gcloud and Terraform

`gcloud backup-dr backup-vaults`, `backup-plans`, `backup-plan-associations`, `data-sources` and
`backups` reach the server through the configuration `gcloud-setup` writes (`TestGcloudBackupDR`),
and so does `resource-backup-config list` with its `--filter` and `--sort-by`
(`TestGcloudBackupDRResourceBackupConfigFilter`). gcloud has no command for trials or compliance
metadata, and the Terraform provider no resource for them. gcloud's `backup-dr backups restore`
has only `compute` and `disk`, which restore a VM's and a disk's backup with `--name`,
`--target-zone` and `--target-project` (`TestGcloudBackupDRRestoreCompute`,
`TestGcloudBackupDRRestoreDisk`): a Cloud SQL backup is restored with `gcloud sql backups restore`,
as Google's guide does (`TestBackupDRRestoreToANewInstance`).
The Terraform provider's `google_backup_dr_backup_vault`, `google_backup_dr_backup_plan` and
`google_backup_dr_backup_plan_association` apply, plan clean and destroy through
`backup_dr_custom_endpoint` (`TestTerraformBackupDR`), and so do plans for
`compute.googleapis.com/Instance` and `Disk` with associations of a `google_compute_instance` and a
`google_compute_disk` (`TestTerraformBackupDRCompute`).

## The console

The console's **Backup and DR** page lists vaults, plans, associations, data sources and backups,
creates and deletes them, takes an on-demand backup, and restores a backup into an instance or
a data source to a point in time. Create Backup plan's and Schedule backup's Resource Type, and
Vaulted backups' Filter table, offer Compute Engine and Disk; a VM's or a disk's page restores a
backup to a new VM (Restore scope Entire instance, project, zone, name, machine type) or a new disk
(`TestBackupDRComputeRestoresThroughThePages`). They offer AlloyDB and Filestore too while those
are served (drawn disabled with the reason otherwise): Schedule backup lists the project's clusters
under Clusters and its instances under Instances; a cluster's page shows its UID and recovery
windows, and restores a backup, or the cluster at a point in time, into a new cluster (project,
region, cluster ID, network); an instance's page restores a backup into a new instance (location,
ID, service tier, capacity, file share, network), pre-filled from the source
(`TestBackupDRAlloyDBRestoresThroughThePages`, `TestConsoleBackupDRFilestore`).
