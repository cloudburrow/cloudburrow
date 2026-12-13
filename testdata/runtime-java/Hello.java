// hello.jar's source (#2759): an HTTP server on the JDK alone, built
// with `javac --release 21 Hello.java && jar cfe hello.jar Hello *.class`
// (TestFunctionsSubmitBuildRuntimesMore2759 builds a source of the JAR, which Google's
// Java buildpack runs with `java -jar` on the JDK it installs).
import com.sun.net.httpserver.HttpServer;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;

public class Hello {
    public static void main(String[] args) throws Exception {
        String port = System.getenv().getOrDefault("PORT", "8080");
        HttpServer server = HttpServer.create(new InetSocketAddress(Integer.parseInt(port)), 0);
        server.createContext("/", exchange -> {
            byte[] body = "built with java".getBytes(StandardCharsets.UTF_8);
            exchange.sendResponseHeaders(200, body.length);
            exchange.getResponseBody().write(body);
            exchange.close();
        });
        server.start();
    }
}
