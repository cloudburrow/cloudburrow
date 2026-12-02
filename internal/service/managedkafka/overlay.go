package managedkafka

import (
	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/cloudburrow/cloudburrow/internal/transport/rest"
)

// The REST discovery document of managedkafka v1 (gcloud 593.0.0's
// generated client, read 2026-12-01) publishes fields no
// google.cloud.managedkafka.v1 proto carries yet (googleapis master and
// cloud.google.com/go/managedkafka v1.3.1 alike): Cluster.bootstrapAddress,
// kafkaVersion, brokerDetails and updateOptions, and GetCluster's view.
// The JSON API serves them through an overlay (rest.Overlay, #1788); gRPC
// clients see the proto as published. Round 2 adds TaskRetryPolicy's
// taskRetryDisabled, which gcloud's connectors create and update send.
const (
	fieldBootstrapAddress = "bootstrap_address"
	fieldKafkaVersion     = "kafka_version"
	fieldBrokerDetails    = "broker_details"
	fieldUpdateOptions    = "update_options"
	fieldView             = "view"
	fieldTaskRetryOff     = "task_retry_disabled"
	// Round 4 (public.go): public clusters and the brokers' disk.
	fieldPublicCluster     = "public_cluster_config"
	fieldBrokerCapacity    = "broker_capacity_config"
	fieldEffectiveCapacity = "effective_capacity_config"
	fieldPublicDetails     = "public_cluster_details"

	// The overlay's own field numbers (Google's are unpublished).
	numBootstrapAddress = 1001
	numKafkaVersion     = 1002
	numBrokerDetails    = 1003
	numUpdateOptions    = 1004
	numView             = 1001
	numTaskRetryOff     = 1001
	numPublicCluster    = 1001
	numBrokerCapacity   = 1005
	numEffective        = 1006
	numPublicDetails    = 1007

	// ClusterView's values.
	clusterViewBasic = 1
	clusterViewFull  = 2
)

var overlay = rest.MustOverlay("google.cloud.managedkafka.v1", addDiscoveryFields)

func addDiscoveryFields(f *descriptorpb.FileDescriptorProto) {
	opt := descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum()
	field := func(name, json string, num int32, typ descriptorpb.FieldDescriptorProto_Type, typeName string) *descriptorpb.FieldDescriptorProto {
		fd := &descriptorpb.FieldDescriptorProto{Name: proto.String(name), JsonName: proto.String(json),
			Number: proto.Int32(num), Label: opt, Type: typ.Enum()}
		if typeName != "" {
			fd.TypeName = proto.String(typeName)
		}
		return fd
	}
	for _, m := range f.GetMessageType() {
		has := map[string]bool{}
		for _, fd := range m.GetField() {
			has[fd.GetName()] = true
		}
		switch m.GetName() {
		case "ConnectCluster":
			// DETACHED (4), which the discovery document publishes and the
			// v1 proto does not yet (#2358 round 3).
			for _, e := range m.GetEnumType() {
				found := false
				for _, v := range e.GetValue() {
					found = found || v.GetNumber() == 4
				}
				if e.GetName() == "State" && !found {
					e.Value = append(e.Value, &descriptorpb.EnumValueDescriptorProto{Name: proto.String("DETACHED"), Number: proto.Int32(4)})
				}
			}
		case "Cluster":
			for _, e := range m.GetEnumType() {
				if e.GetName() != "State" {
					continue
				}
				found := false
				for _, v := range e.GetValue() {
					found = found || v.GetNumber() == 4
				}
				if !found {
					e.Value = append(e.Value, &descriptorpb.EnumValueDescriptorProto{Name: proto.String("UPDATING"), Number: proto.Int32(4)})
				}
			}
			if !has[fieldBootstrapAddress] {
				m.Field = append(m.Field, field(fieldBootstrapAddress, "bootstrapAddress", numBootstrapAddress, descriptorpb.FieldDescriptorProto_TYPE_STRING, ""))
			}
			if !has[fieldKafkaVersion] {
				m.Field = append(m.Field, field(fieldKafkaVersion, "kafkaVersion", numKafkaVersion, descriptorpb.FieldDescriptorProto_TYPE_STRING, ""))
			}
			if !has[fieldBrokerDetails] {
				bd := field(fieldBrokerDetails, "brokerDetails", numBrokerDetails, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, ".google.cloud.managedkafka.v1.BrokerDetails")
				bd.Label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
				m.Field = append(m.Field, bd)
				f.MessageType = append(f.MessageType, &descriptorpb.DescriptorProto{Name: proto.String("BrokerDetails"),
					Field: []*descriptorpb.FieldDescriptorProto{
						field("broker_index", "brokerIndex", 1, descriptorpb.FieldDescriptorProto_TYPE_INT64, ""),
						field("node_id", "nodeId", 2, descriptorpb.FieldDescriptorProto_TYPE_INT64, ""),
						field("rack", "rack", 3, descriptorpb.FieldDescriptorProto_TYPE_STRING, ""),
					}})
			}
			if !has[fieldBrokerCapacity] {
				m.Field = append(m.Field,
					field(fieldBrokerCapacity, "brokerCapacityConfig", numBrokerCapacity, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, ".google.cloud.managedkafka.v1.BrokerCapacityConfig"),
					field(fieldEffectiveCapacity, "effectiveCapacityConfig", numEffective, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, ".google.cloud.managedkafka.v1.EffectiveCapacityConfig"),
					field(fieldPublicDetails, "publicClusterDetails", numPublicDetails, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, ".google.cloud.managedkafka.v1.PublicClusterDetails"))
				records := field("discovery_dns_records", "discoveryDnsRecords", 1, descriptorpb.FieldDescriptorProto_TYPE_STRING, "")
				records.Label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
				ips := field("external_ip_addresses", "externalIpAddresses", 2, descriptorpb.FieldDescriptorProto_TYPE_STRING, "")
				ips.Label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
				f.MessageType = append(f.MessageType,
					&descriptorpb.DescriptorProto{Name: proto.String("BrokerCapacityConfig"), Field: []*descriptorpb.FieldDescriptorProto{
						field("disk_size_gb", "diskSizeGb", 1, descriptorpb.FieldDescriptorProto_TYPE_INT64, ""),
						field("disk_size_gib", "diskSizeGib", 2, descriptorpb.FieldDescriptorProto_TYPE_INT64, ""),
					}},
					&descriptorpb.DescriptorProto{Name: proto.String("EffectiveCapacityConfig"), Field: []*descriptorpb.FieldDescriptorProto{
						field("broker_count", "brokerCount", 1, descriptorpb.FieldDescriptorProto_TYPE_INT64, ""),
						field("broker_disk_size_gb", "brokerDiskSizeGb", 2, descriptorpb.FieldDescriptorProto_TYPE_INT64, ""),
						field("broker_disk_size_gib", "brokerDiskSizeGib", 3, descriptorpb.FieldDescriptorProto_TYPE_INT64, ""),
					}},
					&descriptorpb.DescriptorProto{Name: proto.String("PublicClusterDetails"), Field: []*descriptorpb.FieldDescriptorProto{records, ips}})
			}
			if !has[fieldUpdateOptions] {
				m.Field = append(m.Field, field(fieldUpdateOptions, "updateOptions", numUpdateOptions, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, ".google.cloud.managedkafka.v1.UpdateOptions"))
				f.MessageType = append(f.MessageType, &descriptorpb.DescriptorProto{Name: proto.String("UpdateOptions"),
					Field: []*descriptorpb.FieldDescriptorProto{
						field("allow_broker_downscale_on_cluster_upscale", "allowBrokerDownscaleOnClusterUpscale", 1, descriptorpb.FieldDescriptorProto_TYPE_BOOL, ""),
					}})
			}
		case "AccessConfig":
			if !has[fieldPublicCluster] {
				m.Field = append(m.Field, field(fieldPublicCluster, "publicClusterConfig", numPublicCluster, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, ".google.cloud.managedkafka.v1.PublicClusterConfig"))
				ranges := field("allowed_source_ip_ranges", "allowedSourceIpRanges", 1, descriptorpb.FieldDescriptorProto_TYPE_STRING, "")
				ranges.Label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
				f.MessageType = append(f.MessageType, &descriptorpb.DescriptorProto{Name: proto.String("PublicClusterConfig"),
					Field: []*descriptorpb.FieldDescriptorProto{ranges}})
			}
		case "TaskRetryPolicy":
			if !has[fieldTaskRetryOff] {
				m.Field = append(m.Field, field(fieldTaskRetryOff, "taskRetryDisabled", numTaskRetryOff, descriptorpb.FieldDescriptorProto_TYPE_BOOL, ""))
			}
		case "GetClusterRequest":
			if !has[fieldView] {
				m.Field = append(m.Field, field(fieldView, "view", numView, descriptorpb.FieldDescriptorProto_TYPE_ENUM, ".google.cloud.managedkafka.v1.ClusterView"))
				f.EnumType = append(f.EnumType, &descriptorpb.EnumDescriptorProto{Name: proto.String("ClusterView"),
					Value: []*descriptorpb.EnumValueDescriptorProto{
						{Name: proto.String("CLUSTER_VIEW_UNSPECIFIED"), Number: proto.Int32(0)},
						{Name: proto.String("CLUSTER_VIEW_BASIC"), Number: proto.Int32(clusterViewBasic)},
						{Name: proto.String("CLUSTER_VIEW_FULL"), Number: proto.Int32(clusterViewFull)},
					}})
			}
		}
	}
}

// requestedView is GetClusterRequest's view, as the JSON API set it.
func requestedView(req proto.Message) int32 {
	v, ok := overlay.Get(req, fieldView)
	if !ok {
		return 0
	}
	return int32(v.Enum())
}

// withDiscoveryFields sets the overlay's fields on c: bootstrapAddress
// always (the host name, as gcloud appends the port), and with the FULL
// view the Kafka version and the brokers. With spec, the public and disk
// settings too (public.go); external is the front's address.
func withDiscoveryFields(c proto.Message, full bool, version string, rackOf []string, spec *Spec, external string) {
	d, err := overlay.Copy(c)
	if err != nil || d == nil {
		return
	}
	m := d.ProtoReflect()
	fields := m.Descriptor().Fields()
	name, _ := c.ProtoReflect().Get(c.ProtoReflect().Descriptor().Fields().ByName("name")).Interface().(string)
	if name != "" {
		m.Set(fields.ByName(fieldBootstrapAddress), protoreflect.ValueOfString(BootstrapHost(name)))
	}
	if full {
		if version != "" {
			m.Set(fields.ByName(fieldKafkaVersion), protoreflect.ValueOfString(version))
		}
		bdf := fields.ByName(fieldBrokerDetails)
		list := m.Mutable(bdf).List()
		for i, rack := range rackOf {
			bd := list.NewElement().Message()
			bfs := bd.Descriptor().Fields()
			bd.Set(bfs.ByName("broker_index"), protoreflect.ValueOfInt64(int64(i)))
			bd.Set(bfs.ByName("node_id"), protoreflect.ValueOfInt64(int64(i)))
			bd.Set(bfs.ByName("rack"), protoreflect.ValueOfString(rack))
			list.Append(protoreflect.ValueOfMessage(bd))
		}
	}
	if spec != nil {
		setPublicAndDisk(m, spec, full, external)
	}
	_ = overlay.Back(d, c)
}

// taskRetryDisabled is a task restart policy's taskRetryDisabled, as the
// JSON API set it: no failed task is restarted.
func taskRetryDisabled(p *mkpb.TaskRetryPolicy) bool {
	if p == nil {
		return false
	}
	v, ok := overlay.Get(p, fieldTaskRetryOff)
	return ok && v.Bool()
}
