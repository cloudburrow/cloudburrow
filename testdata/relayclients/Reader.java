// The Java side of testdata/relayclients (#2689): a Cloud Run service whose
// official Cloud Storage client (google-cloud-storage) is built with
// StorageOptions.getDefaultInstance(), as on Google Cloud, and reads
// CB_BUCKET/CB_OBJECT at storage.googleapis.com through the shared Google
// API relay. The JDK trusts the relay's CA only through the PKCS#12 trust
// store JAVA_TOOL_OPTIONS names (internal/workloadca), so a read proves the
// JDK loaded it.
import com.google.cloud.storage.BlobId;
import com.google.cloud.storage.Storage;
import com.google.cloud.storage.StorageOptions;
import com.sun.net.httpserver.HttpServer;
import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.util.Map;
import java.util.TreeSet;

public class Reader {
  public static void main(String[] args) throws Exception {
    if (System.getenv("CB_ONCE") != null) {
      // One read, printed, then exit (a Kubernetes Engine pod).
      String r = read();
      System.out.println("RESULT " + r);
      System.exit(r.startsWith("OK ") ? 0 : 1);
    }
    String port = System.getenv().getOrDefault("PORT", "8080");
    HttpServer server = HttpServer.create(new InetSocketAddress(Integer.parseInt(port)), 0);
    server.createContext("/", exchange -> {
      String body = read() + "\n";
      int code = body.startsWith("OK ") ? 200 : 500;
      byte[] out = body.getBytes(StandardCharsets.UTF_8);
      exchange.getResponseHeaders().set("Content-Type", "text/plain");
      exchange.sendResponseHeaders(code, out.length);
      try (OutputStream os = exchange.getResponseBody()) {
        os.write(out);
      }
    });
    server.start();
  }

  /** The object, read with the official client as on Google Cloud. */
  static String read() {
    try {
      TreeSet<String> bad = new TreeSet<>();
      for (Map.Entry<String, String> e : System.getenv().entrySet()) {
        if (e.getKey().endsWith("_EMULATOR_HOST") || e.getKey().startsWith("CLOUDBURROW_")) {
          bad.add(e.getKey());
        }
      }
      if (!bad.isEmpty()) {
        throw new IllegalStateException("emulator variables set: " + String.join(",", bad));
      }
      Storage storage = StorageOptions.getDefaultInstance().getService();
      byte[] b = storage.readAllBytes(BlobId.of(System.getenv("CB_BUCKET"), System.getenv("CB_OBJECT")));
      return "OK java truststore=" + System.getProperty("javax.net.ssl.trustStore") + " content="
          + new String(b, StandardCharsets.UTF_8);
    } catch (Exception e) {
      e.printStackTrace();
      return "ERR java " + e;
    }
  }
}
