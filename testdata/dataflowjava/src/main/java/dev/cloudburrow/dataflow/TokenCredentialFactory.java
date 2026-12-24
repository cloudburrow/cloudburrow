package dev.cloudburrow.dataflow;

import com.google.auth.Credentials;
import java.net.URI;
import java.util.Collections;
import java.util.List;
import java.util.Map;
import org.apache.beam.sdk.extensions.gcp.auth.CredentialFactory;
import org.apache.beam.sdk.options.PipelineOptions;

/**
 * A fixed access token of the instance (CB_ACCESS_TOKEN): no metadata server is reachable. A
 * plain Credentials, as gRPC demands TLS of GoogleCredentials only and the emulators' channels
 * are plaintext.
 */
public class TokenCredentialFactory implements CredentialFactory {
  public static TokenCredentialFactory fromOptions(PipelineOptions options) {
    return new TokenCredentialFactory();
  }

  @Override
  public Credentials getCredential() {
    // Every call to the instance needs a credential it issued (#3413): no
    // stand-in token, which it would refuse.
    String token = System.getenv("CB_ACCESS_TOKEN");
    if (token == null || token.isEmpty()) {
      throw new IllegalStateException("CB_ACCESS_TOKEN is not set: the instance's access token");
    }
    final Map<String, List<String>> headers =
        Collections.singletonMap("Authorization", Collections.singletonList("Bearer " + token));
    return new Credentials() {
      @Override
      public String getAuthenticationType() {
        return "OAuth2";
      }

      @Override
      public Map<String, List<String>> getRequestMetadata(URI uri) {
        return headers;
      }

      @Override
      public boolean hasRequestMetadata() {
        return true;
      }

      @Override
      public boolean hasRequestMetadataOnly() {
        return true;
      }

      @Override
      public void refresh() {}
    };
  }
}
