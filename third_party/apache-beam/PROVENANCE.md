# Apache Beam's GreedyPCollectionFusers, FlinkBatchPortablePipelineTranslator, FlinkStreamingPortablePipelineTranslator and ExecutableStageDoFnOperator, fixed

Source: Apache Beam v2.78.0 (tag commit `adbb48f0a6cbe686993a95adc3107d9d689b719c`),
`sdks/java/core/src/main/java/org/apache/beam/sdk/util/construction/graph/GreedyPCollectionFusers.java`
`runners/flink/src/main/java/org/apache/beam/runners/flink/FlinkBatchPortablePipelineTranslator.java`,
`runners/flink/src/main/java/org/apache/beam/runners/flink/FlinkStreamingPortablePipelineTranslator.java`
and `runners/flink/src/main/java/org/apache/beam/runners/flink/translation/wrappers/streaming/ExecutableStageDoFnOperator.java`,
Copyright The Apache Software Foundation, Apache License 2.0 (`LICENSE`).

The modified copies are in `internal/beamrun/assets/java/` (they are embedded in the CLI from
there). Each Dataflow job's Flink job server (`apache/beam_flink1.20_job_server` 2.78.0,
`dependencies.json` `components.dataflow.beamFlinkJobServer`) compiles them against its own jar
as the job server starts and puts the classes before the jar on the classpath
(`internal/beamrun/beamrun.go`, `jobServerScript`).

Why: Beam's greedy fuser fuses a Flatten into the stages that produce its inputs, but when one of
the Flatten's inputs is materialized (it has another consumer that does not fuse, or a
runner-executed producer) the Flatten also runs on the runner, reading an input that no stage
produces. The job's translation then fails with "PCollectionNodes [...] were consumed but never
produced" (apache/beam#34647, closed unfixed). The Google-provided template
Cloud_Spanner_to_GCS_Avro hits it at its "Combine all files" Flatten (#2215).

And Beam's portable Flink runner never runs a DoFn's `@OnWindowExpiration`: the stateful stage's
operator calls `onWindowExpiration` on its SDK harness runner when a key's window expires (the
state's garbage-collection timer), and that method is empty, so the SDK is never sent the
ParDo's window-expiration timer, as the portable model has the runner do. `GroupIntoBatches`
flushes its last batch there, so an auto-sharded file write (`TextIO.write()` with no shard
count: the Flex Template Cloud_PubSub_to_GCS_Text_Flex's default) dropped the elements of its
window's last batch unless its processing-time buffering timer fired first (#2215). Nor does it
expire the global window: its stateful stages set no garbage-collection timer there, so a
`GroupIntoBatches` in the global window never flushed its last batch when a streaming job's
bounded input ended (Mongodb_To_Mongodb wrote nothing, #2266).

And Beam's portable Flink runner cannot checkpoint a streaming stage that reads a side input: the
view it gives the stage's `SideInputHandler` has the windowed `Iterable<T>`'s coder, while the
handler keeps each window's elements in Flink operator state with `IterableCoder.of(the view's
coder)`, so the state's copy at a checkpoint fails ("class [B cannot be cast to class
WindowedValue") and the job restarts. SpannerIO's change stream read (`Wait.OnSignal` before its
cleanup) has such a stage: the Spanner change streams templates' jobs restarted forever, their
metadata table already dropped (#2256).

And Beam's portable Flink runner never truncates a splittable DoFn's restrictions on a drain: as
an operator finishes (Flink's stop with `--drain`, which a Dataflow drain is), it fires the stage's
self-checkpointed residuals until its output watermark reaches the end of time, and an unbounded
restriction (`GenerateSequence`'s, an unbounded source's) resumes forever, so the operator never
finishes and the drain's savepoint never completes. Dataflow drains such a DoFn by truncating its
restrictions (`@TruncateRestriction`; Beam's default drops an unbounded one and keeps a bounded
one). The Spanner change streams to BigQuery template's dead-letter-queue reconsumer
(`FileBasedDeadLetterQueueReconsumer`, a `GenerateSequence`) never drained (#2282).

And Beam's portable Flink runner never checkpoints a running splittable DoFn: Dataflow splits a
splittable DoFn's bundle every few seconds (a runner-initiated checkpoint, which the SDK harness
answers through the Fn API's `ProcessBundleSplit`: the restriction's primary ends at the split, its
residual is the runner's to resume), but the Flink operator never sends a split, so it closes a
bundle only when the DoFn stops by itself. Beam's Bigtable change stream reader
(`ReadChangeStreamPartitionDoFn`) does not: it reads a partition's `ReadChangeStream` until its
tracker's `tryClaim` fails, which it does only after the runner's split
(`ReadChangeStreamPartitionProgressTracker.trySplit(0)`), and the RPC has a 15 s deadline
(`BigtableChangeStreamAccessor`), so every read failed with `DEADLINE_EXCEEDED` and the retried
bundle then found its own metadata row and stopped for good (#2281).

And Beam's portable Flink runner runs a Java SDK's unbounded read as the SDK expands it, Beam's
`UnboundedSourceAsSDFWrapperFn`, which keeps its `UnboundedReader` between bundles only in a cache
of the SDK harness keyed by the restriction's encoding (`restrictionCoder.structuralValue`): the
reader is cached under the encoding of the self-checkpoint's residual and looked up under the
encoding of the residual the runner sends back, decoded. A source whose Java serialization is not
stable across a round trip never finds its reader again: JmsIO's `UnboundedJmsSource` holds
ActiveMQ's connection factory, whose `Properties` serialize in another order once decoded, so each
resumed restriction (every bundle, ~14 a second) opened a new JMS connection whose consumer had no
message dispatched yet (`receiveNoWait`), while the earlier ones, open until the cache dropped them
a minute later (~840 at once), held the queue's prefetched messages unacknowledged. Google's
Jms_to_PubSub template read nothing (#2294). Beam's own Flink runner for a non-portable pipeline
runs an unbounded source in its `UnboundedSourceWrapper`, which keeps each split's reader for the
operator's life, snapshots its checkpoint marks and finalizes them as Flink's checkpoints complete;
Dataflow's streaming worker likewise keeps an unbounded source's reader across its work items and
finalizes its checkpoint mark once the work is committed.

And Beam's portable Flink runner never advanced the output watermark of a stage whose main input's
final watermark arrives while its element waits for a side input: SpannerIO.Write's "Read
information schema" (an Impulse-fed ParDo reading the dialect's singleton view) read the schema,
but the schema's singleton view (a GroupByKey in the global window) never fired, so a streaming
SpannerIO write wrote nothing (Google's Kafka_To_Spanner_Yaml, #2396). The operator's
bundle-finished callback (`finishBundleCallback`) re-processed the watermark with
`processWatermark1(getEffectiveInputWatermark())`, and `processWatermark1` takes its argument as the
main input's watermark: the effective watermark is the input's held by the pushed-back elements'
timestamps, so a bundle that finished while the impulse's element was pushed back (the operator
starts a bundle for each main input element, pushed back or not) made the start of time the input
watermark for good. The Impulse sends no other watermark, so once the side input came and the element
was processed, the output watermark stayed at the start of time. The same shape without the side
input passed. Beam's master (read 2026-12-02) has the same code.

Changes (each marked "Modified by CloudBurrow" in the file's header, as the Apache License asks):

- `GreedyPCollectionFusers.java`: the Flatten URN's fusibility checker is `canFuseFlatten`, which
  does not fuse a Flatten when one of its inputs is materialized whatever the Flatten does
  (produced by a runner-executed transform, read as a side input, or consumed by another
  transform, other than a Flatten, that cannot fuse into its stage); every input is then
  materialized and the runner's Flatten reads them all. Every other Flatten fuses as before.
- `FlinkBatchPortablePipelineTranslator.java`: `translateFlatten` gives each input whose type
  differs from the Flatten output's the output's type (an identity map) before Flink's union,
  which refuses inputs of different types ("Cannot union inputs of different types": the
  export's `KV<String, List<String>>` beside its `KV<String, Iterable<String>>`). The
  `@AutoService` annotation on `IsFlinkNativeTransform` is dropped (its processor is not on the
  job server's classpath; the jar's `META-INF/services` entry stands).
- `FlinkStreamingPortablePipelineTranslator.java`: `getSideInputIdToPCollectionViewMap` gives
  each side input's `RunnerPCollectionView` its elements' coder (the windowed value coder's value
  coder). The `@AutoService` annotation on `IsFlinkNativeTransform` is dropped, as in the batch
  translator. And (#2294) `prepareForTranslation` first replaces each composite that is the Java
  SDK's expansion of an unbounded `Read` (found by its `ParDo(OutputSingleSource)`, whose DoFn,
  `Read$OutputSingleSource`, holds the source) with the primitive `Read` of that source
  (`beam:transform:read:v1`, `ReadTranslation.toProto`), its subtransforms and environment dropped
  (`nativeUnboundedReads`), which the translator's own `translateRead` runs as an
  `UnboundedSourceWrapper` (with its `DedupingOperator` when the source requires deduping) in the job
  server's JVM, where the job's jars are (`CbJobJars`). A bounded read is run as before.
  And (#2256) `translateExecutableStage` adds a stateful stage's hand-built two-input
  transformation (keyed main input, broadcast side inputs) to the execution environment
  (`addOperator`), as `DataStream.transform` does and as Beam's non-portable translator
  (`FlinkStreamingTransformTranslators`) does for the same operator. Flink's `StreamGraphGenerator`
  builds only the environment's transformations and their inputs, so such a stage whose outputs
  nothing consumes was left out of the job and its input dropped: Google's Cdc_Data_Generator,
  whose last stage (`BatchAndWriteFn`, keyed state and the schema as a side input) has no
  consumer without a dead-letter directory, wrote nothing; with the operator instrumented, no
  instance of the stage was ever opened, and the elements stopped after Redistribute.byKey's
  GroupByKey. Beam's master (read 2026-12-02) has the same code, so there is no upstream fix to
  backport. And `Redistribute.arbitrarily()` (`beam:transform:redistribute_arbitrarily:v1`) runs as
  a rebalance (`translateReshuffle`, as Reshuffle) and `Redistribute.byKey()`
  (`beam:transform:redistribute_by_key:v1`) as a partitioning by the elements' keys in Flink's key
  groups (`translateRedistributeByKey`), both marked native (`IsFlinkNativeTransform`, so that the
  composites are primitives and their subtransforms trimmed; the batch translator, which does not
  know them, still runs their expansions, whose leaves stay primitives). Their expansion is a
  GroupByKey in the global window with Reshuffle's trigger, which keeps pane state and an
  end-of-window timer for each key it has seen; `arbitrarily()` keys each element anew, so a
  streaming job's checkpointed state grew with every element: the runner test's pipeline (the
  template's shape) grew by about 64.7 KB at each 10-second checkpoint (111,015 to 758,388 bytes
  over 11 checkpoints, all in that GroupByKey's vertex), and now stays flat (116,202 to 116,214
  bytes over 5).
- `ExecutableStageDoFnOperator.java`: `SdkHarnessDoFnRunner.onWindowExpiration` sends, within the
  bundle (the state is cleaned up after it), the timer of each of the stage's ParDos'
  `@OnWindowExpiration` timer family (`ParDoPayload.on_window_expiration_timer_family_spec`) for
  the key and window, firing at the window's end with its hold at the start of time (the DoFn's
  output may carry any timestamp of the window). A stage with such a ParDo sets the
  garbage-collection timer for the global window too (`CleanupTimer.setForWindow`; Beam's skips the
  global window), so the final watermark expires it (#2266). The SpotBugs `@SuppressFBWarnings` annotation is
  dropped (not on the job server's classpath; it has no effect on the class).
  And when the operator finishes (`flushData`), a stage whose input is a splittable DoFn's
  `ProcessSizedElementsAndRestrictions` is run from then on with a TruncateAndSize
  (`beam:transform:sdf_truncate_sized_restrictions:v1`, as `SplittableParDoExpander`'s drain
  expansion places it, with the same side inputs) before that transform (`drainingStage`), so what
  the operator still processes, its residuals, is truncated first, as a draining runner does.
  And (#2281) a stage whose input is a splittable DoFn's `ProcessSizedElementsAndRestrictions`
  main input (`splittableRoot`) checkpoints each bundle that still runs 10 seconds after it
  started (`CHECKPOINT_AFTER_MILLIS`, the interval of Beam's own Flink runner's
  `SplittableDoFnOperator` for a non-portable pipeline; checkpointing at once, before a DoFn's
  first `tryClaim`, would leave it no work): as `SdkHarnessDoFnRunner.finishBundle` closes the
  bundle, a timer (`scheduleCheckpoint`) sends the SDK harness, through the stage's
  `InstructionRequestHandler` (the bundle's control client), a `ProcessBundleSplitRequest` for the
  bundle with a `DesiredSplit` of fraction 0 for its input; once the bundle is closed, the task
  thread waits for the answer (`splitOf`; one that never comes fails the bundle, as its residuals
  would be lost) and hands the split's residual roots, and each
  element the bundle was sent from the channel split's `first_residual_element` on (the SDK
  processes none of them; the runner keeps the bundle's elements in order for this), to the stage's
  `StateAndTimerBundleCheckpointHandler` (`resume`), which keeps each in the operator's state and
  delivers it again on a processing-time timer, as it does a self-checkpoint's residuals. A bundle
  the SDK does not split (it has finished, or its restriction cannot split) closes as before. Beam's
  `SdkHarnessClient` gives a stage's bundles `BundleSplitHandler.unsupported()`, so its own
  `RemoteBundle.split` would drop the residuals; the request is therefore made beside the bundle,
  with Beam's own Fn API messages, and no other Beam class is patched.
  And (#2396) `finishBundleCallback` processes the main input's own watermark again
  (`DoFnOperator`'s private `currentInputWatermark`, read through a `VarHandle` from
  `MethodHandles.privateLookupIn`, so that `DoFnOperator` itself is not copied), and
  `processWatermark1` applies the pushed-back elements' hold to it as it does to any watermark.
  `internal/beamrun/testdata/flinkrunner/CbSchemaSideInputTest.java` is SpannerIO.Write's shape:
  it wrote nothing before (the schema read once, no element written in 90 s) and writes after.

## The Python SDK's Dataflow stager (#2266)

Source: Apache Beam's fix for apache/beam#40699 ("Support Environment Sensitive Staging", commit
`b79a172cb3d6`, 2026-11-18, after v2.78.0) to
`sdks/python/apache_beam/runners/dataflow/internal/apiclient.py`, Copyright The Apache Software
Foundation, Apache License 2.0 (`LICENSE`).

`internal/beamrun/assets/yaml/cb_stage_names.py` applies that change to Beam 2.78.0's
`DataflowApplicationClient._stage_resources` in Yaml_Template's launcher image as the image is
built (`internal/beamrun/yaml.go`, `yamlDockerfile`), and fails the build unless the code it
replaces is 2.78.0's; the patched function is the same as Beam's after the fix.

Why: Beam 2.78.0's stager staged artifacts of different environments that share a name but not
their content under one object: a Beam YAML pipeline with a Python provider's `packages` has two
Python environments, each with its own `requirements.txt`, so the second overwrote the first
and the provider's workers installed the main environment's requirements (`ModuleNotFoundError`
of the provider's package). After the fix the second is staged as `requirements-SHA256.txt`,
keeping its worker-local name; the local runner already retrieves each environment's artifacts
into a directory of its own worker (`assets/py/cbboot.sh`). Remove the patch once the launcher's
Beam is a release with the fix. Run `TestGcloudDataflowYAMLRunPythonProviderPackages`.

To update: copy the new Beam version's file, reapply the change, record the version here and run
the Dataflow compat tests (`TestDataflowProvidedSpanner`, `TestDataflowProvided`, `TestDataflowProvidedFlexTemplates`,
`TestDataflowProvidedSpannerChangeStreamsToBigQuery` for the drain, `TestDataflowProvidedBigtableChangeStreamsToBigQuery`,
`TestDataflowProvidedBigtableChangeStreamsToGCS` and `TestGcloudDataflowProvidedBigtableChangeStreamsToPubSub` for the
runner's checkpoints, `TestDataflowProvidedJmsToPubSub` and `TestGcloudDataflowProvidedPubSubToJmsAndMqtt` for the native
unbounded reads, `TestDataflowProvidedCdcDataGeneratorSpanner` and `TestDataflowProvidedCdcDataGeneratorMySQL`
for a stateful stage with a side input and no consumer and for Redistribute,
`TestDataflowProvidedKafkaToSpannerYaml` for a streaming SpannerIO write), and
`go test -tags integration -run TestFlinkStatefulSideInput ./internal/beamrun/` (Docker), which runs
`internal/beamrun/testdata/flinkrunner`'s pipelines in the job server image with the patched classes.
