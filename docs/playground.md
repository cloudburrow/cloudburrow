# Console: AI Playground

Issue: [#48](https://github.com/cloudburrow/cloudburrow/issues/48) · Verified 2026-09-21

A console screen that runs **real inference** through the **same HTTP API the official SDK
drives**. It is off unless local AI is configured, and its absence changes nothing else.

---

## 1. It is a relay, not a second client

The screen never talks to the model. Every generation is forwarded, unchanged, to:

```
POST /v1beta1/projects/console/locations/us-central1/publishers/google/models/{model}:streamGenerateContent?alt=sse
POST /v1beta1/projects/console/locations/us-central1/publishers/google/models/{model}:generateContent
```

— the path and body [the SDK sends](generation.md). **Stream**, beside Run and on by default,
picks which: on, the answer is shown chunk by chunk as `streamGenerateContent` sends it; off, it
is the one `generateContent` answer (#1257). The history names the method of each run. The
same code serves both over gRPC, as `PredictionService.StreamGenerateContent` and
`GenerateContent` on the same port, so the switch covers those methods too
(`TestPlaygroundStreamSwitchPicksTheMethod`). The relay copies bytes back and does not
parse candidates, so it cannot reshape what the API said or invent a response when the API
failed. A console that reached the generator directly would be a second implementation, and
the first thing a second implementation does is disagree with the first.

`TestPlaygroundGeneratesThroughTheRealAPIPath` asserts the exact path and body, and that no
generation option is smuggled in.

## 2. What the screen says about the model

| Shown | Why |
|---|---|
| Model ID | The model that will actually run. |
| Publisher | `community` today, and labelled as such. |
| **"This model is a COMMUNITY conversion, not published by Google. Its output is not a Gemini result and is not labelled as one."** | The requirement, stated where the output appears rather than only in documentation. |
| Endpoint | The address being called. |
| Readiness | A **live probe**, not a guess from configuration. |

Readiness asks the endpoint for a model it does not serve and requires a **404**. That proves
the service is answering *and routing*, without starting a generation that would take seconds
and load a model. Anything else is reported as unavailable, with the reason.

## 3. Options are refused, and the screen says so

The screen offers no generation controls, because the API honours none. It lists all thirteen
refused inputs rather than omitting them silently — a control absent with no explanation reads
as an oversight; absent with a reason it reads as a decision.

That list is a claim about another package's behaviour, so it is checked:
`TestPlaygroundRefusalsMatchTheAPI` sends each one to the real API and fails if any is
accepted, or if the counts drift apart. The day the runtime gains a real temperature control,
the test fails and the screen stops telling users it is refused.

## 4. History

Bounded to 20 entries, held in memory for the page only. **Nothing is written to storage and
nothing leaves the browser** — which is why there is no setting to disable storing it: there
is nothing to disable. Each row records the prompt, time to first token, total, and outcome.

A cancelled run is recorded as **Cancelled**, not Failed. Recording a user's own cancellation
as a failure teaches them to distrust the history.

## 5. Verified in a browser

Against the real runtime and the real model, driven through Chromium:

```
Model       gemma-4-e2b-it-community
Publisher   community          Readiness  Ready
Notice      "…COMMUNITY conversion, not published by Google. Its output is not a
             Gemini result and is not labelled as one."
Refused     13 options, enumerated

prompt: "Count from one to twelve in words, one per line."
  output grew in 6 separate steps, 1628 ms → 2209 ms   ← streaming, not one late write
  first token 1543 ms · total 2410 ms
  12 lines produced

cancellation:
  Cancel enabled during the run, Run disabled       ✓
  output stopped growing after Cancel               ✓ (0 bytes after)
  "[cancelled]" shown, Run re-enabled               ✓
  history row: "Cancelled" (warn), not "Failed"     ✓
  runtime containers left behind: none              ✓

empty prompt → 400 {"error":"a prompt is required"}, nothing reaches the generation API
```

The time to first token is higher here than the [1.2 s measured against the endpoint
directly](generation.md): each request starts a container, and that start is included. It is
the honest cost of a runtime published as a one-shot binary.

### What the browser found

**A cancelled run was recorded as "Failed".** Every Go test passed — the request did end, the
stream did stop, the container was cleaned up. Only using the screen showed that the history
called the user's own cancellation a failure. Fixed, and the distinction is now in the render.

## 6. Off by default

With no `-local-ai-model`, `/api/services` does not advertise the playground, the navigation
does not show it, and the rest of the console is untouched.
`TestConsoleWithoutLocalAIDoesNotOfferThePlayground` asserts all three, and that a generation
request refuses rather than producing anything.

## 7. Not done

- **Model download / load / unload on this screen.** They are on Agent Platform → **Local
  models** (#1306): this screen lists each pinned or served model's state — not downloaded,
  downloading with its progress, downloaded, loaded — and links there (#1396), rather than
  repeating the download's size confirmation here. The same operations are
  `/admin/local-models` on the control port, with the admin token ([embeddings.md](embeddings.md)).
- **An embedding view on this screen.** It is Agent Platform → **Embeddings** (#1305), linked from
  this screen's Local models card when embeddings are served: each vector's dimension, first
  values, token count and `truncated` flag as the API returns them, and the pairwise cosine
  similarity (#1396).
- **Prediction on this screen.** Custom prediction is its own page, Agent Platform → **Online
  prediction** (§8), not a mode of the generation playground: the two call different things —
  this screen the generation API, that one a deployed contract container — and a single form for
  both would offer each one controls the other ignores.
- **Vertex's prediction management surface.** No `Endpoint` or `DeployedModel` resource, model
  upload or batch prediction is served ([prediction.md](prediction.md#versus-vertex-ais-own-apis)),
  so §8's page offers none of them and lists them as not served. Its **Explain** (#1454) is
  Sampled Shapley only, the one method Vertex documents for a custom container; integrated
  gradients, XRAI and example-based explanations, which Vertex documents for TensorFlow models
  only, are `INVALID_ARGUMENT` from the API and listed as not served.
- **Pixel parity with the Vertex reference screens.** Structural parity only, for the reason
  in [console-verification.md](console-verification.md): no dated reference screenshots exist.

## 8. Online prediction (#869)

Agent Platform → **Online prediction** (`/agent-platform/online-prediction/endpoints`) sends a custom prediction request to a
container CloudBurrow actually runs, and shows what came back. What CloudBurrow serves for
prediction is the **serving contract** ([prediction.md](prediction.md)): a container reading
`AIP_HTTP_PORT`, `AIP_HEALTH_ROUTE` and `AIP_PREDICT_ROUTE`, deployed as a Cloud Run service
onto Knative. The page works only on that.

| Part | What it does |
|---|---|
| Endpoint | The Cloud Run services whose container sets any `AIP_*` variable, read through the Cloud Run API (`ListServices`) — the list an SDK would get. A service with none does not claim the contract and is not offered. Each shows its state (`READY`, `PENDING`, `FAILED` with the runtime's message), predict URL, and predict and health routes, from its own `AIP_*` values with the contract defaults for the rest. |
| Instances, Parameters | Two JSON editors. Instances must be a JSON array; parameters are optional JSON. They are sent as written, compacted — never decoded and re-encoded, which would change a large integer. |
| Predict | `POST {"instances": [...], "parameters": ...}` to the endpoint's predict route, through the cluster ingress with the endpoint's host in the `Host` header — the route [prediction.md](prediction.md#reaching-the-endpoint) documents for `curl`. |
| Response | The container's HTTP status and body, **verbatim**. An error the container returned is shown in its own words. A `200` that breaks the one-prediction-per-instance rule is shown and flagged (`prediction.ValidateResponse`). |
| Request sent | The URL and the exact body. |
| Explain (#1454) | The same instances and parameters, with an **Explanation spec**: the Sampled Shapley **Path count** (`sampled_shapley_attribution.path_count`, 1–50) and **Feature baselines**, a JSON object naming each feature to attribute with its `input_baselines` list (`metadata.inputs`; `[]` is a baseline of 0 for a number). Sent as the `ExplainRequest` the official client sends, with `explanation_spec_override`, to `POST /v1/projects/{p}/locations/{l}/endpoints/{service}:explain` on the local AI endpoint, whose `PredictionService` perturbs the instances and calls the container ([compatibility.md](compatibility.md#vertex-ai-predictionservice--googlecloudaiplatformv1)). Shown: per instance, its prediction, each explained output's baseline and instance values, and a table of the attribution per feature, largest first; the API's body verbatim; the request sent. A refusal (a path count out of range, a feature an instance lacks) is the API's status and message. |
| Not served | Vertex's `Endpoint` and `DeployedModel` (so no stored explanation spec), integrated gradients and XRAI attributions and example-based explanations (Vertex supports them for TensorFlow models only, and refuses them for a custom container), the Model Registry and batch prediction, named rather than drawn. |

With nothing deployed, the page says how to deploy one — Cloud Run's **Deploy container** here
with the `AIP_*` variables set, or `CreateService` — and links to the form. Without Cloud Run
the page is not in the navigation, and the API says why.

**Two kinds of failure, kept apart.** The console's own refusals — instances that are not a
JSON array, invalid JSON, an endpoint that is not deployed or not ready, an ingress that is not
published — are errors on the form, and nothing is sent. Once the container has answered,
whatever it answered is the response, with its status.

The browser names an endpoint, never a URL: the console looks the name up afresh among the
services the Cloud Run API reports, so the route reaches a deployed predict route and nothing
else. A prediction is bounded at two minutes (a cold start included) and the page's **Cancel**
ends it sooner.

| Evidence | Test |
|---|---|
| Listing, relay, verbatim answers, refusals (unit) | `TestPredictStatusListsDeployedEndpoints`, `TestPredictRelaysThroughTheIngressAndShowsTheAnswerVerbatim`, `TestPredictFlagsAResponseThatBreaksTheContract`, `TestPredictRefusesWhatItCannotSend`, `TestConsoleWithoutCloudRunDoesNotOfferOnlinePrediction`, `TestPredictionEndpointsAreTheContractServices` |
| Through the console API, against the fixture deployed with the official Cloud Run SDK | `TestConsoleOnlinePredictionThroughTheConsoleAPI` (`test/compat`) |
| Explain: the spec override sent, attributions per feature, the API's refusals (unit, against the real PredictionService) | `TestExplainSendsTheSpecOverrideAndShowsAttributionsPerFeature`, `TestExplainWithoutTheLocalAIEndpointIsNotOffered` |
| Explain through the console API, matched against the official `aiplatform` PredictionClient | `TestConsoleExplainMatchesThePredictionClient` (`test/compat`, the Cloud Run shard) |
| In Chrome, against the fixture deployed through the console's Cloud Run form, Predict and Explain | `TestCloudRunPredictorAnswersOnlinePredictionInTheBrowser` (`test/browser`) |

The fixture is `test/compat/testdata/predictor`, the one the prediction compat tests build: it doubles each
numeric instance and downloads nothing.

