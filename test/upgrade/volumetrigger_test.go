//go:build upgrade

package upgrade

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	eventarc "cloud.google.com/go/eventarc/apiv1"
	"cloud.google.com/go/eventarc/apiv1/eventarcpb"
	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/api/iterator"
)

// A Cloud Run service with a Cloud Storage volume, and an Eventarc trigger
// that delivers to it, across the upgrade (#3443). Before #3413 the
// volume's mounter read the bucket anonymously and the trigger's push
// subscription carried no OIDC token, both of which this release refuses:
// `up` gives the mounter its workloads' account, and `state load` gives the
// archived subscription a new trigger's token. The user does nothing: no
// redeploy, no new revision, no change to the subscription.
//
// Triggers, and Pub/Sub, are held in memory by every release so far, so a
// stop loses them in the older release itself, upgrade or not. What an
// older release's trigger leaves is its subscription in the archive, which
// serves the trigger of the same name once that is made again. So the
// trigger is made again here before the archive is loaded, which replaces
// its subscription with the older one, and the check wants that one alone.
//
// It runs in the alloydb part, which has the most room (docs/ci.md). The
// service runs testdata/eventprobe, whose /store/NAME is a file of the
// volume, so what is read and written there is the bucket's.

const (
	volumeService = "upgrade-volume"
	volumeImage   = "dev.local/cloudburrow-eventprobe:upgrade"
	volumeTrigger = "upgrade-trigger"
	volumeTopic   = "upgrade-trigger"
)

func (in runIdentityInstance) volumeServiceName() string {
	return "projects/" + in.project + "/locations/" + runIdentityRegion + "/services/" + volumeService
}

func (in runIdentityInstance) volumeBucket() string { return in.project + "-upgrade-volume" }

func (in runIdentityInstance) pubsub(ctx context.Context, t *testing.T) (*pubsub.Client, error) {
	return pubsub.NewClient(ctx, in.project, in.env.grpcOpts(t, in.env.need(t, "PUBSUB_EMULATOR_HOST"))...)
}

// seedVolumeTrigger makes the bucket, the service that mounts it and the
// trigger with the older release, sees each work, and returns the
// service's revision and the trigger's subscription.
func (in runIdentityInstance) seedVolumeTrigger(ctx context.Context, t *testing.T) (revision, subscription string, err error) {
	t.Helper()
	sc := in.storage(ctx, t)
	defer sc.Close()
	if err := sc.Bucket(in.volumeBucket()).Create(ctx, in.project, nil); err != nil {
		return "", "", fmt.Errorf("create the bucket: %w", err)
	}
	w := sc.Bucket(in.volumeBucket()).Object("in.txt").NewWriter(ctx)
	_, _ = io.WriteString(w, "from the bucket")
	if err := w.Close(); err != nil {
		return "", "", fmt.Errorf("write the bucket's object: %w", err)
	}
	in.loadProbeImage(ctx, t, "eventprobe", volumeImage)
	c := in.runClient(ctx, t)
	defer c.Close()
	op, err := c.CreateService(ctx, &runpb.CreateServiceRequest{Parent: "projects/" + in.project + "/locations/" + runIdentityRegion,
		ServiceId: volumeService, Service: &runpb.Service{Template: &runpb.RevisionTemplate{
			ServiceAccount: "upgrade-volume@" + in.project + ".iam.gserviceaccount.com",
			// Kept running, so its pod is on the older mount when the
			// upgrade replaces it.
			Scaling: &runpb.RevisionScaling{MinInstanceCount: 1},
			Volumes: []*runpb.Volume{{Name: "data", VolumeType: &runpb.Volume_Gcs{Gcs: &runpb.GCSVolumeSource{Bucket: in.volumeBucket()}}}},
			Containers: []*runpb.Container{{Image: volumeImage,
				Env:          []*runpb.EnvVar{{Name: "PROBE_DIR", Values: &runpb.EnvVar_Value{Value: "/mnt/data"}}},
				VolumeMounts: []*runpb.VolumeMount{{Name: "data", MountPath: "/mnt/data"}}}}}}})
	if err != nil {
		return "", "", fmt.Errorf("CreateService: %w", err)
	}
	svc, err := op.Wait(ctx)
	if err != nil {
		return "", "", fmt.Errorf("the service never became ready: %w", err)
	}
	if err := in.checkVolume(ctx, t, svc.GetUri(), "older.txt", time.Minute); err != nil {
		return "", "", err
	}
	if subscription, err = in.createTrigger(ctx, t); err != nil {
		return "", "", err
	}
	if err := in.checkTrigger(ctx, t, "older release"); err != nil {
		return "", "", err
	}
	return fullRevision(in.volumeServiceName(), svc.GetLatestReadyRevision()), subscription, nil
}

// createTrigger makes the topic and the trigger, whose events go to
// /store/event.json, and returns the trigger's subscription.
func (in runIdentityInstance) createTrigger(ctx context.Context, t *testing.T) (string, error) {
	t.Helper()
	pc, err := in.pubsub(ctx, t)
	if err != nil {
		return "", err
	}
	defer pc.Close()
	topic := "projects/" + in.project + "/topics/" + volumeTopic
	if _, err := pc.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: topic}); err != nil {
		return "", fmt.Errorf("create the topic: %w", err)
	}
	ec, err := eventarc.NewClient(ctx, in.env.grpcOpts(t, in.env.need(t, "CLOUDBURROW_RUN_ENDPOINT"))...)
	if err != nil {
		return "", err
	}
	defer ec.Close()
	op, err := ec.CreateTrigger(ctx, &eventarcpb.CreateTriggerRequest{Parent: "projects/" + in.project + "/locations/" + runIdentityRegion,
		TriggerId: volumeTrigger, Trigger: &eventarcpb.Trigger{
			EventFilters: []*eventarcpb.EventFilter{{Attribute: "type", Value: "google.cloud.pubsub.topic.v1.messagePublished"}},
			Transport:    &eventarcpb.Transport{Intermediary: &eventarcpb.Transport_Pubsub{Pubsub: &eventarcpb.Pubsub{Topic: topic}}},
			Destination: &eventarcpb.Destination{Descriptor_: &eventarcpb.Destination_CloudRun{CloudRun: &eventarcpb.CloudRun{
				Service: volumeService, Region: runIdentityRegion, Path: "/store/event.json"}}}}})
	if err != nil {
		return "", fmt.Errorf("CreateTrigger: %w", err)
	}
	tr, err := op.Wait(ctx)
	if err != nil {
		return "", fmt.Errorf("CreateTrigger: %w", err)
	}
	return tr.GetTransport().GetPubsub().GetSubscription(), nil
}

// checkVolume reads the bucket's object through the service's volume, and
// writes the object name through it.
func (in runIdentityInstance) checkVolume(ctx context.Context, t *testing.T, uri, name string, within time.Duration) error {
	t.Helper()
	is := func(want string) func(string) bool { return func(b string) bool { return b == want } }
	if _, err := in.request(ctx, http.MethodGet, uri, "/store/in.txt", "", within, is("from the bucket")); err != nil {
		return fmt.Errorf("read the bucket through the volume: %w", err)
	}
	if _, err := in.request(ctx, http.MethodPost, uri, "/store/"+name, "through the volume", within, is("through the volume")); err != nil {
		return fmt.Errorf("write the bucket through the volume: %w", err)
	}
	return in.awaitObject(ctx, t, name, "through the volume", 30*time.Second)
}

// awaitObject waits until the bucket's object name holds want.
func (in runIdentityInstance) awaitObject(ctx context.Context, t *testing.T, name, want string, within time.Duration) error {
	t.Helper()
	sc := in.storage(ctx, t)
	defer sc.Close()
	last := ""
	for deadline := time.Now().Add(within); ; time.Sleep(time.Second) {
		r, err := sc.Bucket(in.volumeBucket()).Object(name).NewReader(ctx)
		if err == nil {
			b, rerr := io.ReadAll(r)
			_ = r.Close()
			if last = string(b); rerr == nil && strings.Contains(last, want) {
				return nil
			}
		} else {
			last = err.Error()
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return fmt.Errorf("the bucket's %s is %q, want it to hold %q", name, last, want)
		}
	}
}

// checkTrigger publishes text and waits for the event the trigger
// delivers, which the service keeps in the bucket.
func (in runIdentityInstance) checkTrigger(ctx context.Context, t *testing.T, text string) error {
	t.Helper()
	pc, err := in.pubsub(ctx, t)
	if err != nil {
		return err
	}
	defer pc.Close()
	pub := pc.Publisher(volumeTopic)
	defer pub.Stop()
	if _, err := pub.Publish(ctx, &pubsub.Message{Data: []byte(text)}).Get(ctx); err != nil {
		return fmt.Errorf("publish: %w", err)
	}
	if err := in.awaitObject(ctx, t, "event.json", base64.StdEncoding.EncodeToString([]byte(text)), time.Minute); err != nil {
		return fmt.Errorf("the trigger's event did not reach the service: %w", err)
	}
	return nil
}

// verifyVolume checks the service after the upgrade: the older release's
// revision, reading and writing the bucket. up replaces the mounter and
// starts the service's instance again after it returns.
func (in runIdentityInstance) verifyVolume(ctx context.Context, t *testing.T, revision string) error {
	t.Helper()
	c := in.runClient(ctx, t)
	defer c.Close()
	svc, err := sameRevision(ctx, c, in.volumeServiceName(), revision)
	if err != nil {
		return err
	}
	start := time.Now()
	if err := in.checkVolume(ctx, t, svc.GetUri(), "newer.txt", 3*time.Minute); err != nil {
		return err
	}
	t.Logf("the volume works %s after up", time.Since(start).Round(time.Second))
	_, err = sameRevision(ctx, c, in.volumeServiceName(), revision)
	return err
}

// verifyTrigger checks, once the older archive is loaded, that the topic's
// one subscription is the older release's, that it now has an OIDC token,
// and that an event it pushes reaches the service.
func (in runIdentityInstance) verifyTrigger(ctx context.Context, t *testing.T, subscription string) error {
	t.Helper()
	pc, err := in.pubsub(ctx, t)
	if err != nil {
		return err
	}
	defer pc.Close()
	var subs []string
	it := pc.TopicAdminClient.ListTopicSubscriptions(ctx, &pubsubpb.ListTopicSubscriptionsRequest{
		Topic: "projects/" + in.project + "/topics/" + volumeTopic})
	for {
		s, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return fmt.Errorf("list the topic's subscriptions: %w", err)
		}
		subs = append(subs, s)
	}
	if len(subs) != 1 || subs[0] != subscription {
		return fmt.Errorf("the topic's subscriptions are %q, want the older release's %s alone", subs, subscription)
	}
	s, err := pc.SubscriptionAdminClient.GetSubscription(ctx, &pubsubpb.GetSubscriptionRequest{Subscription: subscription})
	if err != nil {
		return err
	}
	if s.GetPushConfig().GetOidcToken() == nil {
		return fmt.Errorf("the older release's subscription carries no OIDC token: %v", s.GetPushConfig())
	}
	return in.checkTrigger(ctx, t, "this release")
}
