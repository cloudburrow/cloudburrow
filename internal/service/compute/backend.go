package compute

import (
	"context"
	"errors"
)

// ErrSourceGone is a CreateDisk whose source snapshot's storage was
// deleted before the copy could read it (#2494: a vault force-deleted
// during a restore). The disk's insert fails with the snapshot's notFound
// at once.
var ErrSourceGone = errors.New("the source is gone")

// sourceGone turns ErrSourceGone into the notFound of the disk's
// sourceSnapshot, as an insert from a missing snapshot answers.
func sourceGone(err error, d obj) error {
	if errors.Is(err, ErrSourceGone) && str(d, "sourceSnapshot") != "" {
		return notFound(str(d, "sourceSnapshot"))
	}
	return err
}

// VMBackend runs VM instances and keeps their disks (#1963). The API above
// it (instances, disks, snapshots, machine types, zonal operations) is the
// same whatever runs them: today a systemd container in the instance's
// kind cluster (cmd/cloudburrow's computeVMs), later a microVM on Linux
// hosts with /dev/kvm.
//
// Every method is called without the Server's lock held, from the
// goroutine of the zonal operation that runs it, and may take as long as
// the work takes.
type VMBackend interface {
	// CreateDisk makes a disk's storage, from a snapshot's when
	// d.SourceSnapshot is set.
	CreateDisk(ctx context.Context, d DiskSpec) error
	// DeleteDisk removes a disk's storage.
	DeleteDisk(ctx context.Context, d DiskSpec) error
	// ResizeDisk grows a disk to d.SizeGb.
	ResizeDisk(ctx context.Context, d DiskSpec) error
	// Snapshot copies a disk's contents into a snapshot's storage, sealed
	// with d.SnapshotDataKey when set, else with d.DataKey when set.
	Snapshot(ctx context.Context, d DiskSpec, snapshotKey string) error
	// CopyDisk makes dst's contents a copy of src's, what dst held before
	// removed: a clone (sourceDisk) and Asynchronous Replication to a
	// secondary disk.
	CopyDisk(ctx context.Context, src, dst DiskSpec) error
	// DeleteSnapshot removes a snapshot's storage.
	DeleteSnapshot(ctx context.Context, snapshotKey string) error
	// SealDisk closes an encrypted disk (d.DataKey) no running instance
	// uses: its decrypted device is removed, and its storage, CryptFile,
	// stays ciphertext as it always is (diskseal.go). A disk not open is
	// left as it is.
	SealDisk(ctx context.Context, d DiskSpec) error
	// UnsealDisk opens an encrypted disk's device with d.DataKey for an
	// instance to use it, its storage still ciphertext; ErrSealed with a
	// wrong key. A disk already open is left as it is.
	UnsealDisk(ctx context.Context, d DiskSpec) error
	// Start boots the instance (its boot disk seeded from its image on
	// first boot) and returns once it is running.
	Start(ctx context.Context, vm VMSpec) error
	// Stop shuts the instance down; its disks stay.
	Stop(ctx context.Context, vm VMSpec) error
	// Suspend freezes a running instance, its memory kept; Resume thaws it.
	Suspend(ctx context.Context, vm VMSpec) error
	Resume(ctx context.Context, vm VMSpec) error
	// SerialOutput is the instance's serial port 1 output since boot.
	SerialOutput(ctx context.Context, vm VMSpec) (string, error)
	// SSHAddress is the host address (host:port) that reaches the running
	// instance's port 22, or "" when there is none.
	SSHAddress(vm VMSpec) string
	// FreeBytes is the free space of the disks' file system.
	FreeBytes() (uint64, error)
}

// DiskSpec is a disk as the backend sees it.
type DiskSpec struct {
	// Key is the disk's storage name: stable, DNS-label safe and unique
	// across projects and zones.
	Key string
	// SizeGb is the disk's size.
	SizeGb int64
	// Type is the disk type (pd-balanced, pd-ssd, pd-standard, ...).
	Type string
	// Image is the image a boot disk is seeded from on first boot; nil for
	// a blank disk.
	Image *PublicImage
	// SourceSnapshot is the snapshot key the disk is made from, or "".
	SourceSnapshot string
	// DataKey is the disk's unwrapped 256-bit data key when it is
	// encrypted with a customer-managed or customer-supplied key (its
	// storage is then a dm-crypt image, ciphertext at all times,
	// diskseal.go), nil otherwise. CreateDisk, CopyDisk and Snapshot leave
	// a disk with a DataKey encrypted with it.
	DataKey []byte
	// SourceDataKey is the data key the source's storage (a snapshot, or
	// CopyDisk's src) is encrypted with, nil when it is not.
	SourceDataKey []byte
	// SnapshotDataKey, for Snapshot, is the data key the snapshot's
	// storage is sealed with when it is not DataKey: a Backup and DR
	// vault's snapshot, sealed under the vault's key (#2321).
	SnapshotDataKey []byte
	// Open is set when another running instance has the disk open (a
	// multi-writer disk): SealDisk then leaves it as it is.
	Open bool
	// Crypt is set when the disk's storage is a dm-crypt image (it has a
	// customer-managed or customer-supplied key), whether or not DataKey
	// is at hand: a Cloud KMS key version disabled, or a customer-supplied
	// key not given again, leaves it nil (#2572). Such a disk is mounted
	// only through its decrypted device, never its claim, and SealDisk
	// closes that device without the key.
	Crypt bool

	rel string // the disk's relative name
}

// AttachedDisk is a non-boot disk of an instance.
type AttachedDisk struct {
	Disk       DiskSpec
	DeviceName string
	ReadOnly   bool
}

// VMSpec is an instance as the backend sees it.
type VMSpec struct {
	// Key is the instance's workload name: stable, DNS-label safe, unique.
	Key      string
	Project  string
	Zone     string
	Name     string
	Hostname string
	// Image is the boot disk's image.
	Image    PublicImage
	BootDisk DiskSpec
	Disks    []AttachedDisk
	// CPUs and MemoryMb are the machine type's.
	CPUs     int
	MemoryMb int
	// InternalIP is the address reserved in the instance's subnet.
	InternalIP string
	// GuestToken names the instance in its guest metadata URL
	// (/cloudburrow/guest/TOKEN/computeMetadata/v1/...).
	GuestToken string
	// ServiceAccount is the first serviceAccounts[] email, or "".
	ServiceAccount string
	// VTPM is a Shielded VM's vTPM (shieldedInstanceConfig.enableVtpm,
	// #2179): the backend runs one beside the guest (VMTPM).
	VTPM bool
}
