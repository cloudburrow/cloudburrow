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
	"time"

	"cloud.google.com/go/cloudsqlconn"
	"cloud.google.com/go/cloudsqlconn/mysql/mysql"
	"cloud.google.com/go/cloudsqlconn/postgres/pgxv5"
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
	flag.Parse()
	if *resolve != "" {
		addrs, err := net.LookupHost(*resolve)
		fmt.Printf("RESOLVED=%s=%v err=%v\n", *resolve, addrs, err)
	}
	if err := run(*admin, *instance, *engine, *user, *password, *db, *query); err != nil {
		fmt.Println("FAIL", err)
		os.Exit(1)
	}
	fmt.Println("OK")
}

func run(admin, instance, engine, user, password, db, query string) error {
	opts := []cloudsqlconn.Option{
		cloudsqlconn.WithAdminAPIEndpoint(admin),
		cloudsqlconn.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "cloudburrow", Expiry: time.Now().Add(time.Hour)})),
		cloudsqlconn.WithDefaultDialOptions(cloudsqlconn.WithPSC()),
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
	d, err := sql.Open("cloudsql-psc", dsn)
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
