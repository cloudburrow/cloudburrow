// The Java SDK harness's credentials on a Dataflow job's network
// (internal/beamrun, #2215): none of its own. Every port the relay reaches
// is the job's auth front on the host (authfront.go, #3413), which gives
// each call that presents no credential the job's service account's
// token, so the harness holds no token and adds no header. Compiled in
// the job's Java worker pool against the job's staged jars, and named by
// its pipeline options' credentialFactoryClass.
//
// They are a plain Credentials, not GoogleCredentials: gRPC's
// GoogleAuthLibraryCallCredentials demands a TLS channel for
// GoogleCredentials only, and the emulators' channels (Bigtable's through
// BIGTABLE_EMULATOR_HOST, #2215 round 3) are plaintext.
import com.google.auth.Credentials;
import java.net.URI;
import java.util.Collections;
import java.util.List;
import java.util.Map;
import org.apache.beam.sdk.extensions.gcp.auth.CredentialFactory;
import org.apache.beam.sdk.options.PipelineOptions;

public class CbCredentialFactory implements CredentialFactory {
  public static CbCredentialFactory fromOptions(PipelineOptions options) {
    return new CbCredentialFactory();
  }

  @Override
  public Credentials getCredential() {
    return new Token();
  }

  /** Credentials that add no header: the job's auth front adds its token. */
  public static final class Token extends Credentials {
    private final Map<String, List<String>> headers = Collections.emptyMap();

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
  }
}
