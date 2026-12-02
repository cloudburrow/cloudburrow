// CloudBurrow (internal/beamrun, #2266): a Dataflow job's Java worker
// pool, Beam's ExternalWorkerService with pipeline options of each
// worker's own. Beam's pool starts each SDK harness (FnHarness.main) in a
// thread of its JVM with the one PipelineOptions it parsed at start, and
// FnHarness sets the harness's executor on those options
// (ExecutorOptions.setScheduledExecutorService) and shuts it down when the
// harness ends: so the harness of a stage that ended shut down the
// executor of the others' I/O, which read it from the same options
// (BigQueryIO's streaming inserts, GcsOptions.getExecutorService:
// RejectedExecutionException, Google's Avro_to_Spanner_Data_Validator
// failed). On Dataflow each worker's harness has its own process, and
// options; here each StartWorker parses PIPELINE_OPTIONS anew for a
// fresh ExternalWorkerService, which starts the harness with them.

import org.apache.beam.fn.harness.ExternalWorkerService;
import org.apache.beam.model.fnexecution.v1.BeamFnApi.StartWorkerRequest;
import org.apache.beam.model.fnexecution.v1.BeamFnApi.StartWorkerResponse;
import org.apache.beam.model.fnexecution.v1.BeamFnApi.StopWorkerRequest;
import org.apache.beam.model.fnexecution.v1.BeamFnApi.StopWorkerResponse;
import org.apache.beam.model.fnexecution.v1.BeamFnExternalWorkerPoolGrpc.BeamFnExternalWorkerPoolImplBase;
import org.apache.beam.model.pipeline.v1.Endpoints;
import org.apache.beam.sdk.fn.server.FnService;
import org.apache.beam.sdk.fn.server.GrpcFnServer;
import org.apache.beam.sdk.fn.server.ServerFactory;
import org.apache.beam.sdk.options.PipelineOptions;
import org.apache.beam.sdk.options.PortablePipelineOptions;
import org.apache.beam.sdk.util.construction.Environments;
import org.apache.beam.sdk.util.construction.PipelineOptionsTranslation;
import org.apache.beam.vendor.grpc.v1p69p0.io.grpc.stub.StreamObserver;

public class CbWorkerService extends BeamFnExternalWorkerPoolImplBase implements FnService {
  private final String optionsJson;

  CbWorkerService(String optionsJson) {
    this.optionsJson = optionsJson;
  }

  @Override
  public void startWorker(StartWorkerRequest request, StreamObserver<StartWorkerResponse> responseObserver) {
    PipelineOptions options = PipelineOptionsTranslation.fromJson(optionsJson);
    new ExternalWorkerService(options).startWorker(request, responseObserver);
  }

  @Override
  public void stopWorker(StopWorkerRequest request, StreamObserver<StopWorkerResponse> responseObserver) {
    // Thread based workers end when their control stream does, as Beam's.
    responseObserver.onNext(StopWorkerResponse.newBuilder().build());
    responseObserver.onCompleted();
  }

  @Override
  public void close() {}

  public static void main(String[] args) throws Exception {
    String json = System.getenv("PIPELINE_OPTIONS");
    if (json == null) {
      throw new IllegalArgumentException("No pipeline options provided in environment variables PIPELINE_OPTIONS");
    }
    PipelineOptions options = PipelineOptionsTranslation.fromJson(json);
    String address = Environments.getExternalServiceAddress(options.as(PortablePipelineOptions.class));
    CbWorkerService service = new CbWorkerService(json);
    ServerFactory factory = ServerFactory.createDefault();
    GrpcFnServer<CbWorkerService> server = address.isEmpty()
        ? GrpcFnServer.allocatePortAndCreateFor(service, factory)
        : GrpcFnServer.create(service, Endpoints.ApiServiceDescriptor.newBuilder().setUrl(address).build(), factory);
    System.err.println("CloudBurrow worker pool started at " + server.getApiServiceDescriptor().getUrl());
    Thread.sleep(Long.MAX_VALUE);
  }
}
