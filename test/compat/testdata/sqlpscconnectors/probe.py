"""The Cloud SQL Python connector's Private Service Connect probe (#2348).

Runs on a Compute Engine VM and connects to a Cloud SQL instance through
Google's Cloud SQL Python connector with ip_type="psc", as
configure-private-service-connect documents it: the connector reads the
instance's connect settings from the Admin API, resolves its Private Service
Connect DNS name on the VM and dials it at 3307 (pg8000 or PyMySQL). With
--dns, --instance is a domain whose TXT record names the instance (the
connector's DnsResolver). It runs the query and prints each row as
ROW=VALUE, then OK, or FAIL with the error.

It talks only to the Admin API at --admin (CloudBurrow's, in the cluster)
with the access token in --token-file, and to the endpoint the name resolves to.
"""

import argparse
import datetime
import sys
import traceback

from google.cloud.sql.connector import Connector, DefaultResolver, DnsResolver
from google.oauth2.credentials import Credentials


def main() -> int:
    ap = argparse.ArgumentParser()
    for f in ("admin", "token-file", "instance", "engine", "user", "password", "db", "query"):
        ap.add_argument("--" + f, required=True)
    ap.add_argument("--dns", action="store_true")
    a = ap.parse_args()
    with open(a.token_file, encoding="utf-8") as f:
        token = f.read().strip()
    creds = Credentials(
        token=token,
        expiry=datetime.datetime.utcnow() + datetime.timedelta(hours=1),
    )
    try:
        with Connector(
            ip_type="psc",
            credentials=creds,
            sqladmin_api_endpoint=a.admin.rstrip("/"),
            resolver=DnsResolver if a.dns else DefaultResolver,
            refresh_strategy="lazy",
        ) as connector:
            driver = "pymysql" if a.engine == "mysql" else "pg8000"
            conn = connector.connect(
                a.instance, driver, user=a.user, password=a.password, db=a.db
            )
            try:
                cur = conn.cursor()
                cur.execute(a.query)
                for row in cur.fetchall():
                    print("ROW=" + str(row[0]))
            finally:
                conn.close()
    except Exception as e:  # noqa: BLE001
        print("FAIL", repr(e))
        traceback.print_exc(file=sys.stdout)
        return 1
    print("OK")
    return 0


if __name__ == "__main__":
    sys.exit(main())
