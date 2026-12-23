package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"
)

func TestBridgeTUNRoundTrip(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	srvCh := make(chan net.Conn, 1)
	go func() {
		c, aerr := ln.Accept()
		if aerr == nil {
			srvCh <- c
		}
	}()

	dev, err := dialBridgeTUN(ln.Addr().String())
	if err != nil {
		t.Fatalf("dialBridgeTUN: %v", err)
	}
	defer dev.Close()

	srv := <-srvCh
	defer srv.Close()

	// Test Android -> Go engine read
	inPkt := make([]byte, 40)
	inPkt[0] = 0x45
	binary.BigEndian.PutUint16(inPkt[2:4], 40)
	copy(inPkt[12:16], []byte{10, 7, 0, 2})
	copy(inPkt[16:20], []byte{1, 1, 1, 1})

	var hdr [2]byte
	binary.BigEndian.PutUint16(hdr[:], uint16(len(inPkt)))
	if _, err := srv.Write(append(hdr[:], inPkt...)); err != nil {
		t.Fatalf("srv write: %v", err)
	}

	bufs := [][]byte{make([]byte, 2048)}
	sizes := []int{0}
	n, err := dev.Read(bufs, sizes, 0)
	if err != nil || n != 1 || sizes[0] != len(inPkt) {
		t.Fatalf("dev.Read got n=%d size=%d err=%v", n, sizes[0], err)
	}
	if !bytes.Equal(bufs[0][:sizes[0]], inPkt) {
		t.Fatalf("inbound packet mismatch")
	}

	// Test Go engine -> Android write
	outPkt := make([]byte, 32)
	outPkt[0] = 0x45
	binary.BigEndian.PutUint16(outPkt[2:4], 32)
	if _, err := dev.Write([][]byte{outPkt}, 0); err != nil {
		t.Fatalf("dev.Write: %v", err)
	}

	var outHdr [2]byte
	if _, err := io.ReadFull(srv, outHdr[:]); err != nil {
		t.Fatalf("srv read hdr: %v", err)
	}
	gotLen := int(binary.BigEndian.Uint16(outHdr[:]))
	got := make([]byte, gotLen)
	if _, err := io.ReadFull(srv, got); err != nil {
		t.Fatalf("srv read payload: %v", err)
	}
	if !bytes.Equal(got, outPkt) {
		t.Fatalf("outbound packet mismatch")
	}
}

func TestUserspaceNATHostInitAndICMPPing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	replyCh := make(chan []byte, 4)
	holder := &activeSessionHolder{}
	holder.Set(func(pkt []byte) error {
		cp := make([]byte, len(pkt))
		copy(cp, pkt)
		replyCh <- cp
		return nil
	})

	nat, err := newHostNATEngine(ctx, nil, holder, nil)
	if err != nil {
		t.Fatalf("newHostNATEngine(dev=nil): %v", err)
	}
	if nat.userspaceTCP == nil {
		t.Fatalf("expected userspaceTCP stack when dev == nil")
	}
	defer nat.userspaceTCP.Close()

	// Send synthetic ICMP Echo Request from 10.7.0.2 -> 10.7.0.1
	payload := []byte("dromos-ping-test")
	pkt := make([]byte, 20+8+len(payload))
	pkt[0] = 0x45
	binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
	pkt[8] = 64
	pkt[9] = 1
	copy(pkt[12:16], []byte{10, 7, 0, 2})
	copy(pkt[16:20], []byte{10, 7, 0, 1})
	pkt[20] = 8 // Echo Request
	binary.BigEndian.PutUint16(pkt[24:26], 0x1234)
	binary.BigEndian.PutUint16(pkt[26:28], 1)
	copy(pkt[28:], payload)
	binary.BigEndian.PutUint16(pkt[22:24], internetChecksum(pkt[20:]))
	binary.BigEndian.PutUint16(pkt[10:12], internetChecksum(pkt[:20]))

	nat.HandlePacketFromClient(pkt)

	select {
	case rep := <-replyCh:
		if len(rep) != len(pkt) || rep[20] != 0 {
			t.Fatalf("unexpected ICMP reply: len=%d type=%d", len(rep), rep[20])
		}
		if !bytes.Equal(rep[12:16], []byte{10, 7, 0, 1}) || !bytes.Equal(rep[16:20], []byte{10, 7, 0, 2}) {
			t.Fatalf("unexpected ICMP reply IPs: src=%v dst=%v", rep[12:16], rep[16:20])
		}
		if !bytes.Equal(rep[28:], payload) {
			t.Fatalf("ICMP payload mismatch")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for synthetic 10.7.0.1 ICMP reply")
	}
}
