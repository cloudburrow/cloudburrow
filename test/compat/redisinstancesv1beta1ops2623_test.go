//go:build compat

package compat

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	redispb "cloud.google.com/go/redis/apiv1/redispb"
	redisbeta "cloud.google.com/go/redis/apiv1beta1"
	redisbetapb "cloud.google.com/go/redis/apiv1beta1/redispb"
	"github.com/redis/go-redis/v9"
	"google.golang.org/api/option"
	"google.golang.org/genproto/googleapis/type/dayofweek"
	"google.golang.org/genproto/googleapis/type/timeofday"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// covers: google.cloud.redis.v1beta1.CloudRedis/ExportInstance, google.cloud.redis.v1beta1.CloudRedis/ImportInstance, google.cloud.redis.v1beta1.CloudRedis/FailoverInstance, google.cloud.redis.v1beta1.CloudRedis/UpgradeInstance, google.cloud.redis.v1beta1.CloudRedis/RescheduleMaintenance
//
// TestRedisInstanceOperationsV1Beta1 (#2623), in the memorystore shard:
// Google's gRPC client of google.cloud.redis.v1beta1
// (cloud.google.com/go/redis/apiv1beta1) drives the five instance
// operations v1beta1 shares with v1 on one STANDARD_HA REDIS_6_X instance
// with a Sunday 03:00 UTC maintenance window, each waited on with the
// client's own Wait (which unmarshals v1beta1's Instance):
//   - ExportInstance writes an RDB file to a gs:// object; ImportInstance of
//     it, after changes, overwrites the data (a key set since is gone, a
//     changed one is back); a missing object fails the import NOT_FOUND;
//   - FailoverInstance (LIMITED_DATA_LOSS) moves the primary to the
//     alternative zone, the endpoint and the key kept;
//   - UpgradeInstance to REDIS_7_0 runs Redis 7.0 with the key kept; an
//     upgrade to the version it runs is INVALID_ARGUMENT ("you can't
//     downgrade", docs.cloud.google.com/memorystore/docs/redis/upgrade-redis-version);
//   - RescheduleMaintenance is FAILED_PRECONDITION with nothing scheduled;
//     once an event is scheduled (CloudBurrow's control endpoint),
//     SPECIFIC_TIME past schedule_deadline_time is INVALID_ARGUMENT and a
//     time two days on moves maintenance_schedule.start_time there.
func TestRedisInstanceOperationsV1Beta1(t *testing.T) {
	h := New(t)
	v1, project := memorystoreAdminClient(t, h) // skips without the admin API
	endpoint := h.Endpoint(EnvMemorystoreAdmin)
	if endpoint == "" {
		t.Skip("no Memorystore admin endpoint")
	}
	sc := instanceStorage(t, h)
	bh := bucket(t, h, sc)
	c, err := redisbeta.NewCloudRedisClient(h.Context(), option.WithEndpoint(endpoint), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	id := fmt.Sprintf("ibops-%d", time.Now().UnixNano()%1e8)
	parent := "projects/" + project + "/locations/us-central1"
	name := parent + "/instances/" + id
	t.Cleanup(func() {
		if op, err := v1.DeleteInstance(context.Background(), &redispb.DeleteInstanceRequest{Name: name}); err == nil {
			_ = waitLRODone(context.Background(), op)
		}
	})
	op, err := c.CreateInstance(ctx, &redisbetapb.CreateInstanceRequest{Parent: parent, InstanceId: id, Instance: &redisbetapb.Instance{
		Tier: redisbetapb.Instance_STANDARD_HA, MemorySizeGb: 5, RedisVersion: "REDIS_6_X",
		LocationId: "us-central1-a", AlternativeLocationId: "us-central1-c",
		MaintenancePolicy: &redisbetapb.MaintenancePolicy{WeeklyMaintenanceWindow: []*redisbetapb.WeeklyMaintenanceWindow{
			{Day: dayofweek.DayOfWeek_SUNDAY, StartTime: &timeofday.TimeOfDay{Hours: 3}}}}}})
	if err != nil {
		t.Fatalf("v1beta1 CreateInstance: %v", err)
	}
	inst, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("v1beta1 CreateInstance operation: %v", err)
	}
	at := func(i *redisbetapb.Instance) *redis.Client {
		return redis.NewClient(&redis.Options{Addr: net.JoinHostPort(i.GetHost(), strconv.Itoa(int(i.GetPort())))})
	}
	rc := at(inst)
	defer rc.Close()
	if err := rc.Set(ctx, "k", "v1", 0).Err(); err != nil {
		t.Fatalf("SET k: %v", err)
	}

	// Export, change, import back.
	uri := "gs://" + bh.BucketName() + "/beta/cache.rdb"
	eop, err := c.ExportInstance(ctx, &redisbetapb.ExportInstanceRequest{Name: name,
		OutputConfig: &redisbetapb.OutputConfig{Destination: &redisbetapb.OutputConfig_GcsDestination{GcsDestination: &redisbetapb.GcsDestination{Uri: uri}}}})
	if err != nil {
		t.Fatalf("v1beta1 ExportInstance: %v", err)
	}
	if _, err := eop.Wait(ctx); err != nil {
		t.Fatalf("v1beta1 ExportInstance operation: %v", err)
	}
	r, err := bh.Object("beta/cache.rdb").NewReader(ctx)
	if err != nil {
		t.Fatalf("read the exported object: %v", err)
	}
	rdb, _ := io.ReadAll(r)
	r.Close()
	if !bytes.HasPrefix(rdb, []byte("REDIS00")) {
		t.Fatalf("the exported object starts %q, not an RDB header", rdb[:min(len(rdb), 9)])
	}
	rc.Set(ctx, "k", "changed", 0)
	rc.Set(ctx, "new", "1", 0)
	importFromURI := func(u string) error {
		iop, err := c.ImportInstance(ctx, &redisbetapb.ImportInstanceRequest{Name: name,
			InputConfig: &redisbetapb.InputConfig{Source: &redisbetapb.InputConfig_GcsSource{GcsSource: &redisbetapb.GcsSource{Uri: u}}}})
		if err != nil {
			return err
		}
		_, err = iop.Wait(ctx)
		return err
	}
	if err := importFromURI(uri); err != nil {
		t.Fatalf("v1beta1 ImportInstance: %v", err)
	}
	eventuallyTrue(t, "the import restores k", func() bool { v, err := rc.Get(ctx, "k").Result(); return err == nil && v == "v1" })
	if n, _ := rc.Exists(ctx, "new").Result(); n != 0 {
		t.Error("after the v1beta1 import a key set since the export is still there")
	}
	wantRedisCode(t, "v1beta1 ImportInstance of a missing object", importFromURI("gs://"+bh.BucketName()+"/no-such.rdb"), codes.NotFound)

	// Failover.
	// Right after the import the replica is resyncing, and
	// LIMITED_DATA_LOSS refuses to fail over while it cannot check the
	// replica's offset ("Limited data loss ... the failover is aborted",
	// docs.cloud.google.com/memorystore/docs/redis/manual-failover), so it
	// is asked again until the replica has caught up.
	var after *redisbetapb.Instance
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(2 * time.Second) {
		fop, err := c.FailoverInstance(ctx, &redisbetapb.FailoverInstanceRequest{Name: name, DataProtectionMode: redisbetapb.FailoverInstanceRequest_LIMITED_DATA_LOSS})
		if err != nil {
			t.Fatalf("v1beta1 FailoverInstance: %v", err)
		}
		if after, err = fop.Wait(ctx); err == nil {
			break
		}
		t.Logf("v1beta1 FailoverInstance operation: %v", err)
		if time.Now().After(deadline) {
			t.Fatalf("v1beta1 FailoverInstance operation: %v", err)
		}
	}
	if after.GetCurrentLocationId() != "us-central1-c" || after.GetHost() != inst.GetHost() || after.GetPort() != inst.GetPort() ||
		after.GetState() != redisbetapb.Instance_READY {
		t.Errorf("after the v1beta1 failover: current_location_id %s, endpoint %s:%d, state %s", after.GetCurrentLocationId(), after.GetHost(), after.GetPort(), after.GetState())
	}
	next := at(after)
	defer next.Close()
	eventuallyTrue(t, "the new primary has k and takes writes", func() bool {
		v, err := next.Get(ctx, "k").Result()
		return err == nil && v == "v1" && next.Set(ctx, "k2", "v2", 0).Err() == nil
	})

	// Upgrade.
	_, err = c.UpgradeInstance(ctx, &redisbetapb.UpgradeInstanceRequest{Name: name, RedisVersion: "REDIS_6_X"})
	wantRedisCode(t, "v1beta1 UpgradeInstance to the version it runs", err, codes.InvalidArgument)
	uop, err := c.UpgradeInstance(ctx, &redisbetapb.UpgradeInstanceRequest{Name: name, RedisVersion: "REDIS_7_0"})
	if err != nil {
		t.Fatalf("v1beta1 UpgradeInstance: %v", err)
	}
	up, err := uop.Wait(ctx)
	if err != nil {
		t.Fatalf("v1beta1 UpgradeInstance operation: %v", err)
	}
	if up.GetRedisVersion() != "REDIS_7_0" || up.GetState() != redisbetapb.Instance_READY {
		t.Errorf("after the v1beta1 upgrade: redis_version %s, state %s", up.GetRedisVersion(), up.GetState())
	}
	urc := at(up)
	defer urc.Close()
	eventuallyTrue(t, "the upgraded server runs Redis 7.0 with k", func() bool {
		info, err := urc.Info(ctx, "server").Result()
		v, gerr := urc.Get(ctx, "k").Result()
		return err == nil && bytes.Contains([]byte(info), []byte("redis_version:7.0.")) && gerr == nil && v == "v1"
	})

	// Reschedule maintenance.
	resched := func(typ redisbetapb.RescheduleMaintenanceRequest_RescheduleType, when time.Time) error {
		req := &redisbetapb.RescheduleMaintenanceRequest{Name: name, RescheduleType: typ}
		if !when.IsZero() {
			req.ScheduleTime = timestamppb.New(when)
		}
		op, err := c.RescheduleMaintenance(ctx, req)
		if err != nil {
			return err
		}
		_, err = op.Wait(ctx)
		return err
	}
	wantRedisCode(t, "v1beta1 RescheduleMaintenance with nothing scheduled", resched(redisbetapb.RescheduleMaintenanceRequest_NEXT_AVAILABLE_WINDOW, time.Time{}), codes.FailedPrecondition)
	scheduleRedisMaintenance(t, h, name, time.Time{})
	got, err := c.GetInstance(ctx, &redisbetapb.GetInstanceRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	ms := got.GetMaintenanceSchedule()
	orig := ms.GetStartTime().AsTime()
	if orig.Weekday() != time.Sunday || orig.Hour() != 3 || !ms.GetCanReschedule() || !ms.GetScheduleDeadlineTime().AsTime().Equal(orig.Add(7*24*time.Hour)) {
		t.Fatalf("v1beta1 maintenance_schedule = %v; want a Sunday 03:00 UTC, reschedulable, a deadline a week on", ms)
	}
	wantRedisCode(t, "v1beta1 SPECIFIC_TIME past the deadline", resched(redisbetapb.RescheduleMaintenanceRequest_SPECIFIC_TIME, orig.Add(8*24*time.Hour)), codes.InvalidArgument)
	when := orig.Add(2 * 24 * time.Hour)
	if err := resched(redisbetapb.RescheduleMaintenanceRequest_SPECIFIC_TIME, when); err != nil {
		t.Fatalf("v1beta1 RescheduleMaintenance SPECIFIC_TIME: %v", err)
	}
	if got, err := c.GetInstance(ctx, &redisbetapb.GetInstanceRequest{Name: name}); err != nil || !got.GetMaintenanceSchedule().GetStartTime().AsTime().Equal(when) {
		t.Errorf("after the v1beta1 reschedule, maintenance_schedule = %v, %v; want start %s", got.GetMaintenanceSchedule(), err, when)
	}
}
