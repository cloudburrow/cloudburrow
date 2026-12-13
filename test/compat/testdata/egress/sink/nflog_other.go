//go:build !linux

package main

import "errors"

// listenNFLOG needs Linux's nfnetlink_log: the sink is built for linux.
func listenNFLOG(int) error { return errors.New("nflog: Linux only") }
