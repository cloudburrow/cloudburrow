//go:build !linux

package ipsec

import (
	"errors"
	"runtime"
)

// OpenTUN creates a TUN device; only Linux has one this package drives.
func OpenTUN(name string, mtu int) (Device, error) {
	return nil, errors.New("TUN devices are only supported on Linux, not " + runtime.GOOS)
}
