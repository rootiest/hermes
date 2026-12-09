// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package netprobe

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// errNotPermitted is a ping the kernel will not let this account send: no attempt was made.
var errNotPermitted = errors.New("ping is not permitted for this account (net.ipv4.ping_group_range)")

// Ping sends one ICMP echo request to ip and waits for its reply, through an unprivileged ping socket (SOCK_DGRAM, IPPROTO_ICMP). The kernel allows those
// only to the groups in net.ipv4.ping_group_range; elsewhere it fails with errNotPermitted and a TCP anchor (host:port) is the way to measure.
func Ping(ctx context.Context, ip net.IP, seq int) error {
	ip4 := ip.To4()
	if ip4 == nil {
		return errors.New("ping: only IPv4 is supported")
	}
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, unix.IPPROTO_ICMP)
	if err != nil {
		if errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) || errors.Is(err, unix.EPROTONOSUPPORT) {
			return errNotPermitted
		}
		return fmt.Errorf("ping: %w", err)
	}
	f := os.NewFile(uintptr(fd), "icmp")
	c, err := net.FilePacketConn(f)
	f.Close() // FilePacketConn holds a duplicate
	if err != nil {
		return fmt.Errorf("ping: %w", err)
	}
	defer c.Close()
	deadline := time.Now().Add(2 * time.Second)
	if d, ok := ctx.Deadline(); ok {
		deadline = d
	}
	_ = c.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = c.SetDeadline(time.Now()) })
	defer stop()

	// type 8 (echo request), code 0, checksum, identifier (the kernel puts the socket's own there), sequence, and a payload of our own to match on
	msg := make([]byte, 16)
	msg[0] = 8
	binary.BigEndian.PutUint16(msg[6:], uint16(seq))
	copy(msg[8:], "hermes-n")
	binary.BigEndian.PutUint16(msg[2:], checksum(msg))
	if _, err := c.WriteTo(msg, &net.UDPAddr{IP: ip4}); err != nil {
		return fmt.Errorf("ping %s: %w", ip4, err)
	}
	buf := make([]byte, 1500)
	for {
		n, from, err := c.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("ping %s: no reply", ip4)
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				return fmt.Errorf("ping %s: no reply", ip4)
			}
			return fmt.Errorf("ping %s: %w", ip4, err)
		}
		// a ping socket hands over the ICMP message without the IP header, and only replies to its own identifier
		if n < 16 || buf[0] != 0 || binary.BigEndian.Uint16(buf[6:]) != uint16(seq) || string(buf[8:16]) != "hermes-n" {
			continue
		}
		if ua, ok := from.(*net.UDPAddr); ok && !ua.IP.Equal(ip4) {
			continue
		}
		return nil
	}
}

func checksum(b []byte) uint16 {
	var s uint32
	for i := 0; i+1 < len(b); i += 2 {
		s += uint32(b[i])<<8 | uint32(b[i+1])
	}
	if len(b)%2 == 1 {
		s += uint32(b[len(b)-1]) << 8
	}
	for s>>16 != 0 {
		s = s&0xffff + s>>16
	}
	return ^uint16(s)
}
