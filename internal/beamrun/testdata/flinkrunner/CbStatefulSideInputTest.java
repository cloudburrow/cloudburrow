/*
 * CloudBurrow's runner test of a streaming stateful DoFn that reads a side
 * input on Apache Beam's portable Flink runner (#2256): the shape of the
 * last stage of Google's Cdc_Data_Generator template (BatchAndWriteFn),
 * behind Redistribute.arbitrarily() and Redistribute.byKey(), as there.
 *
 * It runs in the Flink job server image (internal/beamrun's
 * JobServerImage), compiled with the patched runner classes before the job
 * server's jar (internal/beamrun's TestFlinkStatefulSideInput), with
 * Beam's EMBEDDED environment: the Java SDK harness runs in the same JVM,
 * so the DoFns count into static counters, and the local cluster's REST
 * API gives its checkpoints' sizes. It passes (exit status 0, "CBTEST
 * PASS") once the stateful DoFn has processed elements and fired its
 * timers and the job's checkpointed state has stopped growing: the third
 * and fifth completed checkpoints are within 16 KiB. Beam 2.78.0's runner
 * left the stage out of the Flink job (it processed nothing), and
 * Redistribute.arbitrarily()'s GroupByKey kept state for every element.
 */
package org.apache.beam.runners.flink;

import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.Collections;
import java.util.Map;
import java.util.TreeMap;
import java.util.concurrent.Executors;
import java.util.concurrent.atomic.AtomicLong;
import java.util.regex.Matcher;
import java.util.regex.Pattern;
import org.apache.beam.model.jobmanagement.v1.JobApi.JobState;
import org.apache.beam.model.pipeline.v1.RunnerApi;
import org.apache.beam.runners.jobsubmission.JobInvocation;
import org.apache.beam.sdk.Pipeline;
import org.apache.beam.sdk.coders.VarLongCoder;
import org.apache.beam.sdk.options.PipelineOptionsFactory;
import org.apache.beam.sdk.options.PortablePipelineOptions;
import org.apache.beam.sdk.state.StateSpec;
import org.apache.beam.sdk.state.StateSpecs;
import org.apache.beam.sdk.state.TimeDomain;
import org.apache.beam.sdk.state.Timer;
import org.apache.beam.sdk.state.TimerSpec;
import org.apache.beam.sdk.state.TimerSpecs;
import org.apache.beam.sdk.state.ValueState;
import org.apache.beam.sdk.transforms.Create;
import org.apache.beam.sdk.transforms.DoFn;
import org.apache.beam.sdk.transforms.ParDo;
import org.apache.beam.sdk.transforms.PeriodicImpulse;
import org.apache.beam.sdk.transforms.Redistribute;
import org.apache.beam.sdk.transforms.View;
import org.apache.beam.sdk.util.construction.Environments;
import org.apache.beam.sdk.util.construction.PipelineTranslation;
import org.apache.beam.sdk.values.KV;
import org.apache.beam.sdk.values.PCollectionView;
import org.apache.beam.vendor.guava.v32_1_2_jre.com.google.common.util.concurrent.ListeningExecutorService;
import org.apache.beam.vendor.guava.v32_1_2_jre.com.google.common.util.concurrent.MoreExecutors;
import org.joda.time.Duration;
import org.joda.time.Instant;

public class CbStatefulSideInputTest {

  static final AtomicLong TICKS = new AtomicLong();
  static final AtomicLong PROCESSED = new AtomicLong();
  static final AtomicLong FIRED = new AtomicLong();

  /** The first ParDo with the side input (Cdc_Data_Generator's GenerateTicks), not keyed. */
  static class Tick extends DoFn<Instant, Long> {
    private final PCollectionView<String> schema;

    Tick(PCollectionView<String> schema) {
      this.schema = schema;
    }

    @ProcessElement
    public void process(ProcessContext c) {
      if (!"schema".equals(c.sideInput(schema))) {
        throw new IllegalStateException("side input: " + c.sideInput(schema));
      }
      TICKS.incrementAndGet();
      for (long i = 0; i < 8; i++) {
        c.output(c.element().getMillis() * 8 + i);
      }
    }
  }

  static class Key extends DoFn<Long, KV<Integer, Long>> {
    @ProcessElement
    public void process(ProcessContext c) {
      c.output(KV.of((int) Math.floorMod(c.element(), 16L), c.element()));
    }
  }

  /** The keyed stateful ParDo with the side input (Cdc_Data_Generator's BatchAndWriteFn). */
  static class Write extends DoFn<KV<Integer, Long>, String> {
    private final PCollectionView<String> schema;

    @StateId("count")
    private final StateSpec<ValueState<Long>> countSpec = StateSpecs.value(VarLongCoder.of());

    @TimerId("event")
    private final TimerSpec eventSpec = TimerSpecs.timer(TimeDomain.PROCESSING_TIME);

    Write(PCollectionView<String> schema) {
      this.schema = schema;
    }

    @ProcessElement
    public void process(
        ProcessContext c,
        @StateId("count") ValueState<Long> count,
        @TimerId("event") Timer event) {
      if (!"schema".equals(c.sideInput(schema))) {
        throw new IllegalStateException("side input: " + c.sideInput(schema));
      }
      Long n = count.read();
      count.write(n == null ? 1 : n + 1);
      event.offset(Duration.millis(500)).setRelative();
      PROCESSED.incrementAndGet();
    }

    @OnTimer("event")
    public void onTimer(@StateId("count") ValueState<Long> count) {
      FIRED.incrementAndGet();
    }
  }

  /** The local cluster's REST API (rest.port in the job's Flink configuration). */
  static final String REST = "http://localhost:8081";

  static final Pattern ID = Pattern.compile("\"id\":(\\d+)");
  static final Pattern SIZE = Pattern.compile("\"state_size\":(\\d+)");

  static String get(HttpClient http, String path) throws Exception {
    return http.send(
            HttpRequest.newBuilder(URI.create(REST + path)).build(),
            HttpResponse.BodyHandlers.ofString())
        .body();
  }

  /** The job's latest completed checkpoint, {id, state size}, or null. */
  static long[] latestCheckpoint(HttpClient http) {
    try {
      String jobs = get(http, "/jobs");
      int i = jobs.indexOf("\"id\":\"");
      if (i < 0) {
        return null;
      }
      String id = jobs.substring(i + 6, jobs.indexOf('"', i + 6));
      String cps = get(http, "/jobs/" + id + "/checkpoints");
      int c = cps.indexOf("\"completed\":{");
      if (c < 0) {
        return null;
      }
      String completed = cps.substring(c, cps.indexOf('}', c));
      Matcher cp = ID.matcher(completed);
      Matcher size = SIZE.matcher(completed);
      if (!cp.find() || !size.find()) {
        return null;
      }
      return new long[] {Long.parseLong(cp.group(1)), Long.parseLong(size.group(1))};
    } catch (Exception e) {
      return null; // not up yet
    }
  }

  public static void main(String[] args) throws Exception {
    FlinkPipelineOptions options =
        PipelineOptionsFactory.fromArgs("--experiments=beam_fn_api").as(FlinkPipelineOptions.class);
    options.setFlinkMaster("[local]");
    options.setStreaming(true);
    options.setParallelism(2);
    options.setMaxParallelism(2);
    // As internal/beamrun's launcher runs a streaming job (cblaunch.py
    // options_struct).
    options.setCheckpointingInterval(10000L);
    options.setFinishBundleBeforeCheckpointing(true);
    options.as(PortablePipelineOptions.class).setDefaultEnvironmentType(Environments.ENVIRONMENT_EMBEDDED);
    Path conf = Files.createTempDirectory("cb-flink");
    Files.writeString(conf.resolve("config.yaml"), "rest.port: 8081\nrest.address: localhost\n");
    options.setFlinkConfDir(conf.toString());

    Pipeline p = Pipeline.create(options);
    PCollectionView<String> schema =
        p.apply("Schema", Create.of("schema")).apply("SchemaView", View.asSingleton());
    // The stateful DoFn's output has no consumer, as BatchAndWriteFn's has none without a
    // dead-letter directory.
    p.apply("Impulse", PeriodicImpulse.create().withInterval(Duration.millis(200)))
        .apply("Tick", ParDo.of(new Tick(schema)).withSideInputs(schema))
        .apply("Spread", Redistribute.arbitrarily())
        .apply("Key", ParDo.of(new Key()))
        .apply("ByKey", Redistribute.byKey())
        .apply("Write", ParDo.of(new Write(schema)).withSideInputs(schema));

    RunnerApi.Pipeline proto = PipelineTranslation.toProto(p);
    ListeningExecutorService executor =
        MoreExecutors.listeningDecorator(Executors.newFixedThreadPool(1));
    JobInvocation job =
        FlinkJobInvoker.create(null)
            .createJobInvocation(
                "cb-stateful-side-input",
                "none",
                executor,
                proto,
                options,
                new FlinkPipelineRunner(options, null, Collections.emptyList()));
    job.start();

    HttpClient http = HttpClient.newHttpClient();
    long deadline =
        System.currentTimeMillis() + Long.parseLong(args.length > 0 ? args[0] : "180") * 1000;
    Map<Long, Long> sizes = new TreeMap<>();
    boolean ok = false;
    String why = "the deadline passed";
    try {
      while (System.currentTimeMillis() < deadline) {
        Thread.sleep(2000);
        long[] cp = latestCheckpoint(http);
        if (cp != null && !sizes.containsKey(cp[0])) {
          sizes.put(cp[0], cp[1]);
          System.out.printf(
              "CBTEST checkpoint %d state=%d ticks=%d processed=%d fired=%d%n",
              cp[0], cp[1], TICKS.get(), PROCESSED.get(), FIRED.get());
        }
        if (JobState.Enum.FAILED.equals(job.getState())) {
          why = "the job failed";
          break;
        }
        if (sizes.containsKey(3L) && sizes.containsKey(5L)) {
          long growth = sizes.get(5L) - sizes.get(3L);
          if (growth > 16384) {
            why = "the checkpointed state grew by " + growth + " bytes from checkpoint 3 to 5";
            break;
          }
          if (PROCESSED.get() >= 200 && FIRED.get() >= 10 && TICKS.get() >= 100) {
            ok = true;
            break;
          }
        }
      }
    } finally {
      System.out.printf(
          "CBTEST %s ticks=%d processed=%d fired=%d checkpoints=%s%s%n",
          ok ? "PASS" : "FAIL",
          TICKS.get(),
          PROCESSED.get(),
          FIRED.get(),
          sizes,
          ok ? "" : ": " + why);
      job.cancel();
      executor.shutdownNow();
      System.exit(ok ? 0 : 1);
    }
  }
}
