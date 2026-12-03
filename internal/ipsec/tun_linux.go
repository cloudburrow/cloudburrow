package ipsec

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
	"unsafe"
)

// Linux ioctls and flags (linux/if_tun.h, linux/sockios.h, linux/if.h);
// the values are the same on amd64 and arm64.
const (
	tunSetIff    = 0x400454ca // TUNSETIFF = _IOW('T', 202, int)
	iffTun       = 0x0001
	iffNoPI      = 0x1000
	siocGIFFlags = 0x8913
	siocSIFFlags = 0x8914
	siocSIFMTU   = 0x8922
	iffUp        = 0x1
	iffRunning   = 0x40
)

// ifreq is struct ifreq with the union read as flags or MTU.
type ifreq struct {
	name [16]byte
	data [24]byte
}

func newIfreq(name string) (*ifreq, error) {
	if len(name) == 0 || len(name) > 15 {
		return nil, fmt.Errorf("bad interface name %q", name)
	}
	r := &ifreq{}
	copy(r.name[:], name)
	return r, nil
}

func ioctl(fd int, req uintptr, r *ifreq) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, uintptr(unsafe.Pointer(r))); e != 0 {
		return e
	}
	return nil
}

// OpenTUN creates (or opens) the TUN device name (IFF_TUN | IFF_NO_PI),
// sets its MTU and brings it up. A container may lack /dev/net/tun, so it
// is made (character device 10, 200) when missing: the daemon runs
// privileged.
func OpenTUN(name string, mtu int) (Device, error) {
	r, err := newIfreq(name)
	if err != nil {
		return nil, err
	}
	const path = "/dev/net/tun"
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll("/dev/net", 0o755); err != nil {
			return nil, err
		}
		if err := syscall.Mknod(path, syscall.S_IFCHR|0o666, 10<<8|200); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("mknod %s: %w", path, err)
		}
	}
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	*(*uint16)(unsafe.Pointer(&r.data[0])) = iffTun | iffNoPI
	if err := ioctl(fd, tunSetIff, r); err != nil {
		syscall.Close(fd)
		return nil, fmt.Errorf("TUNSETIFF %s: %w", name, err)
	}
	// Non-blocking, the file joins the runtime's poller, so that Close
	// interrupts a pending Read.
	if err := syscall.SetNonblock(fd, true); err != nil {
		syscall.Close(fd)
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	if err := linkUp(name, mtu); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// linkUp sets the interface's MTU and the IFF_UP flag through an inet
// socket's interface ioctls.
func linkUp(name string, mtu int) error {
	s, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(s)
	if mtu > 0 {
		r, _ := newIfreq(name)
		*(*int32)(unsafe.Pointer(&r.data[0])) = int32(mtu)
		if err := ioctl(s, siocSIFMTU, r); err != nil {
			return fmt.Errorf("set MTU of %s: %w", name, err)
		}
	}
	r, _ := newIfreq(name)
	if err := ioctl(s, siocGIFFlags, r); err != nil {
		return fmt.Errorf("read flags of %s: %w", name, err)
	}
	*(*uint16)(unsafe.Pointer(&r.data[0])) |= iffUp | iffRunning
	if err := ioctl(s, siocSIFFlags, r); err != nil {
		return fmt.Errorf("bring %s up: %w", name, err)
	}
	return nil
}
