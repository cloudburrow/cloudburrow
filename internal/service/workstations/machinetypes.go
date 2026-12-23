package workstations

import (
	"sort"
	"strconv"
)

// MachineType is one machine type a workstation configuration may name, with
// the vCPUs, memory and GPUs Google publishes for it. A running
// workstation's container is given exactly these as its CPU and memory
// requests and limits, and is pinned to that many cores, so a build inside
// sees and uses that many (nproc, os.cpu_count, runtime.NumCPU).
type MachineType struct {
	Name      string
	CPUs      int
	MemoryMiB int
	// GPUs are the accelerators the type comes with (A2, A3 and G4 types
	// have them built in).
	GPUs int
}

// MemoryGB is the memory in Google's GB (GiB).
func (m MachineType) MemoryGB() float64 { return float64(m.MemoryMiB) / 1024 }

// machineTypes are the types Cloud Workstations' "Available machine types"
// page lists (https://docs.cloud.google.com/workstations/docs/available-machine-types,
// read 2026-12-23), each with Compute Engine's published vCPUs and memory
// (https://docs.cloud.google.com/compute/docs/general-purpose-machines,
// .../compute-optimized-machines, .../memory-optimized-machines,
// .../storage-optimized-machines, .../accelerator-optimized-machines). Where
// the Workstations page and Compute Engine's disagree (its c3-highmem-88 at
// 176 GB, c4-highmem-48 at 15 GB, both typographical), Compute Engine's
// value is used; its unnamed N1 rows (8 to 96 vCPUs) are n1-standard-8 to
// n1-standard-96.
var machineTypes = func() map[string]MachineType {
	out := map[string]MachineType{}
	add := func(name string, cpus int, memGB float64, gpus int) {
		out[name] = MachineType{Name: name, CPUs: cpus, MemoryMiB: int(memGB * 1024), GPUs: gpus}
	}
	series := func(prefix string, sizes []int, gbPerCPU float64) {
		for _, n := range sizes {
			add(prefix+strconv.Itoa(n), n, float64(n)*gbPerCPU, 0)
		}
	}
	// E2.
	add("e2-medium", 2, 4, 0)
	series("e2-standard-", []int{2, 4, 8, 16, 32}, 4)
	series("e2-highcpu-", []int{2, 4, 8, 16, 32}, 1)
	series("e2-highmem-", []int{2, 4, 8, 16}, 8)
	// N1.
	series("n1-standard-", []int{1, 2, 4, 8, 16, 32, 64, 96}, 3.75)
	// N2.
	series("n2-standard-", []int{2, 4, 8, 16, 32}, 4)
	// N4.
	n4 := []int{2, 4, 8, 16, 32, 48, 64, 80}
	series("n4-standard-", n4, 4)
	series("n4-highcpu-", n4, 2)
	series("n4-highmem-", n4, 8)
	// N4D.
	n4d := []int{2, 4, 8, 16, 32, 48, 64, 80, 96}
	series("n4d-standard-", n4d, 4)
	series("n4d-highcpu-", n4d, 2)
	series("n4d-highmem-", n4d, 8)
	// Tau T2D.
	series("t2d-standard-", []int{1, 2, 4, 8, 16, 32, 48, 60}, 4)
	// C3.
	c3 := []int{4, 8, 22, 44, 88, 176}
	series("c3-standard-", c3, 4)
	series("c3-highcpu-", c3, 2)
	series("c3-highmem-", c3, 8)
	// C4: its standard and highmem memory is not a whole multiple of the
	// vCPUs at every size.
	for n, gb := range map[int]float64{2: 7, 4: 15, 8: 30, 16: 60, 32: 120, 48: 180, 96: 360} {
		add("c4-standard-"+strconv.Itoa(n), n, gb, 0)
	}
	series("c4-highcpu-", []int{2, 4, 8, 16, 32, 48, 96, 192}, 2)
	for n, gb := range map[int]float64{2: 15, 4: 31, 8: 62, 16: 124, 32: 248, 48: 372, 96: 744, 192: 1488} {
		add("c4-highmem-"+strconv.Itoa(n), n, gb, 0)
	}
	// A2 Standard (A100 40GB) and Ultra (A100 80GB).
	for _, r := range []struct {
		name string
		cpus int
		gb   float64
		gpus int
	}{
		{"a2-highgpu-1g", 12, 85, 1}, {"a2-highgpu-2g", 24, 170, 2}, {"a2-highgpu-4g", 48, 340, 4}, {"a2-highgpu-8g", 96, 680, 8},
		{"a2-megagpu-16g", 96, 1360, 16},
		{"a2-ultragpu-1g", 12, 170, 1}, {"a2-ultragpu-2g", 24, 340, 2}, {"a2-ultragpu-4g", 48, 680, 4}, {"a2-ultragpu-8g", 96, 1360, 8},
		// A3 (H100).
		{"a3-highgpu-8g", 208, 1872, 8}, {"a3-megagpu-8g", 208, 1872, 8},
		// G4 (RTX PRO 6000).
		{"g4-standard-48", 48, 180, 1}, {"g4-standard-96", 96, 360, 2}, {"g4-standard-192", 192, 720, 4}, {"g4-standard-384", 384, 1440, 8},
		// M3.
		{"m3-ultramem-32", 32, 976, 0}, {"m3-ultramem-64", 64, 1952, 0}, {"m3-ultramem-128", 128, 3904, 0},
		// Z3.
		{"z3-highmem-14-standardlssd", 14, 112, 0}, {"z3-highmem-22-standardlssd", 22, 176, 0}, {"z3-highmem-44-standardlssd", 44, 352, 0},
		{"z3-highmem-88-standardlssd", 88, 704, 0}, {"z3-highmem-176-standardlssd", 176, 1406, 0},
	} {
		add(r.name, r.cpus, r.gb, r.gpus)
	}
	return out
}()

// LookupMachineType is the machine type a name names, false when Cloud
// Workstations does not offer it.
func LookupMachineType(name string) (MachineType, bool) {
	m, ok := machineTypes[name]
	return m, ok
}

// MachineTypes are every machine type, sorted by name: the console's
// machine-type picker lists them.
func MachineTypes() []MachineType {
	out := make([]MachineType, 0, len(machineTypes))
	for _, m := range machineTypes {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// DefaultMachineType is a configuration's machine type when it names none:
// the console's default, and the documented default of a boost
// configuration's machine_type ("Defaults to e2-standard-4", the REST
// reference's BoostConfig). The REST reference names no default for
// host.gce_instance.machine_type itself (UNVERIFIED, re-read 2026-12-23:
// https://docs.cloud.google.com/workstations/docs/reference/rest/v1/projects.locations.workstationClusters.workstationConfigs).
const DefaultMachineType = "e2-standard-4"
