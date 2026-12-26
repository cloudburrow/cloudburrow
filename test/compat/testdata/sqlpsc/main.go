// Command sqlpsc runs inside a Compute Engine VM (#2348) and connects to a
// Cloud SQL instance through the official Cloud SQL Go connector
// (cloud.google.com/go/cloudsqlconn) with its Private Service Connect
// option, WithPSC, as an application on a VPC network does: the connector
// reads the instance's connect settings (pscEnabled and its PSC DNS
// names) from the Admin API, resolves the DNS name on the VM (the record
// Cloud SQL's DNS automation made in the network) and dials the PSC
// endpoint at port 3307. Through pgx (PostgreSQL) or the MySQL driver it
// runs the query and prints each row as ROW=VALUE, then OK, or FAIL with
// the error.
//
// With -direct HOST:PORT it connects to that address with the driver
// alone, no connector: the Auth Proxy's local port (--psc), a write
// endpoint's or a read pool node's Private Service Connect name at the
// server's port.
//
// With -dns, -instance is a domain name rather than a connection name:
// the connector's DNS-name mode (WithDNSResolver) looks up its TXT
// record, PROJECT:REGION:INSTANCE, on the VM (a private zone of Cloud DNS
// bound to the network), following CNAMEs, and a Cloud SQL DNS name
// (sql.goog, sql-psc.goog) through the Admin API's connect.resolve
// (#2350, round 4).
//
// It talks only to the Admin API at -admin (CloudBurrow's, in the
// cluster) and the endpoint the name resolves to: never to Google.
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"cloud.google.com/go/cloudsqlconn"
	"cloud.google.com/go/cloudsqlconn/mysql/mysql"
	"cloud.google.com/go/cloudsqlconn/postgres/pgxv5"
	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	"golang.org/x/oauth2"
)

func main() {
	admin := flag.String("admin", "", "the Admin API's base URL")
	instance := flag.String("instance", "", "the instance connection name")
	engine := flag.String("engine", "postgres", "postgres or mysql")
	user := flag.String("user", "", "the database user")
	password := flag.String("password", "", "the user's password")
	db := flag.String("db", "", "the database")
	query := flag.String("query", "", "a query of one text column")
	resolve := flag.String("resolve", "", "a name to resolve first, printed as RESOLVED=NAME=ADDRS")
	tokenFile := flag.String("token-file", "", "a file holding the access token the Admin API calls present")
	direct := flag.String("direct", "", "HOST:PORT to connect to with the driver alone, no connector")
	dns := flag.Bool("dns", false, "-instance is a domain name, resolved by the connector's DNS-name mode")
	flag.Parse()
	if *resolve != "" {
		addrs, err := net.LookupHost(*resolve)
		fmt.Printf("RESOLVED=%s=%v err=%v\n", *resolve, addrs, err)
	}
	var err error
	if *direct != "" {
		err = runDirect(*direct, *engine, *user, *password, *db, *query)
	} else {
		err = run(*admin, *tokenFile, *instance, *engine, *user, *password, *db, *query, *dns)
	}
	if err != nil {
		fmt.Println("FAIL", err)
		os.Exit(1)
	}
	fmt.Println("OK")
}

func run(admin, tokenFile, instance, engine, user, password, db, query string, dns bool) error {
	// The Admin API takes only a token the instance issued (#3413).
	tok, err := os.ReadFile(tokenFile)
	if err != nil {
		return err
	}
	opts := []cloudsqlconn.Option{
		cloudsqlconn.WithAdminAPIEndpoint(admin),
		cloudsqlconn.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: strings.TrimSpace(string(tok)), Expiry: time.Now().Add(time.Hour)})),
		cloudsqlconn.WithDefaultDialOptions(cloudsqlconn.WithPSC()),
		// No built-in metrics export to monitoring.googleapis.com.
		cloudsqlconn.WithBuiltInMetrics(false),
	}
	if dns {
		opts = append(opts, cloudsqlconn.WithDNSResolver())
	}
	var dsn string
	switch engine {
	case "postgres":
		cleanup, err := pgxv5.RegisterDriver("cloudsql-psc", opts...)
		if err != nil {
			return err
		}
		defer func() { _ = cleanup() }()
		dsn = fmt.Sprintf("host=%s user=%s password=%s dbname=%s sslmode=disable", instance, user, password, db)
	case "mysql":
		cleanup, err := mysql.RegisterDriver("cloudsql-psc", opts...)
		if err != nil {
			return err
		}
		defer func() { _ = cleanup() }()
		dsn = fmt.Sprintf("%s:%s@cloudsql-psc(%s)/%s", user, password, instance, db)
	default:
		return fmt.Errorf("unknown engine %q", engine)
	}
	return query1("cloudsql-psc", dsn, query)
}

// runDirect connects to addr with the engine's driver alone.
func runDirect(addr, engine, user, password, db, query string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	switch engine {
	case "postgres":
		return query1("pgx", fmt.Sprintf("host=%s port=%s user=%s password=%s dbname=%s sslmode=disable", host, port, user, password, db), query)
	case "mysql":
		return query1("mysql", fmt.Sprintf("%s:%s@tcp(%s)/%s", user, password, addr, db), query)
	}
	return fmt.Errorf("unknown engine %q", engine)
}

// query1 runs query through driver, retrying while the path comes up, and
// prints each row.
func query1(driver, dsn, query string) error {
	d, err := sql.Open(driver, dsn)
	if err != nil {
		return err
	}
	defer d.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var last error
	for i := 0; i < 20; i++ {
		rows, err := d.QueryContext(ctx, query)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var v string
				if err := rows.Scan(&v); err != nil {
					return err
				}
				fmt.Printf("ROW=%s\n", v)
			}
			return rows.Err()
		}
		last = err
		fmt.Println("RETRY", err)
		time.Sleep(3 * time.Second)
	}
	return last
}
