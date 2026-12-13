package main

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"os"
	"syscall"
)

// nfnetlink_log, as linux/netfilter/nfnetlink_log.h has it.
const (
	netlinkNetfilter = 12
	nfnlSubsysULOG   = 4
	nfulnlMsgPacket  = 0
	nfulnlMsgConfig  = 1
	nfulaPayload     = 9
	nfulaCfgCmd      = 1
	nfulaCfgMode     = 2
	nfulaCfgTimeout  = 4
	cfgCmdBind       = 1
	cfgCmdPFBind     = 3
	copyPacket       = 2
	// copyRange is enough of each packet for its IP and transport
	// headers (the NFLOG rules' --nflog-size).
	copyRange = 128
)

// listenNFLOG binds the node's NFLOG group (the filter table's refusals)
// and counts each packet it is sent, for flushRefusedEvery. It returns
// once bound, reading on in the background.
func listenNFLOG(group int) error {
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, netlinkNetfilter)
	if err != nil {
		return fmt.Errorf("nflog: socket: %v", err)
	}
	// A larger receive buffer than the default: a burst of refusals
	// (kube-proxy's retries) must not overflow it (ENOBUFS, counted).
	_ = syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4<<20)
	if err := syscall.Bind(fd, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
		syscall.Close(fd)
		return fmt.Errorf("nflog: bind: %v", err)
	}
	seq := uint32(0)
	config := func(family uint8, resID uint16, attrs ...[]byte) error {
		seq++
		body := []byte{family, 0, byte(resID >> 8), byte(resID)}
		for _, a := range attrs {
			body = append(body, a...)
		}
		msg := make([]byte, 16, 16+len(body))
		binary.NativeEndian.PutUint32(msg[0:], uint32(16+len(body)))
		binary.NativeEndian.PutUint16(msg[4:], nfnlSubsysULOG<<8|nfulnlMsgConfig)
		binary.NativeEndian.PutUint16(msg[6:], syscall.NLM_F_REQUEST|syscall.NLM_F_ACK)
		binary.NativeEndian.PutUint32(msg[8:], seq)
		msg = append(msg, body...)
		if err := syscall.Sendto(fd, msg, 0, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
			return err
		}
		buf := make([]byte, 4096)
		n, _, err := syscall.Recvfrom(fd, buf, 0)
		if err != nil {
			return err
		}
		if n >= 20 && binary.NativeEndian.Uint16(buf[4:]) == syscall.NLMSG_ERROR {
			if e := int32(binary.NativeEndian.Uint32(buf[16:])); e != 0 {
				return syscall.Errno(-e)
			}
		}
		return nil
	}
	// Older kernels need the families bound to nfnetlink_log; newer ones
	// ignore it.
	for _, f := range []uint8{syscall.AF_INET, syscall.AF_INET6} {
		_ = config(f, 0, attr(nfulaCfgCmd, []byte{cfgCmdPFBind}))
	}
	if err := config(syscall.AF_UNSPEC, uint16(group), attr(nfulaCfgCmd, []byte{cfgCmdBind})); err != nil {
		syscall.Close(fd)
		return fmt.Errorf("nflog: bind group %d: %v", group, err)
	}
	mode := binary.BigEndian.AppendUint32(nil, copyRange)
	mode = append(mode, copyPacket, 0)
	if err := config(syscall.AF_UNSPEC, uint16(group), attr(nfulaCfgMode, mode)); err != nil {
		syscall.Close(fd)
		return fmt.Errorf("nflog: copy mode: %v", err)
	}
	// Sent within a tenth of a second rather than the default second.
	_ = config(syscall.AF_UNSPEC, uint16(group), attr(nfulaCfgTimeout, binary.BigEndian.AppendUint32(nil, 10)))
	go readNFLOG(fd)
	return nil
}

// attr is one netlink attribute, padded to four bytes.
func attr(typ uint16, data []byte) []byte {
	a := make([]byte, 4, 4+len(data)+3)
	binary.NativeEndian.PutUint16(a[0:], uint16(4+len(data)))
	binary.NativeEndian.PutUint16(a[2:], typ)
	a = append(a, data...)
	for len(a)%4 != 0 {
		a = append(a, 0)
	}
	return a
}

// readNFLOG counts each packet NFLOG sends. One it lost (the socket's
// buffer full) is logged, so the line count is not taken for the whole.
func readNFLOG(fd int) {
	buf := make([]byte, 1<<16)
	for {
		n, _, err := syscall.Recvfrom(fd, buf, 0)
		if err == syscall.ENOBUFS {
			egress("refused-lost some packets: the NFLOG socket's buffer overflowed")
			continue
		}
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "nflog:", err)
			return
		}
		for _, p := range nflogPayloads(buf[:n]) {
			if r, sport, ok := parseRefused(p); ok {
				if r.by == "" {
					r.by = ownerOf(r.proto, netip.MustParseAddr(r.src), sport)
				}
				noteRefused(r)
			}
		}
	}
}

// nflogPayloads are the packets (NFULA_PAYLOAD) of the NFLOG packet
// messages in one netlink read.
func nflogPayloads(b []byte) [][]byte {
	var out [][]byte
	for len(b) >= 16 {
		l := int(binary.NativeEndian.Uint32(b[0:]))
		typ := binary.NativeEndian.Uint16(b[4:])
		if l < 16 || l > len(b) {
			break
		}
		if typ == nfnlSubsysULOG<<8|nfulnlMsgPacket && l >= 20 {
			a := b[20:l]
			for len(a) >= 4 {
				al := int(binary.NativeEndian.Uint16(a[0:]))
				at := binary.NativeEndian.Uint16(a[2:]) & 0x3fff
				if al < 4 || al > len(a) {
					break
				}
				if at == nfulaPayload {
					out = append(out, a[4:al])
				}
				al = (al + 3) &^ 3
				if al > len(a) {
					break
				}
				a = a[al:]
			}
		}
		l = (l + 3) &^ 3
		if l > len(b) {
			break
		}
		b = b[l:]
	}
	return out
}
