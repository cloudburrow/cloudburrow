// Probe runs on a Compute Engine VM (#2348) and connects to a Cloud SQL
// instance through Google's Cloud SQL Java connector (the JDBC socket
// factory, postgres-socket-factory or mysql-socket-factory-connector-j-8)
// with ipTypes=PSC, as configure-private-service-connect documents it: the
// connector reads the instance's connect settings from the Admin API,
// resolves its Private Service Connect DNS name on the VM and dials it at
// 3307. With -dns, -instance is a domain whose TXT record names the
// instance (the connector's DNS-name mode), given as the JDBC URL's host
// in place of cloudSqlInstance, as connect-connectors#dns has it. It runs the query and prints
// each row as ROW=VALUE, then OK, or FAIL with the error.
//
// It talks only to the Admin API at -admin (CloudBurrow's, in the cluster)
// with the access token in -token-file, and to the endpoint the name resolves to.
import com.google.auth.oauth2.AccessToken;
import com.google.auth.oauth2.GoogleCredentials;
import com.google.cloud.sql.ConnectorConfig;
import com.google.cloud.sql.ConnectorRegistry;
import java.nio.file.Files;
import java.nio.file.Path;
import java.sql.Connection;
import java.sql.DriverManager;
import java.sql.ResultSet;
import java.sql.Statement;
import java.util.Date;
import java.util.HashMap;
import java.util.Map;
import java.util.Properties;

public class Probe {
  public static void main(String[] args) {
    Map<String, String> a = new HashMap<>();
    for (int i = 0; i < args.length; i++) {
      String k = args[i].replaceFirst("^-+", "");
      if (k.equals("dns")) {
        a.put(k, "true");
      } else {
        a.put(k, args[++i]);
      }
    }
    try {
      run(a);
      System.out.println("OK");
      ConnectorRegistry.shutdown();
      System.exit(0);
    } catch (Throwable e) {
      System.out.println("FAIL " + e);
      for (Throwable c = e.getCause(); c != null; c = c.getCause()) {
        System.out.println("  caused by " + c);
      }
      System.exit(1);
    }
  }

  static void run(Map<String, String> a) throws Exception {
    GoogleCredentials creds =
        GoogleCredentials.create(
            new AccessToken(
                Files.readString(Path.of(a.get("token-file"))).trim(), new Date(System.currentTimeMillis() + 3600_000L)));
    ConnectorRegistry.register(
        "cloudburrow",
        new ConnectorConfig.Builder()
            .withAdminRootUrl(a.get("admin"))
            .withGoogleCredentials(creds)
            .build());
    boolean mysql = "mysql".equals(a.get("engine"));
    Properties p = new Properties();
    p.setProperty("user", a.get("user"));
    p.setProperty("password", a.get("password"));
    boolean dns = a.containsKey("dns");
    String host = "";
    if (dns) {
      host = "//" + a.get("instance");
    } else {
      p.setProperty("cloudSqlInstance", a.get("instance"));
    }
    p.setProperty("cloudSqlNamedConnector", "cloudburrow");
    p.setProperty("ipTypes", "PSC");
    String url;
    if (mysql) {
      // No sslMode either: Connector/J's default (PREFERRED), as the
      // documented URL leaves it.
      p.setProperty("socketFactory", "com.google.cloud.sql.mysql.SocketFactory");
      url = "jdbc:mysql:" + (dns ? host : "//") + "/" + a.get("db");
    } else {
      p.setProperty("socketFactory", "com.google.cloud.sql.postgres.SocketFactory");
      // No sslmode: the documented URL leaves pgJDBC's default (prefer),
      // which the server-side proxy answers without TLS inside its own.
      url = "jdbc:postgresql:" + (dns ? host : "//") + "/" + a.get("db");
    }
    try (Connection c = DriverManager.getConnection(url, p);
        Statement s = c.createStatement();
        ResultSet rs = s.executeQuery(a.get("query"))) {
      while (rs.next()) {
        System.out.println("ROW=" + rs.getString(1));
      }
    }
  }
}
