package managedkafka

import (
	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Sizing (#2358 round 2). Google's rules, from "Brokers" and "Update a
// cluster" (docs.cloud.google.com/managed-service-for-apache-kafka/docs/
// brokers and update-cluster, read 2026-12-02):
//
//   - "number of brokers = max(3, ceiling(vCPUs / 15))";
//   - "all brokers have the same number of vCPUs, which might be a
//     fractional value", and the same memory;
//   - "Brokers are never deleted during the lifetime of a cluster";
//   - an update keeps "at least 1 vCPU and 1 GiB of memory for each
//     existing broker", and "If you upscale, the average vCPU and memory
//     per broker can't decrease by more than 10%" unless
//     allow_broker_downscale_on_cluster_upscale is set;
//   - vCPU and memory updates restart the brokers one at a time.
//
// CloudBurrow runs Google's broker count, each broker given its share.
// LocalSize turns a share into the broker's container, within the
// machine: see docs/managedkafka.md, "Sizing".

// vcpusPerBroker is the vCPUs past which Google adds a broker.
const vcpusPerBroker = 15

const gib = int64(1) << 30

// BrokerCount is Google's broker count for a cluster of vcpus.
func BrokerCount(vcpus int64) int {
	n := int((vcpus + vcpusPerBroker - 1) / vcpusPerBroker)
	if n < Brokers {
		n = Brokers
	}
	return n
}

// sized is spec with Google's broker count for c, never fewer than it
// runs, and each broker's share of c.
func sized(spec Spec, c *mkpb.CapacityConfig) Spec {
	n := BrokerCount(c.GetVcpuCount())
	if spec.Brokers > n {
		n = spec.Brokers
	}
	spec.Brokers = n
	spec.VCPUMillis = c.GetVcpuCount() * 1000 / int64(n)
	spec.MemoryBytes = c.GetMemoryBytes() / int64(n)
	return spec
}

// checkResize applies Google's update rules to a cluster of old capacity
// and brokers resized to next.
// UNVERIFIED wording: Google publishes the rules, not the errors (docs
// re-read 2026-12-02: https://docs.cloud.google.com/managed-service-for-apache-kafka/docs/update-cluster).
func checkResize(old, next *mkpb.CapacityConfig, brokers int, allowDownscale bool) error {
	n := BrokerCount(next.GetVcpuCount())
	if n < brokers {
		n = brokers
	}
	if next.GetVcpuCount() < int64(n) || next.GetMemoryBytes() < int64(n)*gib {
		return apierror.InvalidArgument("the cluster runs %d brokers, which need at least 1 vCPU and 1 GiB of memory each: capacity_config of %d vCPUs and %d bytes is too small",
			n, next.GetVcpuCount(), next.GetMemoryBytes())
	}
	upscale := next.GetVcpuCount() > old.GetVcpuCount() || next.GetMemoryBytes() > old.GetMemoryBytes()
	if !upscale || allowDownscale || n == brokers {
		return nil
	}
	// Average per broker, before and after, in thousandths, so the 10%
	// test is exact.
	oldCPU, newCPU := old.GetVcpuCount()*1000/int64(brokers), next.GetVcpuCount()*1000/int64(n)
	oldMem, newMem := old.GetMemoryBytes()/int64(brokers), next.GetMemoryBytes()/int64(n)
	if newCPU*10 < oldCPU*9 || newMem*10 < oldMem*9 {
		return apierror.InvalidArgument("scaling to %d vCPUs adds brokers (%d to %d), which lowers the average vCPU or memory per broker by more than 10%%; scale further, or set update_options.allow_broker_downscale_on_cluster_upscale",
			next.GetVcpuCount(), brokers, n)
	}
	return nil
}

// Machine is what the brokers' containers are fitted to: the memory and
// CPUs of the Docker the instance's cluster runs on.
type Machine struct {
	MemoryBytes int64
	CPUs        int
}

// The local sizing's bounds.
const (
	// minBrokerMiB is the least a broker is given: round 1's size, three
	// of which a developer's machine runs beside the rest.
	minBrokerMiB = 768
	// localShare is the part of its Google share of memory a broker's
	// container is given: Google's smallest cluster (3 GiB, three brokers
	// of 1 GiB) runs as three brokers of 768 MiB.
	localShareNum, localShareDen = 3, 4
	// machineShare is the most a broker takes of the machine's memory: a
	// cluster of three takes at most 3/16 of it, whatever was asked.
	machineShareDen = 16
	minBrokerMilli  = 500
)

// LocalSize is the container a broker of spec runs in on m: memory (MiB)
// three quarters of its share of the cluster's memory, at least 768 MiB
// and at most 1/16 of the machine's; CPU (millicores) its share of the
// cluster's vCPUs, at least half a core and at most half the machine's.
// The heap is half the container (components.KafkaBroker).
func LocalSize(spec Spec, m Machine) (memoryMiB, milliCPU int) {
	share := spec.MemoryBytes
	if share <= 0 {
		share = gib
	}
	mem := share * localShareNum / localShareDen >> 20
	maxMem := int64(minBrokerMiB)
	if m.MemoryBytes > 0 {
		if c := m.MemoryBytes / machineShareDen >> 20; c > maxMem {
			maxMem = c
		}
	}
	if mem < minBrokerMiB {
		mem = minBrokerMiB
	}
	if mem > maxMem {
		mem = maxMem
	}
	cpu := spec.VCPUMillis
	if cpu <= 0 {
		cpu = 1000
	}
	if m.CPUs > 0 {
		if c := int64(m.CPUs) * 1000 / 2; cpu > c {
			cpu = c
		}
	}
	if cpu < minBrokerMilli {
		cpu = minBrokerMilli
	}
	return int(mem), int(cpu)
}
