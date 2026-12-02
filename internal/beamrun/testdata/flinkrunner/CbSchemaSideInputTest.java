/*
 * CloudBurrow's runner test of SpannerIO's streaming write shape on Apache
 * Beam's portable Flink runner (#2396): a singleton side input computed by
 * a ParDo of a one-element Create that itself reads a singleton side input
 * (SpannerIO.Write's "Read information schema", which reads the dialect's
 * view), read by a streaming main input rewindowed into the global window
 * (SpannerIO.Write's "RewindowIntoGlobal" and its batching DoFns).
 *
 * It runs in the Flink job server image (internal/beamrun's
 * JobServerImage), compiled with the patched runner classes before the job
 * server's jar (internal/beamrun's TestFlinkStatefulSideInput), with
 * Beam's EMBEDDED environment. It passes (exit status 0, "CBTEST PASS")
 * once the main input's DoFn has processed elements with the schema.
 * Beam 2.78.0's runner read the schema but never wrote: the schema stage's
 * Impulse sends its final watermark while its element waits for the
 * dialect, and the operator's bundle-finished callback then made the
 * pushed-back element's timestamp (the start of time) its input watermark
 * for good, so the schema's singleton view never fired. Without the
 * dialect side input it passed.
 */
package org.apache.beam.runners.flink;

import java.util.Collections;
import java.util.concurrent.Executors;
import java.util.concurrent.atomic.AtomicLong;
import org.apache.beam.model.jobmanagement.v1.JobApi.JobState;
import org.apache.beam.model.pipeline.v1.RunnerApi;
import org.apache.beam.runners.jobsubmission.JobInvocation;
import org.apache.beam.sdk.Pipeline;
import org.apache.beam.sdk.coders.StringUtf8Coder;
import org.apache.beam.sdk.coders.VoidCoder;
import org.apache.beam.sdk.options.PipelineOptionsFactory;
import org.apache.beam.sdk.options.PortablePipelineOptions;
import org.apache.beam.sdk.transforms.Create;
import org.apache.beam.sdk.transforms.DoFn;
import org.apache.beam.sdk.transforms.ParDo;
import org.apache.beam.sdk.transforms.PeriodicImpulse;
import org.apache.beam.sdk.transforms.View;
import org.apache.beam.sdk.transforms.windowing.DefaultTrigger;
import org.apache.beam.sdk.transforms.windowing.FixedWindows;
import org.apache.beam.sdk.transforms.windowing.GlobalWindows;
import org.apache.beam.sdk.transforms.windowing.Window;
import org.apache.beam.sdk.util.construction.Environments;
import org.apache.beam.sdk.util.construction.PipelineTranslation;
import org.apache.beam.sdk.values.PCollectionView;
import org.apache.beam.vendor.guava.v32_1_2_jre.com.google.common.util.concurrent.ListeningExecutorService;
import org.apache.beam.vendor.guava.v32_1_2_jre.com.google.common.util.concurrent.MoreExecutors;
import org.joda.time.Duration;
import org.joda.time.Instant;

public class CbSchemaSideInputTest {

  static final AtomicLong SCHEMA_READS = new AtomicLong();
  static final AtomicLong WRITTEN = new AtomicLong();

  /** SpannerIO's ReadSpannerSchema: reads the dialect's view, outputs the schema. */
  static class ReadSchema extends DoFn<Void, String> {
    private final PCollectionView<String> dialect;

    ReadSchema(PCollectionView<String> dialect) {
      this.dialect = dialect;
    }

    @ProcessElement
    public void process(ProcessContext c) {
      SCHEMA_READS.incrementAndGet();
      c.output("schema of " + c.sideInput(dialect));
    }
  }

  /** SpannerIO's BatchableMutationFilterFn and WriteToSpannerFn: wait for the schema. */
  static class Write extends DoFn<Instant, String> {
    private final PCollectionView<String> schema;

    Write(PCollectionView<String> schema) {
      this.schema = schema;
    }

    @ProcessElement
    public void process(ProcessContext c) {
      if (!"schema of GOOGLE_STANDARD_SQL".equals(c.sideInput(schema))) {
        throw new IllegalStateException("side input: " + c.sideInput(schema));
      }
      WRITTEN.incrementAndGet();
      c.output(c.element().toString());
    }
  }

  public static void main(String[] args) throws Exception {
    FlinkPipelineOptions options =
        PipelineOptionsFactory.fromArgs("--experiments=beam_fn_api").as(FlinkPipelineOptions.class);
    options.setFlinkMaster("[local]");
    options.setStreaming(true);
    options.setParallelism(2);
    options.setMaxParallelism(2);
    // As internal/beamrun's launcher runs a streaming job (cblaunch.py options_struct).
    options.setCheckpointingInterval(10000L);
    options.setFinishBundleBeforeCheckpointing(true);
    options.as(PortablePipelineOptions.class).setDefaultEnvironmentType(Environments.ENVIRONMENT_EMBEDDED);

    Pipeline p = Pipeline.create(options);
    // SpannerIO.Write.expand, Beam 2.78.0.
    PCollectionView<String> dialect =
        p.apply("CreateDialect", Create.of("GOOGLE_STANDARD_SQL"))
            .apply("As PCollectionView", View.asSingleton());
    PCollectionView<String> schema =
        p.apply("Create seed", Create.of((Void) null).withCoder(VoidCoder.of()))
            .apply("Read information schema", ParDo.of(new ReadSchema(dialect)).withSideInputs(dialect))
            .setCoder(StringUtf8Coder.of())
            .apply("Schema View", View.asSingleton());
    p.apply("Impulse", PeriodicImpulse.create().withInterval(Duration.millis(200)))
        .apply("Window", Window.into(FixedWindows.of(Duration.standardSeconds(5))))
        .apply(
            "RewindowIntoGlobal",
            Window.<Instant>into(new GlobalWindows())
                .triggering(DefaultTrigger.of())
                .discardingFiredPanes())
        .apply("Write", ParDo.of(new Write(schema)).withSideInputs(schema));

    RunnerApi.Pipeline proto = PipelineTranslation.toProto(p);
    ListeningExecutorService executor =
        MoreExecutors.listeningDecorator(Executors.newFixedThreadPool(1));
    JobInvocation job =
        FlinkJobInvoker.create(null)
            .createJobInvocation(
                "cb-schema-side-input",
                "none",
                executor,
                proto,
                options,
                new FlinkPipelineRunner(options, null, Collections.emptyList()));
    job.start();

    long deadline =
        System.currentTimeMillis() + Long.parseLong(args.length > 0 ? args[0] : "120") * 1000;
    boolean ok = false;
    String why = "the deadline passed";
    try {
      long last = -1;
      while (System.currentTimeMillis() < deadline) {
        Thread.sleep(2000);
        if (WRITTEN.get() != last) {
          last = WRITTEN.get();
          System.out.printf("CBTEST schemaReads=%d written=%d%n", SCHEMA_READS.get(), last);
        }
        if (JobState.Enum.FAILED.equals(job.getState())) {
          why = "the job failed";
          break;
        }
        if (WRITTEN.get() >= 20) {
          ok = true;
          break;
        }
      }
    } finally {
      System.out.printf(
          "CBTEST %s schemaReads=%d written=%d%s%n",
          ok ? "PASS" : "FAIL",
          SCHEMA_READS.get(),
          WRITTEN.get(),
          ok ? "" : ": " + why);
      job.cancel();
      executor.shutdownNow();
      System.exit(ok ? 0 : 1);
    }
  }
}
