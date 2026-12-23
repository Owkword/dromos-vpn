package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"time"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// userspaceTCPStack terminates client TCP flows 100% in Go userspace using gVisor netstack.
// This lets Android phones, Chromebooks, and macOS run Dromos Host Mode with ZERO root and
// ZERO kernel TUN interface while forwarding all client TCP/UDP/DNS/ICMP traffic through
// the host device's active Wi-Fi or cellular connection.
type userspaceTCPStack struct {
	ctx      context.Context
	cancel   context.CancelFunc
	st       *stack.Stack
	ep       *channel.Endpoint
	sendBack func(clientIP [4]byte, pkt []byte)
	closeOnce sync.Once
}

func newUserspaceTCPStack(parent context.Context, sendBack func(clientIP [4]byte, pkt []byte)) (*userspaceTCPStack, error) {
	ctx, cancel := context.WithCancel(parent)
	st := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol},
	})

	const nicID = tcpip.NICID(1)
	ep := channel.New(512, uint32(DefaultMTU), "")
	if err := st.CreateNIC(nicID, ep); err != nil {
		cancel()
		return nil, fmt.Errorf("netstack CreateNIC: %v", err)
	}

	// Enable promiscuous + spoofing so gVisor accepts and responds for ANY destination IPv4
	// that a remote VPN client dials through the tunnel.
	if err := st.SetPromiscuousMode(nicID, true); err != nil {
		cancel()
		return nil, fmt.Errorf("netstack promiscuous: %v", err)
	}
	if err := st.SetSpoofing(nicID, true); err != nil {
		cancel()
		return nil, fmt.Errorf("netstack spoofing: %v", err)
	}

	// Default route via NIC 1 so outbound SYN-ACK / data segments return into ep.
	st.SetRouteTable([]tcpip.Route{
		{
			Destination: header.IPv4EmptySubnet,
			NIC:         nicID,
		},
	})

	u := &userspaceTCPStack{
		ctx:      ctx,
		cancel:   cancel,
		st:       st,
		ep:       ep,
		sendBack: sendBack,
	}

	// Forward every inbound client TCP connection straight to the real internet via host sockets.
	fwd := tcp.NewForwarder(st, 0, 2048, func(r *tcp.ForwarderRequest) {
		id := r.ID()
		var wq waiter.Queue
		tEp, tErr := r.CreateEndpoint(&wq)
		if tErr != nil {
			r.Complete(true)
			return
		}
		r.Complete(false)

		clientConn := gonet.NewTCPConn(&wq, tEp)
		dstIP := id.Local.Addr().As4()
		dstPort := id.Local.Port()

		go u.relayTCP(clientConn, dstIP, dstPort)
	})
	st.SetTransportProtocolHandler(tcp.ProtocolNumber, fwd.HandlePacket)

	go u.readOutboundLoop()
	return u, nil
}

func (u *userspaceTCPStack) InjectIPv4(pkt []byte) {
	if len(pkt) < 20 {
		return
	}
	buf := make([]byte, len(pkt))
	copy(buf, pkt)
	pb := stack.NewPacketBuffer(stack.PacketBufferOptions{
		Payload: buffer.MakeWithData(buf),
	})
	defer pb.DecRef()
	u.ep.InjectInbound(header.IPv4ProtocolNumber, pb)
}

func (u *userspaceTCPStack) readOutboundLoop() {
	for {
		pkt := u.ep.ReadContext(u.ctx)
		if pkt == nil {
			return
		}
		view := pkt.ToView()
		raw := view.AsSlice()
		if len(raw) >= 20 && (raw[0]>>4) == 4 {
			out := make([]byte, len(raw))
			copy(out, raw)
			var dstIP [4]byte
			copy(dstIP[:], out[16:20])
			if u.sendBack != nil {
				u.sendBack(dstIP, out)
			}
		}
		view.Release()
		pkt.DecRef()
	}
}

func (u *userspaceTCPStack) relayTCP(clientConn *gonet.TCPConn, dstIP [4]byte, dstPort uint16) {
	defer clientConn.Close()

	var targetAddr string
	if dstPort == 53 {
		targetAddr = "1.1.1.1:53"
	} else {
		targetAddr = fmt.Sprintf("%d.%d.%d.%d:%d", dstIP[0], dstIP[1], dstIP[2], dstIP[3], dstPort)
	}

	dialer := net.Dialer{Timeout: 10 * time.Second}
	remoteConn, err := dialer.DialContext(u.ctx, "tcp4", targetAddr)
	if err != nil {
		return
	}
	defer remoteConn.Close()
	if tc, ok := remoteConn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}

	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(remoteConn, clientConn)
		if cw, ok := remoteConn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(clientConn, remoteConn)
		_ = clientConn.CloseWrite()
		done <- struct{}{}
	}()
	<-done
	select {
	case <-done:
	case <-time.After(1500 * time.Millisecond):
	}
}

func (u *userspaceTCPStack) Close() {
	u.closeOnce.Do(func() {
		u.cancel()
		u.ep.Close()
		u.st.Close()
		log.Printf("[UserspaceNAT] Pure-Go TCP/IP NAT stack closed.")
	})
}
