package sqladmin

// Statements run as a user on a SQL Server instance (#1916): Cloud SQL
// Studio's runs and instances.executeSql (the Data API), signed in to the
// database with SQL authentication as the user Studio's sign-in names,
// never as sa.
//
// Google's rules for SQL Server
// (https://docs.cloud.google.com/sql/docs/sqlserver/manage-data-using-studio,
// read 2026-12-01): sign-in is built-in database authentication only
// ("Cloud SQL Studio doesn't support Active Directory authentication");
// every run is a new session; "The GO command isn't supported" (the server
// refuses it as T-SQL, since GO is sqlcmd's batch separator and not a
// statement); PRINT output and informational messages aren't displayed;
// binary columns can't be displayed; "the first encountered error is
// returned", earlier statements having run; and at most 5 executeSql
// requests run at once on an instance with less than 10 GB of memory, 10
// on one with at least 10 GB.
//
// The statements are one T-SQL batch, as SQL Server runs a batch: each
// result set is a result, each statement that returns no rows a result
// whose message is SQL Server's "(N rows affected)".

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/golang-sql/sqlexp"
	mssql "github.com/microsoft/go-mssqldb"
)

// msLoginFailed is SQL Server's "Login failed for user" (error 18456).
const msLoginFailed = 18456

// RunSQL runs stmt, one T-SQL batch, in database as user, returning each
// statement's result until one fails, and that error.
func (m *SQLServer) RunSQL(ctx context.Context, user, password, database, stmt string, rowLimit int64) ([]sqlResult, error) {
	c, err := m.connector(user, password, database)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(c)
	defer db.Close()
	db.SetMaxOpenConns(1)
	msgs := &sqlexp.ReturnMessage{}
	rows, err := db.QueryContext(ctx, stmt, msgs)
	if err != nil {
		var me mssql.Error
		if asMSSQL(err, &me) && me.Number == msLoginFailed {
			return nil, authError{err}
		}
		return nil, err
	}
	defer rows.Close()
	var out []sqlResult
	// read is whether the current result set's rows were read, so its
	// row count is not a statement of its own.
	read := false
	for {
		switch msg := msgs.Message(ctx).(type) {
		case sqlexp.MsgNext:
			res, err := msReadResult(rows, rowLimit)
			if err != nil {
				return out, err
			}
			out, read = append(out, res), true
		case sqlexp.MsgRowsAffected:
			if !read {
				out = append(out, sqlResult{Message: fmt.Sprintf("(%d %s affected)", msg.Count, plural(msg.Count, "row", "rows"))})
			}
		case sqlexp.MsgError:
			return out, msg.Error
		case sqlexp.MsgNotice:
			// PRINT and informational messages are not shown.
		case sqlexp.MsgNextResultSet:
			read = false
			if !rows.NextResultSet() {
				if err := rows.Err(); err != nil {
					return out, err
				}
				return out, ctx.Err()
			}
		}
	}
}

func plural(n int64, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// msReadResult reads the current result set.
func msReadResult(rows *sql.Rows, rowLimit int64) (sqlResult, error) {
	var res sqlResult
	cts, err := rows.ColumnTypes()
	if err != nil {
		return res, err
	}
	types := make([]string, len(cts))
	for i, ct := range cts {
		types[i] = ct.DatabaseTypeName()
		res.Columns = append(res.Columns, map[string]any{"name": ct.Name(), "type": types[i]})
	}
	for rows.Next() {
		vals := make([]any, len(cts))
		ptrs := make([]any, len(cts))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return res, err
		}
		if rowLimit > 0 && int64(len(res.Rows)) >= rowLimit {
			res.More = true
			continue
		}
		row := make([]*string, len(vals))
		for i, v := range vals {
			row[i] = msText(v, types[i])
		}
		res.Rows = append(res.Rows, row)
	}
	return res, rows.Err()
}

// msBinaryTypes are the binary types, whose values Studio does not show.
var msBinaryTypes = map[string]bool{"BINARY": true, "VARBINARY": true, "IMAGE": true, "TIMESTAMP": true}

// IsSQLServerBinaryType is whether a SQL Server column of type typ holds
// binary data.
func IsSQLServerBinaryType(typ string) bool { return msBinaryTypes[strings.ToUpper(typ)] }

// msText is a SQL Server value as text, as SQL Server converts it to
// NVARCHAR (style 1 for binary, 0x and its hex digits; 121 for times):
// nil is NULL.
func msText(v any, typ string) *string {
	var s string
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		s = x
	case []byte:
		switch {
		case typ == "UNIQUEIDENTIFIER" && len(x) == 16:
			var u mssql.UniqueIdentifier
			if err := u.Scan(x); err == nil {
				s = u.String()
				break
			}
			s = fmt.Sprintf("0x%X", x)
		case IsSQLServerBinaryType(typ):
			s = fmt.Sprintf("0x%X", x)
		default: // DECIMAL, MONEY: the number's digits
			s = string(x)
		}
	case bool:
		s = "0"
		if x {
			s = "1"
		}
	case int64:
		s = strconv.FormatInt(x, 10)
	case float64:
		bits := 64
		if typ == "REAL" {
			bits = 32
		}
		s = strconv.FormatFloat(x, 'g', -1, bits)
	case time.Time:
		s = msTime(x, typ)
	default:
		s = fmt.Sprint(x)
	}
	return &s
}

// msTime is a date or time value as CONVERT(NVARCHAR, v, 121) writes it.
func msTime(t time.Time, typ string) string {
	switch typ {
	case "DATE":
		return t.Format("2006-01-02")
	case "TIME":
		return t.Format("15:04:05.0000000")
	case "SMALLDATETIME":
		return t.Format("2006-01-02 15:04:05")
	case "DATETIME":
		return t.Format("2006-01-02 15:04:05.000")
	case "DATETIMEOFFSET":
		return t.Format("2006-01-02 15:04:05.0000000 -07:00")
	}
	return t.Format("2006-01-02 15:04:05.0000000")
}

// studioSQLServerLimit is how many Studio and executeSql requests run at
// once on a SQL Server instance of tier: 5 below 10 GB of memory, 10 at
// 10 GB or more.
func studioSQLServerLimit(tier string) int {
	if _, ram := TierShape(tier); ram >= 10<<30 {
		return 10
	}
	return 5
}

// errStudioSQLServerIAM is the refusal of an IAM sign-in to a SQL Server
// instance's Studio. UNVERIFIED (re-read 2026-12-01): the wording (Google's console offers no
// IAM sign-in for SQL Server, so it has no such error).
var errStudioSQLServerIAM = errors.New("Cloud SQL Studio for SQL Server signs in with built-in database authentication only: " +
	"Cloud SQL Studio doesn't support Active Directory authentication")

// errExecuteSQLServerIAM refuses executeSql's autoIamAuthn on a SQL Server
// instance, which has no IAM database authentication. UNVERIFIED (re-read 2026-12-01): Google's
// wording.
func errExecuteSQLServerIAM() error {
	return Errorf(http.StatusBadRequest, "Invalid request: autoIamAuthn is not supported for SQL Server instances: "+
		"give user and passwordSecretVersion.")
}
