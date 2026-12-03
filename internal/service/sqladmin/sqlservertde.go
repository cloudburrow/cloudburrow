package sqladmin

// SQL Server's striped BAK files, encrypted BAK imports and TDE
// certificates (#1916), in SQL Server's own statements.
//
// Striped BAK files (docs.cloud.google.com/sql/docs/sqlserver/import-export/import-export-bak,
// read 2026-12-01): a striped export writes the backup "to an empty folder
// in Cloud Storage instead of generating a single file", one BACKUP
// DATABASE across stripeCount files (at most 64; "An optimal number of
// stripes is set automatically" when none is given); a striped import
// restores the stripe set in the folder its uri names, which holds no
// other files.
//
// TDE certificates (docs.cloud.google.com/sql/docs/sqlserver/use-tde, read
// 2026-12-01): an import of fileType TDE creates the certificate in master
// from tdeImportOptions' certificate and private key files, named
// gcloud_tde_user_<name>_<GUID>, at most ten of them, never on a replica
// ("You can't directly import external TDE certificates to replica
// instances"), as an UPDATE operation; an export of fileType TDE writes a
// certificate, named in full, and its private key, encrypted by the
// password given, to the files tdeExportOptions names. Each server has
// msdb.dbo.gcloudsql_drop_tde_user_certificate, which drops an imported
// certificate that no database uses ("You can't delete a certificate
// managed by Cloud SQL. You can't delete a certificate while it is in
// use.").
//
// Encrypted BAK imports (bakImportOptions.encryptionOptions: certPath,
// pvkPath, pvkPassword, keepEncrypted): the backup's certificate is created
// in master before RESTORE reads the file; "If the certificate isn't on
// the instance, then use the --keep-encrypted flag ... Without the flag,
// the imported backup will be decrypted, and the TDE certificate won't be
// saved on the server" (use-tde): without keepEncrypted the restored
// database's encryption is turned off and its key dropped, then the
// certificate; with it, the certificate is kept as an imported one.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// msMaxStripes is Google's: "The maximum number of stripes currently
// supported by Cloud SQL for SQL Server is 64."
const msMaxStripes = 64

// msOptimalStripes is a striped export's stripe count when none is given:
// one per vCPU of the instance's tier, from 2 to 64. UNVERIFIED (re-read 2026-12-01): Google
// says only that "An optimal number of stripes is set automatically".
func msOptimalStripes(tier string) int {
	cores, _ := TierShape(tier)
	n := int(cores)
	if n < 2 {
		n = 2
	}
	if n > msMaxStripes {
		n = msMaxStripes
	}
	return n
}

// msDisks is a backup's DISK clause: path, then each other stripe.
func msDisks(path string, stripes []string) string {
	parts := []string{"DISK = " + msString(path)}
	for _, p := range stripes {
		parts = append(parts, "DISK = "+msString(p))
	}
	return strings.Join(parts, ", ")
}

// msStripeName is the name of stripe i (from 1) of n of db's export in
// the folder. UNVERIFIED (re-read 2026-12-01): Google does not document the names.
func msStripeName(folder, db string, i, n int) string {
	return fmt.Sprintf("%s/%s_stripe_%02d_of_%02d.bak", strings.TrimSuffix(folder, "/"), msFileChars.ReplaceAllString(db, "_"), i, n)
}

// exportStriped writes db's backup across n stripes into folder, which
// must be empty.
func (s *Server) exportStriped(ctx context.Context, m msServer, server string, files ServerFiles, db, bucket, folder string, n int, bo BAKBackup) error {
	prefix := strings.TrimSuffix(folder, "/") + "/"
	if names, err := s.transfers.obj.List(ctx, bucket, prefix); err == nil {
		for _, name := range names {
			if strings.HasPrefix(name, prefix) && name != prefix {
				// "you export to an empty folder in Cloud Storage". UNVERIFIED (re-read 2026-12-01):
				// how Google fails an export to a folder that is not empty.
				return Errorf(http.StatusConflict, "gs://%s/%s is not empty: a striped export is written to an empty folder.", bucket, prefix)
			}
		}
	}
	paths := make([]string, n)
	for i := range paths {
		paths[i] = msScratchFile("export-stripe", i)
	}
	defer func() {
		for _, p := range paths {
			_ = files.RemoveServerFile(context.Background(), server, p)
		}
	}()
	bo.Stripes = paths[1:]
	if err := m.BackupDatabase(ctx, db, paths[0], bo); err != nil {
		return err
	}
	for i, p := range paths {
		var buf strings.Builder
		if err := files.ReadServerFile(ctx, server, p, &buf); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return errCancelled
		}
		if err := s.transfers.obj.Create(ctx, bucket, msStripeName(folder, db, i+1, n), []byte(buf.String())); err != nil {
			return err
		}
	}
	return nil
}

// stripesIn writes each file of the stripe set in folder into the
// server, answering their paths there in the files' order.
func (s *Server) stripesIn(ctx context.Context, files ServerFiles, server, bucket, folder, uri string) ([]string, error) {
	prefix := strings.TrimSuffix(folder, "/") + "/"
	names, err := s.transfers.obj.List(ctx, bucket, prefix)
	if err != nil {
		return nil, err
	}
	var set []string
	for _, n := range names {
		if strings.HasPrefix(n, prefix) && n != prefix {
			set = append(set, n)
		}
	}
	sort.Strings(set)
	if len(set) == 0 {
		return nil, Errorf(http.StatusBadRequest, "%s holds no stripe set: a striped import's uri is the folder its files are in.", uri)
	}
	if len(set) > msMaxStripes {
		return nil, Errorf(http.StatusBadRequest, "%s holds %d files: a stripe set has at most %d.", uri, len(set), msMaxStripes)
	}
	var paths []string
	for i, n := range set {
		data, err := s.transfers.obj.Read(ctx, bucket, n)
		if err != nil {
			return paths, err
		}
		p := msScratchFile("import-stripe", i)
		paths = append(paths, p)
		if err := files.WriteServerFile(ctx, server, p, strings.NewReader(string(data))); err != nil {
			return paths, err
		}
	}
	return paths, nil
}

// bakEncryption is bakImportOptions.encryptionOptions.
type bakEncryption struct {
	CertPath      string `json:"certPath"`
	PvkPath       string `json:"pvkPath"`
	PvkPassword   string `json:"pvkPassword"`
	KeepEncrypted bool   `json:"keepEncrypted"`
}

func bakEncryptionOf(o *bakImportJSON) (*bakEncryption, error) {
	if o == nil || len(o.EncryptionOptions) == 0 || string(o.EncryptionOptions) == "null" {
		return nil, nil
	}
	var enc bakEncryption
	if err := json.Unmarshal(o.EncryptionOptions, &enc); err != nil {
		return nil, Errorf(http.StatusBadRequest, "Invalid request: bakImportOptions.encryptionOptions: %v.", err)
	}
	if enc.CertPath == "" || enc.PvkPath == "" || enc.PvkPassword == "" {
		return nil, Errorf(http.StatusBadRequest, "Invalid request: bakImportOptions.encryptionOptions needs certPath, pvkPath and pvkPassword.")
	}
	for _, u := range []string{enc.CertPath, enc.PvkPath} {
		if _, _, err := parseGCSURI(u); err != nil {
			return nil, err
		}
	}
	return &enc, nil
}

// msUserCertPrefix is an imported TDE certificate's name's start.
const msUserCertPrefix = "gcloud_tde_user_"

// msMaxUserCerts is Google's: "You can import up to ten user TDE
// certificates."
const msMaxUserCerts = 10

var msCertNameRE = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)

// msUserCertName is an imported certificate's name in SQL Server:
// gcloud_tde_user_<name>_<GUID> (use-tde). UNVERIFIED (re-read 2026-12-01): the GUID's form.
func msUserCertName(name string) string {
	return msUserCertPrefix + name + "_" + strings.ReplaceAll(uuid.NewString(), "-", "")
}

// userCertCount is how many imported certificates the server has.
func userCertCount(ctx context.Context, m msServer) (int, error) {
	certs, err := m.Certificates(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, c := range certs {
		if strings.HasPrefix(c, msUserCertPrefix) {
			n++
		}
	}
	return n, nil
}

// certFilesIn writes a certificate's and its private key's files from
// Cloud Storage into the server, answering their paths and their removal.
func (s *Server) certFilesIn(ctx context.Context, files ServerFiles, server, certURI, keyURI string) (string, string, func(), error) {
	stamp := time.Now().UnixNano()
	cer, pvk := fmt.Sprintf("%s/cert-%d.cer", msScratch, stamp), fmt.Sprintf("%s/cert-%d.pvk", msScratch, stamp)
	done := func() {
		_ = files.RemoveServerFile(context.Background(), server, cer)
		_ = files.RemoveServerFile(context.Background(), server, pvk)
	}
	for _, f := range []struct{ uri, to string }{{certURI, cer}, {keyURI, pvk}} {
		bucket, object, err := parseGCSURI(f.uri)
		if err != nil {
			return "", "", done, err
		}
		data, err := s.transfers.obj.Read(ctx, bucket, object)
		if err != nil {
			return "", "", done, err
		}
		if err := files.WriteServerFile(ctx, server, f.to, strings.NewReader(string(data))); err != nil {
			return "", "", done, err
		}
	}
	return cer, pvk, done, nil
}

// importBAKCertificate creates an encrypted BAK file's certificate in
// master, answering what undoes it once the import is done: the files'
// removal, and, without keepEncrypted, the certificate's.
func (s *Server) importBAKCertificate(ctx context.Context, m msServer, server string, files ServerFiles, enc *bakEncryption) (func(), error) {
	cer, pvk, removeFiles, err := s.certFilesIn(ctx, files, server, enc.CertPath, enc.PvkPath)
	if err != nil {
		removeFiles()
		return nil, err
	}
	defer removeFiles()
	name := "cloudburrow_bak_import_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if enc.KeepEncrypted {
		// Kept, it is one of the user's imported certificates. UNVERIFIED (re-read 2026-12-01):
		// Google does not say how a kept certificate is named; here after
		// its file.
		n, err := userCertCount(ctx, m)
		if err != nil {
			return nil, err
		}
		if n >= msMaxUserCerts {
			return nil, Errorf(http.StatusBadRequest, "You can import up to ten user TDE certificates: drop one with "+
				"msdb.dbo.gcloudsql_drop_tde_user_certificate first.")
		}
		base := strings.TrimSuffix(path.Base(enc.CertPath), path.Ext(enc.CertPath))
		name = msUserCertName(msFileChars.ReplaceAllString(base, "_"))
	}
	if err := m.ImportCertificate(ctx, name, cer, pvk, enc.PvkPassword); err != nil {
		return nil, err
	}
	if enc.KeepEncrypted {
		return func() {}, nil
	}
	return func() { _ = m.DropCertificate(context.Background(), name) }, nil
}

// tdeOptionsJSON is tdeImportOptions and tdeExportOptions.
type tdeOptionsJSON struct {
	Name               string `json:"name"`
	CertificatePath    string `json:"certificatePath"`
	PrivateKeyPath     string `json:"privateKeyPath"`
	PrivateKeyPassword string `json:"privateKeyPassword"`
}

func (o *tdeOptionsJSON) check(key string) error {
	if o == nil {
		return Errorf(http.StatusBadRequest, "Invalid request: a TDE file's %s is required.", key)
	}
	for _, f := range []struct{ field, v string }{{"name", o.Name}, {"certificatePath", o.CertificatePath},
		{"privateKeyPath", o.PrivateKeyPath}, {"privateKeyPassword", o.PrivateKeyPassword}} {
		if strings.TrimSpace(f.v) == "" {
			return Errorf(http.StatusBadRequest, "Invalid request: %s.%s is required.", key, f.field)
		}
	}
	for _, u := range []string{o.CertificatePath, o.PrivateKeyPath} {
		if _, _, err := parseGCSURI(u); err != nil {
			return err
		}
	}
	return nil
}

// secretFree is ctxJSON without the passwords it carries, which an
// operation never answers.
func secretFree(ctxJSON map[string]any) map[string]any {
	for _, k := range []string{"tdeImportOptions", "tdeExportOptions"} {
		if o, ok := ctxJSON[k].(map[string]any); ok {
			delete(o, "privateKeyPassword")
		}
	}
	if o, ok := ctxJSON["bakImportOptions"].(map[string]any); ok {
		if enc, ok := o["encryptionOptions"].(map[string]any); ok {
			delete(enc, "pvkPassword")
		}
	}
	return ctxJSON
}

// importTDE is instances.import of fileType TDE.
func (s *Server) importTDE(base, project string, e Engine, raw []byte, o *tdeOptionsJSON) (any, error) {
	if err := o.check("tdeImportOptions"); err != nil {
		return nil, err
	}
	if !msCertNameRE.MatchString(o.Name) {
		// UNVERIFIED (re-read 2026-12-01): Google documents no rule for the name; here what
		// keeps gcloud_tde_user_<name>_<GUID> a SQL Server identifier.
		return nil, Errorf(http.StatusBadRequest, "Invalid request: tdeImportOptions.name %q: use up to 64 letters, digits and underscores.", o.Name)
	}
	m, server, files, spec, err := s.msOf(e.Instance())
	if err != nil {
		return nil, err
	}
	if spec.MasterInstanceName != "" {
		// "You can't directly import external TDE certificates to replica
		// instances." UNVERIFIED (re-read 2026-12-01): the wording of the refusal.
		return nil, Errorf(http.StatusBadRequest, "Invalid request: %s is a read replica: you can't directly import external TDE "+
			"certificates to replica instances.", e.Instance())
	}
	if err := s.busy(e.Instance()); err != nil {
		return nil, err
	}
	ctxJSON := secretFree(transferContextJSON(raw, "importContext", "sql#importContext", "TDE"))
	// The import is an UPDATE operation (use-tde's response).
	return s.transfer(base, project, e, "UPDATE", "importContext", ctxJSON, func(ctx context.Context) error {
		n, err := userCertCount(ctx, m)
		if err != nil {
			return err
		}
		if n >= msMaxUserCerts {
			return Errorf(http.StatusBadRequest, "You can import up to ten user TDE certificates: drop one with "+
				"msdb.dbo.gcloudsql_drop_tde_user_certificate first.")
		}
		cer, pvk, done, err := s.certFilesIn(ctx, files, server, o.CertificatePath, o.PrivateKeyPath)
		defer done()
		if err != nil {
			return err
		}
		return m.ImportCertificate(ctx, msUserCertName(o.Name), cer, pvk, o.PrivateKeyPassword)
	}), nil
}

// exportTDE is instances.export of fileType TDE: "You must specify the
// full TDE certificate name---including the prefix and the suffix---to
// export" (use-tde). UNVERIFIED (re-read 2026-12-01): the operation's type, here EXPORT.
func (s *Server) exportTDE(base, project string, e Engine, raw []byte, o *tdeOptionsJSON) (any, error) {
	if err := o.check("tdeExportOptions"); err != nil {
		return nil, err
	}
	m, server, files, _, err := s.msOf(e.Instance())
	if err != nil {
		return nil, err
	}
	if err := s.busy(e.Instance()); err != nil {
		return nil, err
	}
	ctxJSON := secretFree(transferContextJSON(raw, "exportContext", "sql#exportContext", "TDE"))
	return s.transfer(base, project, e, "EXPORT", "exportContext", ctxJSON, func(ctx context.Context) error {
		certs, err := m.Certificates(ctx)
		if err != nil {
			return err
		}
		found := false
		for _, c := range certs {
			found = found || c == o.Name
		}
		if !found {
			return Errorf(http.StatusNotFound, "The certificate %s does not exist on instance %s: give its full name, as "+
				"SELECT name FROM sys.certificates lists it.", o.Name, e.Instance())
		}
		type dest struct{ bucket, object, from string }
		stamp := time.Now().UnixNano()
		cer, pvk := fmt.Sprintf("%s/export-%d.cer", msScratch, stamp), fmt.Sprintf("%s/export-%d.pvk", msScratch, stamp)
		defer files.RemoveServerFile(context.Background(), server, cer)
		defer files.RemoveServerFile(context.Background(), server, pvk)
		var out []dest
		for _, f := range []struct{ uri, from string }{{o.CertificatePath, cer}, {o.PrivateKeyPath, pvk}} {
			bucket, object, _ := parseGCSURI(f.uri)
			if names, err := s.transfers.obj.List(ctx, bucket, object); err == nil {
				for _, n := range names {
					if n == object {
						return Errorf(http.StatusConflict, "gs://%s/%s already exists.", bucket, object)
					}
				}
			}
			out = append(out, dest{bucket, object, f.from})
		}
		if err := m.BackupCertificate(ctx, o.Name, cer, pvk, o.PrivateKeyPassword); err != nil {
			return err
		}
		for _, d := range out {
			var buf strings.Builder
			if err := files.ReadServerFile(ctx, server, d.from, &buf); err != nil {
				return err
			}
			if err := s.transfers.obj.Create(ctx, d.bucket, d.object, []byte(buf.String())); err != nil {
				return err
			}
		}
		return nil
	}), nil
}

// --- The statements, on a real server.

// ImportCertificateStatements create a certificate in master from its
// files, the database master key that protects its private key first.
func ImportCertificateStatements(name, cer, pvk, password string) []string {
	return []string{
		"IF NOT EXISTS (SELECT 1 FROM master.sys.symmetric_keys WHERE name = N'##MS_DatabaseMasterKey##') " +
			"CREATE MASTER KEY ENCRYPTION BY PASSWORD = " + msString(NewSAPassword()),
		"CREATE CERTIFICATE " + msIdent(name) + " FROM FILE = " + msString(cer) +
			" WITH PRIVATE KEY (FILE = " + msString(pvk) + ", DECRYPTION BY PASSWORD = " + msString(password) + ")",
	}
}

// BackupCertificateStatement writes a certificate and its private key,
// encrypted by password, to files.
func BackupCertificateStatement(name, cer, pvk, password string) string {
	return "BACKUP CERTIFICATE " + msIdent(name) + " TO FILE = " + msString(cer) +
		" WITH PRIVATE KEY (FILE = " + msString(pvk) + ", ENCRYPTION BY PASSWORD = " + msString(password) + ")"
}

func (m *SQLServer) ImportCertificate(ctx context.Context, name, cer, pvk, password string) error {
	return m.longExec(ctx, ImportCertificateStatements(name, cer, pvk, password)...)
}

func (m *SQLServer) BackupCertificate(ctx context.Context, name, cer, pvk, password string) error {
	return m.longExec(ctx, BackupCertificateStatement(name, cer, pvk, password))
}

func (m *SQLServer) DropCertificate(ctx context.Context, name string) error {
	return m.longExec(ctx, "DROP CERTIFICATE "+msIdent(name))
}

// Certificates are master's certificates but SQL Server's own (##...##).
func (m *SQLServer) Certificates(ctx context.Context) ([]string, error) {
	rows, err := m.queryColumns(ctx, "SELECT name FROM master.sys.certificates WHERE name NOT LIKE N'##%' ORDER BY name", "name")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range rows {
		out = append(out, r[0])
	}
	return out, nil
}

// DecryptDatabase turns off db's Transparent Data Encryption, if it has
// it, waits for the scan to finish (encryption_state 1, unencrypted), and
// drops its database encryption key, so that no database uses the
// certificate.
func (m *SQLServer) DecryptDatabase(ctx context.Context, db string) error {
	state := func() (string, error) {
		rows, err := m.queryColumns(ctx, "SELECT CAST(encryption_state AS int) AS s FROM sys.dm_database_encryption_keys "+
			"WHERE database_id = DB_ID("+msString(db)+")", "s")
		if err != nil || len(rows) == 0 {
			return "", err
		}
		return rows[0][0], nil
	}
	st, err := state()
	if err != nil || st == "" {
		return err
	}
	if st != "1" {
		if err := m.longExec(ctx, "ALTER DATABASE "+msIdent(db)+" SET ENCRYPTION OFF"); err != nil {
			return err
		}
		for st != "1" {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
			if st, err = state(); err != nil {
				return err
			}
			if st == "" {
				return nil
			}
		}
	}
	c, err := m.connector("sa", m.SAPassword, db)
	if err != nil {
		return err
	}
	conn := sql.OpenDB(c)
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "DROP DATABASE ENCRYPTION KEY"); err != nil {
		return msError(err)
	}
	return nil
}

// msTDEProcStatements install msdb.dbo.gcloudsql_drop_tde_user_certificate
// (use-tde), which the sqlserver user runs: it drops an imported
// certificate no database's encryption key uses. It runs as msdb's owner,
// which reaches master's certificates (msdb is TRUSTWORTHY). UNVERIFIED (re-read 2026-12-01):
// the procedure's parameter name and its errors' wording, which Google does
// not publish.
func msTDEProcStatements() []string {
	proc := `CREATE OR ALTER PROCEDURE dbo.gcloudsql_drop_tde_user_certificate @certificate_name sysname
WITH EXECUTE AS OWNER
AS
BEGIN
	SET NOCOUNT ON;
	IF @certificate_name NOT LIKE N'gcloud\_tde\_user\_%' ESCAPE N'\'
		THROW 50000, N'You can''t delete a certificate managed by Cloud SQL: only imported TDE certificates (gcloud_tde_user_...) are dropped.', 1;
	IF NOT EXISTS (SELECT 1 FROM master.sys.certificates WHERE name = @certificate_name)
		THROW 50000, N'No such TDE certificate: give its full name, as SELECT name FROM sys.certificates lists it.', 1;
	IF EXISTS (SELECT 1 FROM sys.dm_database_encryption_keys k JOIN master.sys.certificates c ON c.thumbprint = k.encryptor_thumbprint
		WHERE c.name = @certificate_name)
		THROW 50000, N'You can''t delete a certificate while it is in use.', 1;
	DECLARE @sql nvarchar(400) = N'DROP CERTIFICATE ' + QUOTENAME(@certificate_name);
	EXEC master.sys.sp_executesql @sql;
END`
	return []string{
		"EXEC msdb.sys.sp_executesql " + msString(proc),
		"IF NOT EXISTS (SELECT 1 FROM msdb.sys.database_principals WHERE name = N'sqlserver') AND " +
			"EXISTS (SELECT 1 FROM sys.server_principals WHERE name = N'sqlserver') " +
			"EXEC msdb.sys.sp_executesql N'CREATE USER [sqlserver] FOR LOGIN [sqlserver]'",
		"IF EXISTS (SELECT 1 FROM msdb.sys.database_principals WHERE name = N'sqlserver') " +
			"EXEC msdb.sys.sp_executesql N'GRANT EXECUTE ON dbo.gcloudsql_drop_tde_user_certificate TO [sqlserver]'",
	}
}

// msCDCProcStatements install msdb.dbo.gcloudsql_cdc_enable_db and
// gcloudsql_cdc_disable_db, which the sqlserver user runs to turn change
// data capture on and off in a database (Google's "Enable change data
// capture" for Cloud SQL sources, read 2026-12-02: EXEC
// msdb.dbo.gcloudsql_cdc_enable_db 'DATABASE_NAME'). They run as msdb's
// owner, as msTDEProcStatements' procedure does. UNVERIFIED (re-read 2026-12-02):
// the parameter's name and the errors' wording, which Google does not
// publish (#2257 round 7).
func msCDCProcStatements() []string {
	var out []string
	for _, p := range []struct{ name, proc string }{
		{"gcloudsql_cdc_enable_db", "sp_cdc_enable_db"},
		{"gcloudsql_cdc_disable_db", "sp_cdc_disable_db"},
	} {
		proc := `CREATE OR ALTER PROCEDURE dbo.` + p.name + ` @db_name sysname
WITH EXECUTE AS OWNER
AS
BEGIN
	SET NOCOUNT ON;
	IF DB_ID(@db_name) IS NULL OR DB_ID(@db_name) <= 4
		THROW 50000, N'Change data capture is enabled only in a user database: give its name.', 1;
	DECLARE @proc nvarchar(300) = QUOTENAME(@db_name) + N'.sys.` + p.proc + `';
	EXEC @proc;
END`
		out = append(out, "EXEC msdb.sys.sp_executesql "+msString(proc),
			"IF EXISTS (SELECT 1 FROM msdb.sys.database_principals WHERE name = N'sqlserver') "+
				"EXEC msdb.sys.sp_executesql N'GRANT EXECUTE ON dbo."+p.name+" TO [sqlserver]'")
	}
	return out
}
