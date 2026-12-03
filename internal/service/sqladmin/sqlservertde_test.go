package sqladmin

import (
	"strings"
	"testing"

	sqladminapi "google.golang.org/api/sqladmin/v1"
)

// stripeObjects are the objects in folder of bucket b.
func stripeObjects(objs *fakeObjects, folder string) []string {
	objs.mu.Lock()
	defer objs.mu.Unlock()
	var out []string
	for k := range objs.objs {
		if strings.HasPrefix(k, "b/"+folder+"/") {
			out = append(out, k)
		}
	}
	return out
}

// Striped BAK files (#1916): a striped export writes one backup across
// stripeCount files in an empty folder, by default one per vCPU of the
// tier (at least 2), at most 64; a striped import restores the whole
// stripe set the folder holds, and a set with a file missing is refused
// by the server; no file is left in the server.
func TestSQLServerStripedBAK(t *testing.T) {
	_, svc, prov, objs := msBackupServer(t)
	msCreate(t, svc, msInstance("ms", "SQLSERVER_2022_STANDARD"), true)
	ms := prov.engine("ms")
	ms.set("app", "rows")
	export := func(uri string, o *sqladminapi.ExportContextBakExportOptions) string {
		op, err := svc.Instances.Export("proj", "ms", &sqladminapi.InstancesExportRequest{ExportContext: &sqladminapi.ExportContext{
			Uri: uri, FileType: "BAK", Databases: []string{"app"}, BakExportOptions: o}}).Do()
		return opErr(t, svc, op, err)
	}
	imp := func(uri, db string, o *sqladminapi.ImportContextBakImportOptions) string {
		op, err := svc.Instances.Import("proj", "ms", &sqladminapi.InstancesImportRequest{ImportContext: &sqladminapi.ImportContext{
			Uri: uri, FileType: "BAK", Database: db, BakImportOptions: o}}).Do()
		return opErr(t, svc, op, err)
	}

	// db-custom-2-7680: two stripes when none is given.
	if msg := export("gs://b/auto", &sqladminapi.ExportContextBakExportOptions{Striped: true}); msg != "" {
		t.Fatalf("a striped export: %s", msg)
	}
	if got := stripeObjects(objs, "auto"); len(got) != 2 {
		t.Errorf("the default stripe set: %v", got)
	}
	if msg := export("gs://b/four/", &sqladminapi.ExportContextBakExportOptions{StripeCount: 4}); msg != "" {
		t.Fatalf("stripeCount 4: %s", msg)
	}
	if got := stripeObjects(objs, "four"); len(got) != 4 || objs.objs["b/four/app_stripe_01_of_04.bak"] == nil {
		t.Errorf("4 stripes: %v", got)
	}
	if b := ms.backups[len(ms.backups)-1]; len(b.Stripes) != 3 || !b.CopyOnly {
		t.Errorf("the striped backup ran %+v", b)
	}
	if msg := export("gs://b/four", &sqladminapi.ExportContextBakExportOptions{StripeCount: 2}); !strings.Contains(msg, "not empty") {
		t.Errorf("a striped export to a folder that is not empty: %q", msg)
	}

	if msg := imp("gs://b/four", "fromstripes", &sqladminapi.ImportContextBakImportOptions{Striped: true}); msg != "" {
		t.Fatalf("a striped import: %s", msg)
	}
	if v, _ := ms.db("fromstripes"); v != "rows" {
		t.Errorf("the striped import restored %q", v)
	}
	if r := ms.restores[len(ms.restores)-1]; len(r.Stripes) != 3 {
		t.Errorf("the striped restore read %+v", r)
	}
	delete(objs.objs, "b/auto/app_stripe_02_of_02.bak")
	if msg := imp("gs://b/auto", "partial", &sqladminapi.ImportContextBakImportOptions{Striped: true}); !strings.Contains(msg, "media families") {
		t.Errorf("a stripe set with a file missing: %q", msg)
	}
	if msg := imp("gs://b/nothing", "none", &sqladminapi.ImportContextBakImportOptions{Striped: true}); !strings.Contains(msg, "no stripe set") {
		t.Errorf("an empty folder: %q", msg)
	}
	if left := prov.leftFiles("ms"); len(left) != 0 {
		t.Errorf("files left in the server: %v", left)
	}
}

// TDE certificates (#1916): an import of fileType TDE is an UPDATE
// operation that creates gcloud_tde_user_<name>_<GUID> in master from the
// certificate and private key files, never answering the password, at
// most ten of them, never on a replica; an export writes a certificate,
// named in full, and its private key to the files given.
func TestSQLServerTDECertificates(t *testing.T) {
	_, svc, prov, objs := msBackupServer(t)
	msCreate(t, svc, msInstance("ms", "SQLSERVER_2022_ENTERPRISE"), true)
	ms := prov.engine("ms")
	objs.objs["b/my.cer"], objs.objs["b/my.pvk"] = []byte("CER|thumb1"), []byte("PVK|Key!pw")
	tde := func(instance string, o *sqladminapi.ImportContextTdeImportOptions) (*sqladminapi.Operation, error) {
		return svc.Instances.Import("proj", instance, &sqladminapi.InstancesImportRequest{ImportContext: &sqladminapi.ImportContext{
			FileType: "TDE", Uri: "gs://b/my.cer", TdeImportOptions: o}}).Do()
	}
	good := &sqladminapi.ImportContextTdeImportOptions{Name: "mycert", CertificatePath: "gs://b/my.cer",
		PrivateKeyPath: "gs://b/my.pvk", PrivateKeyPassword: "Key!pw"}
	op, err := tde("ms", good)
	if err != nil {
		t.Fatal(err)
	}
	if op.OperationType != "UPDATE" {
		t.Errorf("a TDE import is a %s operation", op.OperationType)
	}
	if msg := opErr(t, svc, op, nil); msg != "" {
		t.Fatalf("a TDE import: %s", msg)
	}
	got, err := svc.Operations.Get("proj", op.Name).Do()
	if err != nil || got.ImportContext == nil || got.ImportContext.TdeImportOptions == nil ||
		got.ImportContext.TdeImportOptions.PrivateKeyPassword != "" || got.ImportContext.TdeImportOptions.Name != "mycert" {
		t.Errorf("the operation's importContext: %+v %v", got.ImportContext, err)
	}
	certs, _ := ms.Certificates(t.Context())
	if len(certs) != 1 || !strings.HasPrefix(certs[0], "gcloud_tde_user_mycert_") || len(certs[0]) != len("gcloud_tde_user_mycert_")+32 {
		t.Fatalf("the imported certificate: %v", certs)
	}
	full := certs[0]

	for name, o := range map[string]*sqladminapi.ImportContextTdeImportOptions{
		"none":        nil,
		"no password": {Name: "x", CertificatePath: "gs://b/my.cer", PrivateKeyPath: "gs://b/my.pvk"},
		"bad name":    {Name: "x; DROP", CertificatePath: "gs://b/my.cer", PrivateKeyPath: "gs://b/my.pvk", PrivateKeyPassword: "p"},
		"not gs":      {Name: "x", CertificatePath: "/etc/my.cer", PrivateKeyPath: "gs://b/my.pvk", PrivateKeyPassword: "p"},
	} {
		if _, err := tde("ms", o); code(err) != 400 {
			t.Errorf("a TDE import with %s: %v, want 400", name, err)
		}
	}
	wrong := *good
	wrong.PrivateKeyPassword = "nope"
	if op, err := tde("ms", &wrong); !strings.Contains(opErr(t, svc, op, err), "password") {
		t.Error("a wrong private key password was taken")
	}
	ms.mu.Lock()
	for i := range 9 {
		ms.certs["gcloud_tde_user_n"+string(rune('a'+i))+"_0"] = "t"
	}
	ms.mu.Unlock()
	if op, err := tde("ms", good); !strings.Contains(opErr(t, svc, op, err), "up to ten") {
		t.Error("an eleventh certificate was imported")
	}

	// Export: the full name, to files that do not exist yet.
	export := func(name, cer string) string {
		op, err := svc.Instances.Export("proj", "ms", &sqladminapi.InstancesExportRequest{ExportContext: &sqladminapi.ExportContext{
			FileType: "TDE", Uri: cer, TdeExportOptions: &sqladminapi.ExportContextTdeExportOptions{Name: name,
				CertificatePath: cer, PrivateKeyPath: "gs://b/out.pvk", PrivateKeyPassword: "Out!pw"}}}).Do()
		return opErr(t, svc, op, err)
	}
	if msg := export("mycert", "gs://b/out.cer"); !strings.Contains(msg, "full name") {
		t.Errorf("an export by the short name: %q", msg)
	}
	if msg := export(full, "gs://b/out.cer"); msg != "" {
		t.Fatalf("a TDE export: %s", msg)
	}
	if string(objs.objs["b/out.cer"]) != "CER|thumb1" || string(objs.objs["b/out.pvk"]) != "PVK|Out!pw" {
		t.Errorf("the exported files: %q %q", objs.objs["b/out.cer"], objs.objs["b/out.pvk"])
	}
	if msg := export(full, "gs://b/out.cer"); !strings.Contains(msg, "already exists") {
		t.Errorf("an export over existing files: %q", msg)
	}

	// Not into a replica.
	msCreate(t, svc, msInstance("pri", "SQLSERVER_2022_ENTERPRISE"), true)
	if msg, err := msReplicaInsert(t, svc, "rep", "pri", true, nil, ""); err != nil || msg != "" {
		t.Fatalf("the replica: %s %v", msg, err)
	}
	if _, err := tde("rep", good); code(err) != 400 || !strings.Contains(err.Error(), "replica") {
		t.Errorf("a TDE import into a replica: %v, want 400", err)
	}
	if left := prov.leftFiles("ms"); len(left) != 0 {
		t.Errorf("files left in the server: %v", left)
	}
}

// Encrypted BAK imports (#1916): the backup's certificate is created in
// master from encryptionOptions' files before RESTORE; without
// keepEncrypted the database is decrypted and the certificate dropped,
// with it the certificate stays as an imported one; without the
// certificate the server cannot read the backup.
func TestSQLServerEncryptedBAKImport(t *testing.T) {
	_, svc, prov, objs := msBackupServer(t)
	msCreate(t, svc, msInstance("ms", "SQLSERVER_2022_ENTERPRISE"), true)
	ms := prov.engine("ms")
	objs.objs["b/enc.bak"] = []byte("BAK|1|app|ENC:thumbS:secret\x007")
	objs.objs["b/src.cer"], objs.objs["b/src.pvk"] = []byte("CER|thumbS"), []byte("PVK|Src!pw")
	imp := func(db string, o *sqladminapi.ImportContextBakImportOptions) string {
		op, err := svc.Instances.Import("proj", "ms", &sqladminapi.InstancesImportRequest{ImportContext: &sqladminapi.ImportContext{
			Uri: "gs://b/enc.bak", FileType: "BAK", Database: db, BakImportOptions: o}}).Do()
		return opErr(t, svc, op, err)
	}
	enc := func(keep bool) *sqladminapi.ImportContextBakImportOptions {
		return &sqladminapi.ImportContextBakImportOptions{EncryptionOptions: &sqladminapi.ImportContextBakImportOptionsEncryptionOptions{
			CertPath: "gs://b/src.cer", PvkPath: "gs://b/src.pvk", PvkPassword: "Src!pw", KeepEncrypted: keep}}
	}
	if msg := imp("nocert", nil); !strings.Contains(msg, "Cannot find server certificate") {
		t.Errorf("an encrypted backup with no certificate: %q", msg)
	}
	if msg := imp("plain", enc(false)); msg != "" {
		t.Fatalf("an encrypted import: %s", msg)
	}
	certs, _ := ms.Certificates(t.Context())
	if v, _ := ms.db("plain"); v != "secret" || ms.tde["plain"] != "" || len(certs) != 0 {
		t.Errorf("decrypted: %q, encrypted by %q, certificates %v", v, ms.tde["plain"], certs)
	}
	if msg := imp("kept", enc(true)); msg != "" {
		t.Fatalf("a keepEncrypted import: %s", msg)
	}
	certs, _ = ms.Certificates(t.Context())
	if len(certs) != 1 || !strings.HasPrefix(certs[0], "gcloud_tde_user_src_") || ms.tde["kept"] != certs[0] {
		t.Errorf("kept: certificates %v, the database's %q", certs, ms.tde["kept"])
	}
	bad := enc(false)
	bad.EncryptionOptions.PvkPassword = "nope"
	if msg := imp("badpw", bad); !strings.Contains(msg, "password") {
		t.Errorf("a wrong pvkPassword: %q", msg)
	}
	restoring := enc(false)
	restoring.NoRecovery = true
	if _, err := svc.Instances.Import("proj", "ms", &sqladminapi.InstancesImportRequest{ImportContext: &sqladminapi.ImportContext{
		Uri: "gs://b/enc.bak", FileType: "BAK", Database: "r", BakImportOptions: restoring}}).Do(); code(err) != 400 {
		t.Errorf("a decrypting import left restoring: %v, want 400", err)
	}
	if left := prov.leftFiles("ms"); len(left) != 0 {
		t.Errorf("files left in the server: %v", left)
	}
}

// The statements of striped files and certificates.
func TestSQLServerTDEStatements(t *testing.T) {
	if got := BackupStatement("d", "/a.bak", BAKBackup{CopyOnly: true, Stripes: []string{"/b.bak"}}); got !=
		"BACKUP DATABASE [d] TO DISK = N'/a.bak', DISK = N'/b.bak' WITH COPY_ONLY, FORMAT, INIT, CHECKSUM" {
		t.Errorf("a striped backup: %s", got)
	}
	if got := RestoreStatement("d", "/a.bak", BAKRestore{Kind: "TLOG", Stripes: []string{"/b.bak"}}, nil); !strings.HasPrefix(got,
		"RESTORE LOG [d] FROM DISK = N'/a.bak', DISK = N'/b.bak' WITH ") {
		t.Errorf("a striped restore: %s", got)
	}
	st := ImportCertificateStatements("gcloud_tde_user_c_1", "/c.cer", "/c.pvk", "p'w")
	if len(st) != 2 || !strings.Contains(st[0], "CREATE MASTER KEY ENCRYPTION BY PASSWORD") ||
		st[1] != "CREATE CERTIFICATE [gcloud_tde_user_c_1] FROM FILE = N'/c.cer' WITH PRIVATE KEY (FILE = N'/c.pvk', DECRYPTION BY PASSWORD = N'p''w')" {
		t.Errorf("the import: %q", st)
	}
	if got := BackupCertificateStatement("c", "/c.cer", "/c.pvk", "pw"); got !=
		"BACKUP CERTIFICATE [c] TO FILE = N'/c.cer' WITH PRIVATE KEY (FILE = N'/c.pvk', ENCRYPTION BY PASSWORD = N'pw')" {
		t.Errorf("the export: %s", got)
	}
	stmts, err := SetupStatements("pw", nil)
	if err != nil || !strings.Contains(strings.Join(stmts, "\n"), "gcloudsql_drop_tde_user_certificate") {
		t.Errorf("setup lacks msdb's TDE procedure: %v", err)
	}
}

// TestSQLServerCDCProcedures: setup installs msdb's change data capture
// procedures for the sqlserver user (#2257 round 7).
func TestSQLServerCDCProcedures(t *testing.T) {
	stmts, err := SetupStatements("pw", nil)
	all := strings.Join(stmts, "\n")
	for _, want := range []string{"dbo.gcloudsql_cdc_enable_db", "dbo.gcloudsql_cdc_disable_db", "sys.sp_cdc_enable_db",
		"GRANT EXECUTE ON dbo.gcloudsql_cdc_enable_db TO [sqlserver]", "WITH EXECUTE AS OWNER"} {
		if err != nil || !strings.Contains(all, want) {
			t.Errorf("setup lacks %q: %v", want, err)
		}
	}
}
