package main

// A Database Migration Service heterogeneous migration's SQL Server source
// and PostgreSQL destination script (#2257 round 7): the source is read
// from this process (mssqlsource), through the profile's SSH host when it
// names one; a Cloud SQL for SQL Server source through its instance's
// tunnel.

import (
	"context"
	"database/sql/driver"
	"errors"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"

	mssql "github.com/microsoft/go-mssqldb"
	"golang.org/x/crypto/ssh"

	"github.com/cloudburrow/cloudburrow/internal/dmstunnel"
	"github.com/cloudburrow/cloudburrow/internal/mssqlsource"
	"github.com/cloudburrow/cloudburrow/internal/service/datamigration"
)

var (
	_ datamigration.SQLServerSourceBackend = (*dmsBackend)(nil)
	_ datamigration.TargetExecer           = (*dmsBackend)(nil)
)

type sshDialer struct{ c *ssh.Client }

func (d sshDialer) DialContext(_ context.Context, network, addr string) (net.Conn, error) {
	return d.c.Dial(network, addr)
}

func (b *dmsBackend) OpenSQLServer(ctx context.Context, src datamigration.Source) (datamigration.MSSource, error) {
	var c driver.Connector
	var onClose func()
	if src.CloudSQLInstance != "" {
		if b.sql == nil {
			return nil, &datamigration.ConnError{Msg: "Cloud SQL is not served by this instance"}
		}
		_, inst, _ := strings.Cut(src.CloudSQLInstance, ":")
		conn, err := b.sql.SQLServerConnector(inst, src.User, src.Password, src.Database)
		if err != nil {
			return nil, &datamigration.ConnError{Msg: err.Error()}
		}
		c = conn
	} else {
		q := url.Values{"database": {src.Database}, "dial timeout": {"10"}, "encrypt": {"false"}}
		if src.RequireSSL {
			q.Set("encrypt", "true")
			if src.CACert == "" {
				q.Set("TrustServerCertificate", "true")
			} else {
				f, err := os.CreateTemp("", "dms-mssql-ca-*.pem")
				if err != nil {
					return nil, err
				}
				_, _ = f.WriteString(src.CACert)
				f.Close()
				path := f.Name()
				q.Set("certificate", path)
				onClose = func() { os.Remove(path) }
			}
		}
		u := &url.URL{Scheme: "sqlserver", User: url.UserPassword(src.User, src.Password), Host: net.JoinHostPort(src.Host, strconv.Itoa(src.Port)), RawQuery: q.Encode()}
		conn, err := mssql.NewConnector(u.String())
		if err != nil {
			return nil, err
		}
		if t := src.SSH; t != nil {
			client, err := dmstunnel.Dial(dmstunnel.Config{SSH: net.JoinHostPort(t.Host, strconv.Itoa(t.Port)), User: t.User, Password: t.Password, PrivateKey: t.PrivateKey})
			if err != nil {
				if onClose != nil {
					onClose()
				}
				return nil, &datamigration.ConnError{Msg: "the SSH host " + t.Host + ": " + err.Error()}
			}
			conn.Dialer = sshDialer{client}
			prev := onClose
			onClose = func() {
				client.Close()
				if prev != nil {
					prev()
				}
			}
		}
		c = conn
	}
	s, err := mssqlsource.Open(ctx, c, onClose)
	if err != nil {
		return nil, msConnError(err)
	}
	return s, nil
}

// msConnError is a failed sign-in as the verification reports it: SQL
// Server's 18456 (login failed) and 4060 (cannot open the database) are
// the credentials'.
func msConnError(err error) error {
	var me mssql.Error
	if errors.As(err, &me) && (me.Number == 18456 || me.Number == 4060) {
		return &datamigration.ConnError{Auth: true, Msg: me.Message}
	}
	return &datamigration.ConnError{Msg: err.Error()}
}

// ExecTarget runs script in a destination's database, on psql's input.
func (b *dmsBackend) ExecTarget(ctx context.Context, t datamigration.Target, database, script string) error {
	if t.IAMEmail != "" || t.MySQL() {
		_, err := b.QueryTarget(ctx, t, database, script)
		return err
	}
	run, err := b.exec(ctx, t)
	if err != nil {
		return err
	}
	if database == "" {
		database = "postgres"
	}
	var out strings.Builder
	return run(ctx, strings.NewReader(script), &out, "sh", "-c", `PGPASSWORD= exec psql -U postgres -d "$1" -X -v ON_ERROR_STOP=1 -qAt -f -`, "sh", database)
}
