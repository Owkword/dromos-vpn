//go:build windows

package main

import (
	"context"
	_ "embed"
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"unsafe"
)

//go:embed windivert/WinDivert.dll
var embeddedWinDivertDLL []byte

//go:embed windivert/WinDivert64.sys
var embeddedWinDivertSYS []byte

const (
	wdLayerNetwork  = 0
	wdShutdownBoth  = 3
	wdInvalidHandle = ^uintptr(0)
)

// WINDIVERT_ADDRESS is exactly 80 bytes on Windows x64 (windivert.h v2.2.2).
type winDivertAddress struct {
	Timestamp int64
	Flags     uint32 // Layer:8 | Event:8 | Sniffed:1 | Outbound:1 | Loopback:1 | Impostor:1 | IPv6:1 | IPChecksum:1 | TCPChecksum:1 | UDPChecksum:1 | Reserved1:8
	Reserved2 uint32
	IfIdx     uint32
	SubIfIdx  uint32
	Reserved3 [56]byte
}

type winDivertBridge struct {
	handle        uintptr
	sendMu        sync.Mutex
	procOpen      *syscall.LazyProc
	procRecv      *syscall.LazyProc
	procSend      *syscall.LazyProc
	procShutdown  *syscall.LazyProc
	procClose     *syscall.LazyProc
	procChecksums *syscall.LazyProc
}

func extractWinDivertFiles() (string, error) {
	exePath, err := os.Executable()
	if err != nil || exePath == "" {
		return "", fmt.Errorf("cannot locate executable directory: %w", err)
	}
	dir := filepath.Dir(exePath)
	dllPath := filepath.Join(dir, "WinDivert.dll")
	sysPath := filepath.Join(dir, "WinDivert64.sys")

	writeIfNeeded := func(p string, data []byte) error {
		if fi, err := os.Stat(p); err == nil && fi.Size() == int64(len(data)) {
			return nil
		}
		return os.WriteFile(p, data, 0644)
	}
	if err := writeIfNeeded(dllPath, embeddedWinDivertDLL); err != nil {
		return "", fmt.Errorf("extract WinDivert.dll: %w", err)
	}
	if err := writeIfNeeded(sysPath, embeddedWinDivertSYS); err != nil {
		return "", fmt.Errorf("extract WinDivert64.sys: %w", err)
	}
	return dllPath, nil
}

func startWinDivertIKE(ctx context.Context, r *ikeResponder) (*winDivertBridge, error) {
	dllPath, err := extractWinDivertFiles()
	if err != nil {
		return nil, err
	}

	dll := syscall.NewLazyDLL(dllPath)
	if err := dll.Load(); err != nil {
		return nil, fmt.Errorf("load WinDivert.dll: %w", err)
	}

	wb := &winDivertBridge{
		procOpen:      dll.NewProc("WinDivertOpen"),
		procRecv:      dll.NewProc("WinDivertRecv"),
		procSend:      dll.NewProc("WinDivertSend"),
		procShutdown:  dll.NewProc("WinDivertShutdown"),
		procClose:     dll.NewProc("WinDivertClose"),
		procChecksums: dll.NewProc("WinDivertHelperCalcChecksums"),
	}

	// Capture inbound IPv4 UDP 500 & 4500 BEFORE Windows tcpip.sys IPsec ESP-in-UDP demux can drop them.
	filterBytes := append([]byte("inbound and ip and (udp.DstPort == 500 or udp.DstPort == 4500)"), 0)
	h, _, callErr := wb.procOpen.Call(
		uintptr(unsafe.Pointer(&filterBytes[0])),
		uintptr(wdLayerNetwork),
		uintptr(0), // priority 0
		uintptr(0), // flags 0 (divert/drop unless re-injected)
	)
	if h == 0 || h == wdInvalidHandle {
		return nil, fmt.Errorf("WinDivertOpen failed: %v", callErr)
	}
	wb.handle = h

	go func() {
		<-ctx.Done()
		_, _, _ = wb.procShutdown.Call(wb.handle, uintptr(wdShutdownBoth))
		_, _, _ = wb.procClose.Call(wb.handle)
	}()

	go wb.recvLoop(ctx, r)
	return wb, nil
}

func (wb *winDivertBridge) recvLoop(ctx context.Context, r *ikeResponder) {
	buf := make([]byte, 4096)
	var addr winDivertAddress
	var recvLen uint32

	for ctx.Err() == nil {
		addr = winDivertAddress{}
		recvLen = 0
		ok, _, _ := wb.procRecv.Call(
			wb.handle,
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(len(buf)),
			uintptr(unsafe.Pointer(&recvLen)),
			uintptr(unsafe.Pointer(&addr)),
		)
		if ok == 0 {
			if ctx.Err() != nil {
				return
			}
			continue
		}
		n := int(recvLen)
		if n < 28 || (buf[0]>>4) != 4 {
			continue
		}
		ihl := int(buf[0]&0x0f) * 4
		if ihl < 20 || n < ihl+8 || buf[9] != 17 {
			continue
		}
		udpLen := int(binary.BigEndian.Uint16(buf[ihl+4 : ihl+6]))
		if udpLen < 8 || ihl+udpLen > n {
			continue
		}

		srcIP := net.IPv4(buf[12], buf[13], buf[14], buf[15])
		var localIP [4]byte
		copy(localIP[:], buf[16:20])
		srcPort := int(binary.BigEndian.Uint16(buf[ihl : ihl+2]))
		dstPort := binary.BigEndian.Uint16(buf[ihl+2 : ihl+4])

		payload := make([]byte, udpLen-8)
		copy(payload, buf[ihl+8:ihl+udpLen])

		meta := winDivertPeerMeta{
			valid:    true,
			localIP:  localIP,
			ifIdx:    addr.IfIdx,
			subIfIdx: addr.SubIfIdx,
		}
		r.handlePacketWithMeta(false, 0, dstPort, &net.UDPAddr{IP: srcIP, Port: srcPort}, payload, meta)
	}
}

func (wb *winDivertBridge) SendUDP(meta winDivertPeerMeta, srcPort uint16, dst *net.UDPAddr, payload []byte) error {
	if wb == nil || wb.handle == 0 || wb.handle == wdInvalidHandle || dst == nil {
		return fmt.Errorf("windivert unavailable")
	}
	dstIP4 := dst.IP.To4()
	if dstIP4 == nil {
		return fmt.Errorf("non-IPv4 peer %v", dst.IP)
	}

	totalLen := 20 + 8 + len(payload)
	pkt := make([]byte, totalLen)
	pkt[0] = 0x45 // IPv4, IHL=5 (20 bytes)
	pkt[1] = 0x00
	binary.BigEndian.PutUint16(pkt[2:4], uint16(totalLen))
	pkt[6] = 0x40 // Don't Fragment
	pkt[8] = 64   // TTL
	pkt[9] = 17   // UDP
	copy(pkt[12:16], meta.localIP[:])
	copy(pkt[16:20], dstIP4)

	binary.BigEndian.PutUint16(pkt[20:22], srcPort)
	binary.BigEndian.PutUint16(pkt[22:24], uint16(dst.Port))
	binary.BigEndian.PutUint16(pkt[24:26], uint16(8+len(payload)))
	copy(pkt[28:], payload)

	var outAddr winDivertAddress
	outAddr.Flags = 1 << 17 // Outbound = 1
	outAddr.IfIdx = meta.ifIdx
	outAddr.SubIfIdx = meta.subIfIdx

	_, _, _ = wb.procChecksums.Call(
		uintptr(unsafe.Pointer(&pkt[0])),
		uintptr(len(pkt)),
		uintptr(unsafe.Pointer(&outAddr)),
		uintptr(0),
	)

	var sendLen uint32
	wb.sendMu.Lock()
	ok, _, callErr := wb.procSend.Call(
		wb.handle,
		uintptr(unsafe.Pointer(&pkt[0])),
		uintptr(len(pkt)),
		uintptr(unsafe.Pointer(&sendLen)),
		uintptr(unsafe.Pointer(&outAddr)),
	)
	wb.sendMu.Unlock()
	if ok == 0 {
		log.Printf("[iOS/IKEv2] WinDivertSend failed (dst=%v len=%d): %v", dst, len(pkt), callErr)
		return fmt.Errorf("WinDivertSend: %v", callErr)
	}
	return nil
}
