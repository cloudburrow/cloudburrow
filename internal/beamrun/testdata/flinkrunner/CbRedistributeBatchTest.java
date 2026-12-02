/*
 * CloudBurrow's runner test (#2256) of Redistribute in a batch job on Apache
 * Beam's portable Flink runner: the streaming translator runs
 * Redistribute's composites natively and marks them native
 * (IsFlinkNativeTransform), which the batch translator does not know; there
 * they run as their expansion, as before. Every element reaches a keyed
 * stateful DoFn with a side input. Exit status 0 ("CBTEST PASS") when all
 * of them did.
 */
package org.apache.beam.runners.flink;

import java.util.Collections;
import java.util.concurrent.Executors;
import java.util.concurrent.atomic.AtomicLong;
import java.util.stream.Collectors;
import java.util.stream.LongStream;
import org.apache.beam.model.jobmanagement.v1.JobApi.JobState;
import org.apache.beam.model.pipeline.v1.RunnerApi;
import org.apache.beam.runners.jobsubmission.JobInvocation;
import org.apache.beam.sdk.Pipeline;
import org.apache.beam.sdk.coders.VarLongCoder;
import org.apache.beam.sdk.options.PipelineOptionsFactory;
import org.apache.beam.sdk.options.PortablePipelineOptions;
import org.apache.beam.sdk.state.StateSpec;
import org.apache.beam.sdk.state.StateSpecs;
import org.apache.beam.sdk.state.ValueState;
import org.apache.beam.sdk.transforms.Create;
import org.apache.beam.sdk.transforms.DoFn;
import org.apache.beam.sdk.transforms.ParDo;
import org.apache.beam.sdk.transforms.Redistribute;
import org.apache.beam.sdk.transforms.View;
import org.apache.beam.sdk.util.construction.Environments;
import org.apache.beam.sdk.util.construction.PipelineTranslation;
import org.apache.beam.sdk.values.KV;
import org.apache.beam.sdk.values.PCollectionView;
import org.apache.beam.vendor.guava.v32_1_2_jre.com.google.common.util.concurrent.ListeningExecutorService;
import org.apache.beam.vendor.guava.v32_1_2_jre.com.google.common.util.concurrent.MoreExecutors;

public class CbRedistributeBatchTest {

  static final long N = 100;
  static final AtomicLong PROCESSED = new AtomicLong();
  static final AtomicLong SUM = new AtomicLong();

  static class Key extends DoFn<Long, KV<Integer, Long>> {
    @ProcessElement
    public void process(ProcessContext c) {
      c.output(KV.of((int) (c.element() % 4), c.element()));
    }
  }

  static class Count extends DoFn<KV<Integer, Long>, String> {
    private final PCollectionView<String> side;

    @StateId("count")
    private final StateSpec<ValueState<Long>> countSpec = StateSpecs.value(VarLongCoder.of());

    Count(PCollectionView<String> side) {
      this.side = side;
    }

    @ProcessElement
    public void process(ProcessContext c, @StateId("count") ValueState<Long> count) {
      if (!"side".equals(c.sideInput(side))) {
        throw new IllegalStateException("side input: " + c.sideInput(side));
      }
      Long n = count.read();
      count.write(n == null ? 1 : n + 1);
      PROCESSED.incrementAndGet();
      SUM.addAndGet(c.element().getValue());
    }
  }

  public static void main(String[] args) throws Exception {
    FlinkPipelineOptions options =
        PipelineOptionsFactory.fromArgs("--experiments=beam_fn_api").as(FlinkPipelineOptions.class);
    options.setFlinkMaster("[local]");
    options.setStreaming(false);
    options.setParallelism(2);
    options.as(PortablePipelineOptions.class).setDefaultEnvironmentType(Environments.ENVIRONMENT_EMBEDDED);

    Pipeline p = Pipeline.create(options);
    PCollectionView<String> side = p.apply("Side", Create.of("side")).apply(View.asSingleton());
    p.apply(
            "Numbers",
            Create.of(LongStream.rangeClosed(1, N).boxed().collect(Collectors.toList())))
        .apply("Spread", Redistribute.arbitrarily())
        .apply("Key", ParDo.of(new Key()))
        .apply("ByKey", Redistribute.byKey())
        .apply("Count", ParDo.of(new Count(side)).withSideInputs(side));

    RunnerApi.Pipeline proto = PipelineTranslation.toProto(p);
    ListeningExecutorService executor =
        MoreExecutors.listeningDecorator(Executors.newFixedThreadPool(1));
    JobInvocation job =
        FlinkJobInvoker.create(null)
            .createJobInvocation(
                "cb-redistribute-batch",
                "none",
                executor,
                proto,
                options,
                new FlinkPipelineRunner(options, null, Collections.emptyList()));
    job.start();
    long deadline = System.currentTimeMillis() + 180_000;
    while (System.currentTimeMillis() < deadline
        && !JobState.Enum.DONE.equals(job.getState())
        && !JobState.Enum.FAILED.equals(job.getState())) {
      Thread.sleep(500);
    }
    boolean ok =
        JobState.Enum.DONE.equals(job.getState())
            && PROCESSED.get() == N
            && SUM.get() == N * (N + 1) / 2;
    System.out.printf(
        "CBTEST %s batch state=%s processed=%d sum=%d%n",
        ok ? "PASS" : "FAIL", job.getState(), PROCESSED.get(), SUM.get());
    executor.shutdownNow();
    System.exit(ok ? 0 : 1);
  }
}
