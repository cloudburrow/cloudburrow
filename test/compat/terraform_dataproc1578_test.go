//go:build compat

package compat

import (
	"context"
	"fmt"
	"testing"
	"time"

	dataproc "cloud.google.com/go/dataproc/v2/apiv1"
	"cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
	"google.golang.org/api/option"
)

// covers: google.cloud.dataproc.v1.ClusterController/CreateCluster, google.cloud.dataproc.v1.ClusterController/GetCluster, google.cloud.dataproc.v1.ClusterController/UpdateCluster, google.cloud.dataproc.v1.ClusterController/DeleteCluster, google.cloud.dataproc.v1.JobController/SubmitJob, google.cloud.dataproc.v1.JobController/GetJob, google.cloud.dataproc.v1.JobController/DeleteJob, google.cloud.dataproc.v1.BatchController/CreateBatch, google.cloud.dataproc.v1.BatchController/GetBatch, google.cloud.dataproc.v1.BatchController/DeleteBatch
//
// TestTerraformDataprocClusterJobAndBatch (#1578): through
// dataproc_custom_endpoint, a google_dataproc_cluster (a master and two
// workers on image 2.2), a google_dataproc_job running SparkPi from the
// examples jar on it, and a google_dataproc_batch (Serverless for Apache
// Spark) running SparkPi. The official dataproc/apiv1 clients read each:
// the cluster RUNNING with its labels and workers, the job DONE, the batch
// SUCCEEDED; the plan is clean; the cluster's labels change and it grows
// to three workers in place; the batch, the one of the three the provider
// imports, is imported again and reads back what apply wrote; destroy
// removes all three.
func TestTerraformDataprocClusterJobAndBatch(t *testing.T) {
	h, addr, project := dataprocEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Minute)
	t.Cleanup(cancel)
	opts := append(dataprocGRPC(), option.WithEndpoint(addr))
	cc, err := dataproc.NewClusterControllerClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	jc, err := dataproc.NewJobControllerClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = jc.Close() })
	bc, err := dataproc.NewBatchControllerClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bc.Close() })
	m := newTFModule(t)
	const region = "us-central1"
	suffix := dataprocSuffix(h, 20)
	cluster, jobID, batchID := "tfc-"+suffix, "tfj-"+suffix, "tfb-"+suffix
	module := func(env string, workers int) string {
		return fmt.Sprintf(`
resource "google_dataproc_cluster" "c" {
  project = %[1]q
  name    = %[2]q
  region  = %[3]q
  labels  = { env = %[6]q }
  cluster_config {
    master_config {
      num_instances = 1
      machine_type  = "n1-standard-2"
      disk_config {
        boot_disk_size_gb = 30
      }
    }
    worker_config {
      num_instances = %[7]d
      machine_type  = "n1-standard-2"
      disk_config {
        boot_disk_size_gb = 30
      }
    }
    software_config {
      image_version = "2.2"
    }
  }
}

resource "google_dataproc_job" "j" {
  project      = %[1]q
  region       = %[3]q
  force_delete = true
  reference {
    job_id = %[4]q
  }
  placement {
    cluster_name = google_dataproc_cluster.c.name
  }
  spark_config {
    main_class    = "org.apache.spark.examples.SparkPi"
    jar_file_uris = ["file:///usr/lib/spark/examples/jars/spark-examples.jar"]
    args          = ["10"]
  }
}

resource "google_dataproc_batch" "b" {
  project  = %[1]q
  batch_id = %[5]q
  location = %[3]q
  labels   = { batch = "terraform" }
  runtime_config {
    properties = { "spark.dynamicAllocation.enabled" = "false", "spark.executor.instances" = "2" }
  }
  environment_config {
    execution_config {
      ttl = "3600s"
    }
  }
  spark_batch {
    main_class    = "org.apache.spark.examples.SparkPi"
    jar_file_uris = ["file:///usr/lib/spark/examples/jars/spark-examples.jar"]
    args          = ["10"]
  }
}
`, project, cluster, region, jobID, batchID, env, workers)
	}
	readCluster := func(env string, workers int32) {
		t.Helper()
		c, err := cc.GetCluster(ctx, &dataprocpb.GetClusterRequest{ProjectId: project, Region: region, ClusterName: cluster})
		if err != nil || c.GetStatus().GetState() != dataprocpb.ClusterStatus_RUNNING || c.GetLabels()["env"] != env ||
			c.GetConfig().GetWorkerConfig().GetNumInstances() != workers || c.GetConfig().GetMasterConfig().GetMachineTypeUri() == "" {
			t.Errorf("GetCluster = %v, %v; want RUNNING, %s, %d workers", c, err, env, workers)
		}
	}
	m.write(module("dev", 2))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	readCluster("dev", 2)
	j, err := dataprocWaitJob(ctx, jc, project, region, jobID)
	if err != nil || j.GetStatus().GetState() != dataprocpb.JobStatus_DONE || j.GetPlacement().GetClusterName() != cluster || j.GetSparkJob().GetMainClass() != "org.apache.spark.examples.SparkPi" {
		t.Errorf("the job = %v, %v", j, err)
	}
	b, err := bc.GetBatch(ctx, &dataprocpb.GetBatchRequest{Name: fmt.Sprintf("projects/%s/locations/%s/batches/%s", project, region, batchID)})
	if err != nil || b.GetState() != dataprocpb.Batch_SUCCEEDED || b.GetLabels()["batch"] != "terraform" || b.GetSparkBatch().GetMainClass() != "org.apache.spark.examples.SparkPi" {
		t.Errorf("GetBatch = %v, %v; want SUCCEEDED", b, err)
	}
	m.planClean()
	m.write(module("prod", 3))
	if out := m.must("apply", "-auto-approve", "-input=false", "-no-color"); !tfInPlaceOnly(out) {
		t.Errorf("the update was not in place:\n%s", lastLines(out, 40))
	}
	readCluster("prod", 3)
	m.planClean()
	// The provider's acceptance tests' ignored attributes
	// (resource_dataproc_batch_generated_test.go, 8.12.0); the cluster and
	// the job have no importer.
	m.importVerify("google_dataproc_batch.b", fmt.Sprintf("projects/%s/locations/%s/batches/%s", project, region, batchID),
		"batch_id", "labels", "location", "runtime_config.0.properties", "terraform_labels")
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	_, err = cc.GetCluster(ctx, &dataprocpb.GetClusterRequest{ProjectId: project, Region: region, ClusterName: cluster})
	tfNotFound(t, "GetCluster", err)
	_, err = jc.GetJob(ctx, &dataprocpb.GetJobRequest{ProjectId: project, Region: region, JobId: jobID})
	tfNotFound(t, "GetJob", err)
	_, err = bc.GetBatch(ctx, &dataprocpb.GetBatchRequest{Name: fmt.Sprintf("projects/%s/locations/%s/batches/%s", project, region, batchID)})
	tfNotFound(t, "GetBatch", err)
}
