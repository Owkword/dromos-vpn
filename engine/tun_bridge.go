package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"

	"golang.zx2c4.com/wireguard/tun"
)

// bridgeTUNDevice implements wireguard-go's tun.Device over a local loopback TCP stream
// framed with 2-byte big-endian packet lengths. Android/Chromebook VpnService opens a
// local loopback ServerSocket, pumps raw IPv4 packets to/from ParcelFileDescriptor, and
// launches homevpn with -tunbridge 127.0.0.1:<port> (zero root, zero NDK/JNI needed).
type bridgeTUNDevice struct {
	conn      net.Conn
	events    chan tun.Event
	writeMu   sync.Mutex
	closeOnce sync.Once
	closed    chan struct{}
}

func dialBridgeTUN(addr string) (tun.Device, error) {
	conn, err := net.Dial("tcp4", addr)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to Android VpnService TUN bridge at %s: %w", addr, err)
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	ev := make(chan tun.Event, 2)
	ev <- tun.EventUp
	return &bridgeTUNDevice{
		conn:   conn,
		events: ev,
		closed: make(chan struct{}),
	}, nil
}

func (b *bridgeTUNDevice) File() *os.File { return nil }

func (b *bridgeTUNDevice) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	if len(bufs) == 0 || len(sizes) == 0 {
		return 0, errors.New("empty read buffer")
	}
	var hdr [2]byte
	if _, err := io.ReadFull(b.conn, hdr[:]); err != nil {
		return 0, err
	}
	pktLen := int(binary.BigEndian.Uint16(hdr[:]))
	if pktLen <= 0 {
		sizes[0] = 0
		return 0, nil
	}
	dst := bufs[0]
	if offset+pktLen > len(dst) {
		// Drain oversized frame cleanly to keep stream aligned
		_, err := io.CopyN(io.Discard, b.conn, int64(pktLen))
		if err != nil {
			return 0, err
		}
		sizes[0] = 0
		return 0, nil
	}
	if _, err := io.ReadFull(b.conn, dst[offset:offset+pktLen]); err != nil {
		return 0, err
	}
	sizes[0] = pktLen
	return 1, nil
}

func (b *bridgeTUNDevice) Write(bufs [][]byte, offset int) (int, error) {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	written := 0
	var hdr [2]byte
	for _, buf := range bufs {
		if len(buf) <= offset {
			continue
		}
		pkt := buf[offset:]
		if len(pkt) == 0 || len(pkt) > 65535 {
			continue
		}
		binary.BigEndian.PutUint16(hdr[:], uint16(len(pkt)))
		if _, err := b.conn.Write(hdr[:]); err != nil {
			return written, err
		}
		if _, err := b.conn.Write(pkt); err != nil {
			return written, err
		}
		written++
	}
	return written, nil
}

func (b *bridgeTUNDevice) MTU() (int, error) { return DefaultMTU, nil }
func (b *bridgeTUNDevice) Name() (string, error) { return "AndroidVpnTUN", nil }
func (b *bridgeTUNDevice) Events() <-chan tun.Event { return b.events }
func (b *bridgeTUNDevice) BatchSize() int { return 1 }

func (b *bridgeTUNDevice) Close() error {
	var err error
	b.closeOnce.Do(func() {
		close(b.closed)
		err = b.conn.Close()
		close(b.events)
	})
	return err
}
