// CloudBurrow (internal/beamrun): a Java agent of the Flink job server's
// JVM. The job server translates a job's pipeline, and a Java job's
// coders can name the job's own classes (a schema's logical type, or a
// Java-serialized coder, holds a class of the pipeline's: Google's
// Kafka_to_BigQuery_Flex's Kafka read carries the template's
// FileAwareConsumerFactoryFn, #2266). Dataflow's service has the job's
// staged files; here the job's launcher copies them to /cb-userjava/jars
// and then writes /cb-userjava/ready (cblaunch.py), before it submits the
// job but after the job server has started, so the agent appends them to
// the job server's class path once they are all there: after its own
// jars, whose classes come first.

import java.io.File;
import java.lang.instrument.Instrumentation;
import java.util.Arrays;
import java.util.jar.JarFile;

public class CbJobJars {
  public static void premain(String args, Instrumentation inst) {
    Thread t =
        new Thread(
            () -> {
              File ready = new File("/cb-userjava/ready");
              while (!ready.exists()) {
                try {
                  Thread.sleep(100);
                } catch (InterruptedException e) {
                  return;
                }
              }
              File[] jars = new File("/cb-userjava/jars").listFiles((d, n) -> n.endsWith(".jar"));
              if (jars == null) {
                return;
              }
              Arrays.sort(jars);
              for (File j : jars) {
                try {
                  inst.appendToSystemClassLoaderSearch(new JarFile(j));
                } catch (Exception e) {
                  System.err.println("CbJobJars: " + j + ": " + e);
                }
              }
            },
            "cb-job-jars");
    t.setDaemon(true);
    t.start();
  }
}
