package console

// Client-library snippets for the Connect page (#802). Each is a block copied
// from the documentation it cites, character for character, and
// TestConnectSnippetsAreTheDocumentedOnes holds it there: a snippet that
// drifted from the page the suites run would be advice no test stands behind.

// Snippet is one client-library example.
type Snippet struct {
	// Language is the tab it is shown under.
	Language string `json:"language"`
	// Title names the client.
	Title string `json:"title"`
	// Needs are the variables it reads; it is shown only when `env` exports
	// every one of them.
	Needs []string `json:"needs"`
	// Code is the block, verbatim from Source.
	Code string `json:"code"`
	// Source is the document it comes from, relative to the repository.
	Source string `json:"source"`
	// Note is one sentence the block needs to be used correctly.
	Note string `json:"note,omitempty"`
}

// snippets are in the order the page shows them.
var snippets = []Snippet{
	{
		Language: "Go", Title: "Cloud Run v2",
		Needs:  []string{"CLOUDBURROW_RUN_ENDPOINT"},
		Source: "docs/credentials.md",
		Note:   "No client library reads an emulator variable for Cloud Run: the endpoint and a plaintext channel are given in code, and withToken, the instance's credential on each call (#3413), is defined in the document.",
		Code: `c, err := run.NewServicesClient(ctx,
	option.WithEndpoint(os.Getenv("CLOUDBURROW_RUN_ENDPOINT")),
	option.WithoutAuthentication(),
	option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
	withToken)`,
	},
	{
		Language: "Go", Title: "BigQuery",
		Needs:  []string{"CLOUDBURROW_BIGQUERY_ENDPOINT", "GOOGLE_CLOUD_PROJECT"},
		Source: "docs/configuration.md",
		Note:   "The emulator serves the instance's own project only; the client signs in with application default credentials, the instance's after cloudburrow env.",
		Code: `client, err := bigquery.NewClient(ctx, os.Getenv("GOOGLE_CLOUD_PROJECT"),
    option.WithEndpoint(os.Getenv("CLOUDBURROW_BIGQUERY_ENDPOINT"))) // application default credentials: the fixture after cloudburrow env (#3413)`,
	},
	{
		Language: "Python", Title: "Cloud Storage",
		Needs:  []string{"STORAGE_EMULATOR_HOST"},
		Source: "docs/examples/python.md",
		Note:   "STORAGE_EMULATOR_HOST and the instance's credentials (application default credentials after cloudburrow env) are all the client needs; Python needs the scheme in it, which env includes. Pass the credentials: under STORAGE_EMULATOR_HOST the client otherwise sends none.",
		Code: `import uuid
import google.auth
from google.cloud import storage

creds, _ = google.auth.default(scopes=["https://www.googleapis.com/auth/cloud-platform"])
client = storage.Client(credentials=creds)
bucket = client.create_bucket(f"example-{uuid.uuid4().hex[:12]}")
bucket.blob("hello.txt").upload_from_string("hello")
assert bucket.blob("hello.txt").download_as_text() == "hello"
bucket.delete(force=True)`,
	},
	{
		Language: "Python", Title: "Cloud Tasks",
		Needs:  []string{"CLOUDBURROW_TASKS_ENDPOINT"},
		Source: "docs/credentials.md",
		Note:   "client_options alone is not enough: the channel it builds uses TLS, and the port is plaintext; the local channel carries the instance's credential, which every call needs.",
		Code: `import os, grpc
import google.auth, google.auth.transport.grpc, google.auth.transport.requests
from google.cloud import tasks_v2
from google.cloud.tasks_v2.services.cloud_tasks.transports import CloudTasksGrpcTransport

creds, _ = google.auth.default(scopes=["https://www.googleapis.com/auth/cloud-platform"])
plugin = google.auth.transport.grpc.AuthMetadataPlugin(creds, google.auth.transport.requests.Request())
channel = grpc.secure_channel(os.environ["CLOUDBURROW_TASKS_ENDPOINT"], grpc.composite_channel_credentials(
    grpc.local_channel_credentials(), grpc.metadata_call_credentials(plugin)))
client = tasks_v2.CloudTasksClient(transport=CloudTasksGrpcTransport(channel=channel))`,
	},
	{
		Language: "Node.js", Title: "Cloud Storage",
		Needs:  []string{"STORAGE_EMULATOR_HOST", "GOOGLE_CLOUD_PROJECT"},
		Source: "docs/credentials.md",
		Note: "@google-cloud/storage cannot use STORAGE_EMULATOR_HOST as exported: pass it as apiEndpoint and take it out of the environment. " +
			"Since @google-cloud/storage 9 the client authenticates a custom endpoint too: give it an OAuth2Client holding the instance's token, which it sends as is. " +
			"useAuthWithCustomEndpoint: true is needed as well: without it a resumable upload to a custom endpoint sends no credential and is refused.",
		Code: `import { Storage } from '@google-cloud/storage';
import { GoogleAuth, OAuth2Client } from 'google-auth-library';

const adc = await new GoogleAuth().getClient();
const headers = await adc.getRequestHeaders('https://storage.googleapis.com/');
const authorization = typeof headers.get === 'function' ? headers.get('authorization') : headers.Authorization;
const authClient = new OAuth2Client();
authClient.setCredentials({ access_token: authorization.slice('Bearer '.length) });

const apiEndpoint = process.env.STORAGE_EMULATOR_HOST;
delete process.env.STORAGE_EMULATOR_HOST;
const storage = new Storage({ apiEndpoint, projectId: process.env.GOOGLE_CLOUD_PROJECT, authClient, useAuthWithCustomEndpoint: true });`,
	},
	{
		Language: "Node.js", Title: "Cloud Tasks",
		Needs:  []string{"CLOUDBURROW_TASKS_ENDPOINT"},
		Source: "docs/credentials.md",
		Note:   "apiEndpoint alone is not enough: the client still builds a TLS channel, and the port is plaintext; authorization is the instance's token, as the Cloud Storage example gets it.",
		Code: "import { CloudTasksClient } from '@google-cloud/tasks';\n" +
			"import { grpc } from 'google-gax';\n" +
			"\n" +
			"const endpoint = new URL(`http://${process.env.CLOUDBURROW_TASKS_ENDPOINT}`);\n" +
			"const client = new CloudTasksClient({\n" +
			"  apiEndpoint: endpoint.hostname,\n" +
			"  port: Number(endpoint.port),\n" +
			"  sslCreds: grpc.credentials.createInsecure(),\n" +
			"  'grpc.callInvocationTransformer': (call) => {\n" +
			"    if (call.metadata.get('authorization').length === 0) call.metadata.set('authorization', authorization);\n" +
			"    return call;\n" +
			"  },\n" +
			"});",
	},
}

// SnippetsFor returns the snippets whose variables are all among exported,
// so the page offers no example for a service this instance does not serve.
func SnippetsFor(exported []EnvVar) []Snippet {
	have := map[string]bool{}
	for _, v := range exported {
		have[v.Name] = true
	}
	var out []Snippet
	for _, s := range snippets {
		ok := true
		for _, n := range s.Needs {
			ok = ok && have[n]
		}
		if ok {
			out = append(out, s)
		}
	}
	return out
}
