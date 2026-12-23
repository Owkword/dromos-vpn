package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"net"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Pure-Go RFC 7296 IKEv2 + RFC 4106 ESP (AES-256-GCM-16 + ECP-256 + MOBIKE) responder.
// Designed for native iOS (iOS 17-27) com.apple.vpn.managed IKEv2 profiles with zero external
// daemons and zero paid Apple Developer entitlements. Supports both direct UDP 500/4500
// (LAN / UPnP) and outbound registration to the stateless blind UDP-4500 relay.

const (
	ikeNextNone         = 0
	ikeNextSA           = 33
	ikeNextKE           = 34
	ikeNextIDi          = 35
	ikeNextIDr          = 36
	ikeNextAUTH         = 39
	ikeNextNonce        = 40
	ikeNextNotify       = 41
	ikeNextDelete       = 42
	ikeNextTSi          = 44
	ikeNextTSr          = 45
	ikeNextSK           = 46
	ikeNextCP           = 47

	ikeExInit          = 34
	ikeExAuth          = 35
	ikeExCreateChildSA = 36
	ikeExInformational = 37

	ikeFlagInitiator = 0x08
	ikeFlagResponse  = 0x20

	notifyNATDetSrc       = 16388
	notifyNATDetDst       = 16389
	notifyMOBIKESupported = 16396
	notifyUpdateSAAddrs   = 16400

	ikeTransformEncr = 1
	ikeTransformPRF  = 2
	ikeTransformInt  = 3
	ikeTransformDH   = 4
	ikeTransformESN  = 5

	encrAESGCM16  = 20
	prfHMACSHA256 = 5
	dhGroupECP256 = 19

	dromosDefaultIKEPSK = "DromosVPN-Universal-IKEv2-PSK-v1"
)

var (
	relayMagicReg = [8]byte{'D', 'R', 'O', 'M', 'R', 'E', 'G', '1'}
	relayMagicPkt = [8]byte{'D', 'R', 'O', 'M', 'P', 'K', 'T', '1'}
	relayMagicEsp = [8]byte{'D', 'R', 'O', 'M', 'E', 'S', 'P', '1'}

	ikeDirect500Ready  atomic.Bool
	ikeDirect4500Ready atomic.Bool
	ikeRelayReady      atomic.Bool
	ikeClientConnected atomic.Bool
	ikeConnectedUnix   atomic.Int64
)

func isIKEDirectReady() bool {
	return ikeDirect500Ready.Load() && ikeDirect4500Ready.Load()
}

func isIKEClientConnected() (bool, int64) {
	if !ikeClientConnected.Load() {
		return false, 0
	}
	return true, ikeConnectedUnix.Load()
}

func diagnoseBusyUDPPort(port int) string {
	if runtime.GOOS != "windows" {
		return ""
	}
	out, err := exec.Command("netstat", "-ano", "-p", "UDP").Output()
	if err != nil {
		return ""
	}
	needle := ":" + strconv.Itoa(port)
	seen := make(map[string]bool)
	var owners []string
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		local := fields[1]
		if !strings.HasSuffix(local, needle) {
			continue
		}
		pid := fields[len(fields)-1]
		if pid == "" || pid == "0" || seen[pid] {
			continue
		}
		seen[pid] = true
		desc := "PID " + pid
		if tlOut, err := exec.Command("tasklist", "/FI", "PID eq "+pid, "/SVC", "/FO", "CSV", "/NH").Output(); err == nil {
			txt := strings.TrimSpace(string(tlOut))
			if txt != "" && !strings.HasPrefix(txt, "INFO:") {
				firstLine := strings.Split(txt, "\n")[0]
				parts := strings.Split(strings.TrimSpace(firstLine), "\",\"")
				if len(parts) >= 3 {
					img := strings.Trim(parts[0], "\"")
					svcs := strings.Trim(parts[2], "\"")
					desc = fmt.Sprintf("PID %s (%s | Services: %s)", pid, img, svcs)
				} else {
					desc = fmt.Sprintf("PID %s (%s)", pid, strings.TrimSpace(firstLine))
				}
			}
		}
		owners = append(owners, desc)
	}
	if len(owners) == 0 {
		return ""
	}
	return " [Held by: " + strings.Join(owners, "; ") + "]"
}

type ikePayload struct {
	pType byte
	data  []byte
}

type winDivertPeerMeta struct {
	valid    bool
	localIP  [4]byte
	ifIdx    uint32
	subIfIdx uint32
}

type ikeSession struct {
	mu sync.Mutex

	spiI uint64
	spiR uint64
	ni   []byte
	nr   []byte

	initReqRaw  []byte
	initRespRaw []byte

	skD    []byte
	skEi   []byte
	saltEi [4]byte
	skEr   []byte
	saltEr [4]byte
	skPi   []byte
	skPr   []byte

	aeadIn  cipher.AEAD
	aeadOut cipher.AEAD

	espSPIIn  uint32 // SPI iPhone sends to us
	espSPIOut uint32 // SPI we send to iPhone
	espIn     cipher.AEAD
	espSaltIn [4]byte
	espOut    cipher.AEAD
	espSaltOut [4]byte
	espSeqOut uint32

	// Routing reply info: either direct UDP/WinDivert or via blind relay (clientID > 0)
	viaRelay    bool
	clientID    uint32
	peerPort    uint16
	peerAddr    *net.UDPAddr
	wdMeta      winDivertPeerMeta
	lastSeen    time.Time
	established bool
	rxPackets   uint64
	txPackets   uint64
	rxErrCount  uint64
}

type ikeResponder struct {
	ctx        context.Context
	psk        []byte
	serverID   string
	clientIP   [4]byte
	dnsIP      [4]byte
	nat        *hostNATEngine
	holder     *activeSessionHolder
	relayAddr  *net.UDPAddr
	relayConn  *net.UDPConn
	direct500  *net.UDPConn
	direct4500 *net.UDPConn
	wd         *winDivertBridge

	mu        sync.RWMutex
	byIKESPI  map[uint64]*ikeSession
	byESPSPI  map[uint32]*ikeSession
	active    *ikeSession
}

func startIKEv2Server(ctx context.Context, code, fingerprint, relayHostPort string, nat *hostNATEngine, ikeHolder *activeSessionHolder) {
	ikeDirect500Ready.Store(false)
	ikeDirect4500Ready.Store(false)
	ikeRelayReady.Store(false)
	ikeClientConnected.Store(false)
	ikeConnectedUnix.Store(0)

	r := &ikeResponder{
		ctx:      ctx,
		psk:      []byte(dromosDefaultIKEPSK),
		serverID: "dromos.vpn",
		clientIP: [4]byte{10, 7, 0, 3},
		dnsIP:    [4]byte{1, 1, 1, 1},
		nat:      nat,
		holder:   ikeHolder,
		byIKESPI: make(map[uint64]*ikeSession),
		byESPSPI: make(map[uint32]*ikeSession),
	}

	// On Windows, prefer signed WinDivert WFP capture on UDP 500/4500 so inbound ESP packets
	// are NEVER swallowed by Windows tcpip.sys IPsec and IKEEXT doesn't need to be disabled.
	if runtime.GOOS == "windows" {
		if wb, err := startWinDivertIKE(ctx, r); err == nil && wb != nil {
			r.wd = wb
			ikeDirect500Ready.Store(true)
			ikeDirect4500Ready.Store(true)
			go func() {
				<-ctx.Done()
				ikeDirect500Ready.Store(false)
				ikeDirect4500Ready.Store(false)
			}()
			log.Printf("[iOS/IKEv2] Native IKEv2/ESP responder active via WinDivert WFP on UDP 500/4500 (virtual client 10.7.0.3)")
		} else if err != nil {
			log.Printf("[iOS/IKEv2] WinDivert unavailable (%v); falling back to standard UDP 500/4500 sockets.", err)
		}
	}

	if r.wd == nil {
		// Direct local UDP 500 & 4500 listeners (Linux / macOS / fallback)
		if c500, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 500}); err == nil {
			r.direct500 = c500
			ikeDirect500Ready.Store(true)
			go func() {
				<-ctx.Done()
				ikeDirect500Ready.Store(false)
				_ = c500.Close()
			}()
			go r.serveDirectUDP(500, c500)
		} else {
			owner := diagnoseBusyUDPPort(500)
			log.Printf("[iOS/IKEv2] Notice: local UDP 500 busy%s (%v) - stop that service/app for direct LAN test, or use blind UDP-4500 relay.", owner, err)
		}
		if c4500, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 4500}); err == nil {
			r.direct4500 = c4500
			ikeDirect4500Ready.Store(true)
			go func() {
				<-ctx.Done()
				ikeDirect4500Ready.Store(false)
				_ = c4500.Close()
			}()
			go r.serveDirectUDP(4500, c4500)
			log.Printf("[iOS/IKEv2] Native IKEv2/ESP responder active on UDP 500/4500 (virtual client 10.7.0.3)")
		} else {
			owner := diagnoseBusyUDPPort(4500)
			log.Printf("[iOS/IKEv2] Notice: local UDP 4500 busy%s (%v) - stop that service/app for direct LAN test, or use blind UDP-4500 relay.", owner, err)
		}
	}

	// Best-effort automatic UPnP port mapping (UDP 500 & 4500) so 5G/away Wi-Fi works with zero cloud server
	go startUPnPPortMapper(ctx)

	// Optional outbound registration to stateless blind UDP-4500 relay (works behind CGNAT/Double-NAT)
	relayHostPort = strings.TrimSpace(relayHostPort)
	if relayHostPort != "" {
		if !strings.Contains(relayHostPort, ":") {
			relayHostPort += ":4500"
		}
		go r.runRelayBridge(code, fingerprint, relayHostPort)
	}
}

func (r *ikeResponder) serveDirectUDP(port uint16, conn *net.UDPConn) {
	buf := make([]byte, 4096)
	for {
		n, src, err := conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		pkt := make([]byte, n)
		copy(pkt, buf[:n])
		r.handlePacket(false, 0, port, src, pkt)
	}
}

func (r *ikeResponder) runRelayBridge(code, fingerprint, relayHostPort string) {
	codeHash := sha256.Sum256([]byte("dromos-ike-code:" + strings.TrimSpace(code)))
	authKey := sha256.Sum256([]byte("dromos-ike-auth:" + strings.ToLower(strings.TrimSpace(fingerprint))))

	regPkt := make([]byte, 72)
	copy(regPkt[0:8], relayMagicReg[:])
	copy(regPkt[8:40], codeHash[:])
	copy(regPkt[40:72], authKey[:])

	for r.ctx.Err() == nil {
		raddr, err := net.ResolveUDPAddr("udp4", relayHostPort)
		if err != nil {
			sleepWithContext(r.ctx, 5*time.Second)
			continue
		}
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
		if err != nil {
			sleepWithContext(r.ctx, 3*time.Second)
			continue
		}

		r.mu.Lock()
		r.relayAddr = raddr
		r.relayConn = conn
		r.mu.Unlock()

		log.Printf("[iOS/IKEv2] Registering Home PC [%s] with blind UDP-4500 relay at %s...", code, relayHostPort)
		_, _ = conn.WriteToUDP(regPkt, raddr)
		ikeRelayReady.Store(true)

		stopHb := make(chan struct{})
		go func() {
			ticker := time.NewTicker(15 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-r.ctx.Done():
					_ = conn.Close()
					return
				case <-stopHb:
					return
				case <-ticker.C:
					_, _ = conn.WriteToUDP(regPkt, raddr)
				}
			}
		}()

		buf := make([]byte, 4096)
		for r.ctx.Err() == nil {
			n, _, err := conn.ReadFromUDP(buf)
			if err != nil {
				break
			}
			if n > 14 && [8]byte(buf[:8]) == relayMagicPkt {
				origPort := binary.BigEndian.Uint16(buf[8:10])
				cid := binary.BigEndian.Uint32(buf[10:14])
				payload := make([]byte, n-14)
				copy(payload, buf[14:n])
				r.handlePacket(true, cid, origPort, raddr, payload)
			}
		}
		close(stopHb)
		ikeRelayReady.Store(false)
		_ = conn.Close()
		sleepWithContext(r.ctx, 2*time.Second)
	}
}

func (r *ikeResponder) sendRawReply(sess *ikeSession, port uint16, payload []byte) error {
	if sess.viaRelay {
		r.mu.RLock()
		rc := r.relayConn
		ra := r.relayAddr
		r.mu.RUnlock()
		if rc == nil || ra == nil {
			return errors.New("relay not connected")
		}
		wrapped := make([]byte, 14+len(payload))
		copy(wrapped[0:8], relayMagicPkt[:])
		binary.BigEndian.PutUint16(wrapped[8:10], port)
		binary.BigEndian.PutUint32(wrapped[10:14], sess.clientID)
		copy(wrapped[14:], payload)
		_, err := rc.WriteToUDP(wrapped, ra)
		return err
	}
	if r.wd != nil && sess.wdMeta.valid && sess.peerAddr != nil {
		return r.wd.SendUDP(sess.wdMeta, port, sess.peerAddr, payload)
	}
	if port == 500 && r.direct500 != nil && sess.peerAddr != nil {
		_, err := r.direct500.WriteToUDP(payload, sess.peerAddr)
		return err
	}
	if r.direct4500 != nil && sess.peerAddr != nil {
		_, err := r.direct4500.WriteToUDP(payload, sess.peerAddr)
		return err
	}
	return errors.New("no direct UDP socket")
}

func (r *ikeResponder) registerESPSPIWithRelay(clientID, espSPI uint32) {
	r.mu.RLock()
	rc := r.relayConn
	ra := r.relayAddr
	r.mu.RUnlock()
	if rc == nil || ra == nil {
		return
	}
	msg := make([]byte, 16)
	copy(msg[0:8], relayMagicEsp[:])
	binary.BigEndian.PutUint32(msg[8:12], clientID)
	binary.BigEndian.PutUint32(msg[12:16], espSPI)
	_, _ = rc.WriteToUDP(msg, ra)
}

func (r *ikeResponder) handlePacket(viaRelay bool, clientID uint32, port uint16, src *net.UDPAddr, data []byte) {
	r.handlePacketWithMeta(viaRelay, clientID, port, src, data, winDivertPeerMeta{})
}

func (r *ikeResponder) handlePacketWithMeta(viaRelay bool, clientID uint32, port uint16, src *net.UDPAddr, data []byte, meta winDivertPeerMeta) {
	if len(data) == 1 && data[0] == 0xff {
		// NAT-T keepalive
		return
	}

	// Port 4500 distinguishes IKEv2 (4-byte zero Non-ESP marker) vs ESP (non-zero 4-byte SPI)
	if port == 4500 {
		if len(data) < 8 {
			return
		}
		if binary.BigEndian.Uint32(data[0:4]) != 0 {
			r.handleESPInbound(viaRelay, clientID, src, data, meta)
			return
		}
		data = data[4:]
	}

	if len(data) < 28 {
		return
	}
	spiI := binary.BigEndian.Uint64(data[0:8])
	exType := data[18]
	flags := data[19]
	msgID := binary.BigEndian.Uint32(data[20:24])
	totalLen := int(binary.BigEndian.Uint32(data[24:28]))
	if totalLen > len(data) || totalLen < 28 {
		return
	}
	data = data[:totalLen]
	if (flags & ikeFlagResponse) != 0 {
		return
	}

	switch exType {
	case ikeExInit:
		r.handleIKESAInit(viaRelay, clientID, port, src, spiI, msgID, data, meta)
	case ikeExAuth:
		r.handleIKEAuth(viaRelay, clientID, port, src, spiI, msgID, data, meta)
	case ikeExInformational:
		r.handleIKEInformational(viaRelay, clientID, port, src, spiI, msgID, data, meta)
	}
}

func (r *ikeResponder) handleIKESAInit(viaRelay bool, clientID uint32, port uint16, src *net.UDPAddr, spiI uint64, msgID uint32, raw []byte, meta winDivertPeerMeta) {
	payloads, err := parseIKEPayloads(raw[16], raw[28:])
	if err != nil {
		return
	}
	var saData, keData, niData []byte
	for _, p := range payloads {
		switch p.pType {
		case ikeNextSA:
			saData = p.data
		case ikeNextKE:
			keData = p.data
		case ikeNextNonce:
			niData = p.data
		}
	}
	if len(saData) < 8 || len(keData) < 4 || len(niData) < 16 {
		return
	}

	dhGroup := binary.BigEndian.Uint16(keData[0:2])
	if dhGroup != dhGroupECP256 {
		log.Printf("[iOS/IKEv2] Ignoring unsupported DH group %d (expected ECP-256 / group 19)", dhGroup)
		return
	}
	clientPubRaw := keData[4:]
	if len(clientPubRaw) != 64 {
		return
	}

	// RFC 5903 ECP-256 KE data is raw 64-byte X||Y; Go ecdh expects 0x04 || X || Y
	uncompressed := make([]byte, 65)
	uncompressed[0] = 0x04
	copy(uncompressed[1:], clientPubRaw)
	clientPub, err := ecdh.P256().NewPublicKey(uncompressed)
	if err != nil {
		return
	}
	srvPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return
	}
	sharedSecret, err := srvPriv.ECDH(clientPub)
	if err != nil {
		return
	}
	srvPubBytes := srvPriv.PublicKey().Bytes()[1:] // strip 0x04 -> 64B X||Y

	// Find proposal number offering AES-256-GCM-16 + PRF-HMAC-SHA256 + DH-19
	propNum, ok := findMatchingIKEProposal(saData)
	if !ok {
		log.Printf("[iOS/IKEv2] No AES-256-GCM + SHA256 + ECP-256 proposal found in IKE_SA_INIT")
		return
	}

	var spiRBytes [8]byte
	_, _ = rand.Read(spiRBytes[:])
	spiR := binary.BigEndian.Uint64(spiRBytes[:])
	nr := make([]byte, 32)
	_, _ = rand.Read(nr)

	// Derive IKE SA keys
	skeyseed := hmacSHA256(append(append([]byte{}, niData...), nr...), sharedSecret)
	seed := make([]byte, 0, len(niData)+len(nr)+16)
	seed = append(seed, niData...)
	seed = append(seed, nr...)
	var spib [16]byte
	binary.BigEndian.PutUint64(spib[0:8], spiI)
	binary.BigEndian.PutUint64(spib[8:16], spiR)
	seed = append(seed, spib[:]...)

	// SK_d(32) | SK_ei(32)+salt(4) | SK_er(32)+salt(4) | SK_pi(32) | SK_pr(32) = 168 bytes
	keyMat := prfPlusSHA256(skeyseed, seed, 32+36+36+32+32)
	sess := &ikeSession{
		spiI:     spiI,
		spiR:     spiR,
		ni:       append([]byte{}, niData...),
		nr:       nr,
		skD:      append([]byte{}, keyMat[0:32]...),
		skEi:     append([]byte{}, keyMat[32:64]...),
		skEr:     append([]byte{}, keyMat[68:100]...),
		skPi:     append([]byte{}, keyMat[104:136]...),
		skPr:     append([]byte{}, keyMat[136:168]...),
		viaRelay: viaRelay,
		clientID: clientID,
		peerPort: port,
		peerAddr: cloneNetUDPAddr(src),
		wdMeta:   meta,
		lastSeen: time.Now(),
	}
	copy(sess.saltEi[:], keyMat[64:68])
	copy(sess.saltEr[:], keyMat[100:104])

	blkIn, err := aes.NewCipher(sess.skEi)
	if err != nil {
		return
	}
	sess.aeadIn, err = cipher.NewGCM(blkIn)
	if err != nil {
		return
	}
	blkOut, err := aes.NewCipher(sess.skEr)
	if err != nil {
		return
	}
	sess.aeadOut, err = cipher.NewGCM(blkOut)
	if err != nil {
		return
	}

	// Build IKE_SA_INIT response: SA + KE + Nonce + NAT_DETECTION_SRC + NAT_DETECTION_DST
	saResp := buildIKESAResponse(propNum)
	keResp := make([]byte, 4+len(srvPubBytes))
	binary.BigEndian.PutUint16(keResp[0:2], dhGroupECP256)
	copy(keResp[4:], srvPubBytes)

	// Force NAT-T (UDP 4500) by advertising a distinct destination hash so ESP always uses UDP 4500
	natSrc := buildNotifyPayload(0, notifyNATDetSrc, nil, natDetHash(spiI, spiR, net.IPv4(10, 7, 0, 1), port))
	natDst := buildNotifyPayload(0, notifyNATDetDst, nil, natDetHash(spiI, spiR, net.IPv4(10, 7, 0, 99), 4500))

	respPayloads := []ikePayload{
		{pType: ikeNextSA, data: saResp},
		{pType: ikeNextKE, data: keResp},
		{pType: ikeNextNonce, data: nr},
		{pType: ikeNextNotify, data: natSrc},
		{pType: ikeNextNotify, data: natDst},
	}
	respRaw := encodeIKEMessage(spiI, spiR, ikeExInit, ikeFlagResponse, msgID, respPayloads)

	sess.initReqRaw = append([]byte{}, raw...)
	sess.initRespRaw = append([]byte{}, respRaw...)

	r.mu.Lock()
	r.byIKESPI[spiI] = sess
	r.mu.Unlock()

	wire := respRaw
	if port == 4500 {
		wire = append([]byte{0, 0, 0, 0}, respRaw...)
	}
	_ = r.sendRawReply(sess, port, wire)
}

func (r *ikeResponder) handleIKEAuth(viaRelay bool, clientID uint32, port uint16, src *net.UDPAddr, spiI uint64, msgID uint32, raw []byte, meta winDivertPeerMeta) {
	r.mu.RLock()
	sess := r.byIKESPI[spiI]
	r.mu.RUnlock()
	if sess == nil {
		return
	}

	sess.mu.Lock()
	defer sess.mu.Unlock()

	innerPayloads, err := decryptSKMessage(sess.aeadIn, sess.saltEi, raw)
	if err != nil {
		log.Printf("[iOS/IKEv2] IKE_AUTH decrypt failed: %v", err)
		return
	}

	var idiData, authData, childSAData []byte
	for _, p := range innerPayloads {
		switch p.pType {
		case ikeNextIDi:
			idiData = p.data
		case ikeNextAUTH:
			authData = p.data
		case ikeNextSA:
			childSAData = p.data
		}
	}
	if len(idiData) < 4 || len(authData) < 4+32 || len(childSAData) < 12 {
		return
	}
	if authData[0] != 2 { // Method 2 = Shared Key Message Integrity Code
		log.Printf("[iOS/IKEv2] Unsupported AUTH method %d (expected PSK method 2)", authData[0])
		return
	}

	// Verify client PSK AUTH
	expectedClientAuth := computeIKEPSKAuth(r.psk, sess.initReqRaw, sess.nr, sess.skPi, idiData)
	if !hmac.Equal(expectedClientAuth, authData[4:]) {
		log.Printf("[iOS/IKEv2] Client PSK AUTH verification failed!")
		return
	}

	// Parse Child SA proposal (ESP AES-256-GCM-16) and client's inbound ESP SPI
	childPropNum, clientESPSPI, ok := findMatchingChildESPProposal(childSAData)
	if !ok {
		log.Printf("[iOS/IKEv2] No ESP AES-256-GCM-16 proposal found in IKE_AUTH")
		return
	}

	var ourESPSPIBytes [4]byte
	_, _ = rand.Read(ourESPSPIBytes[:])
	ourESPSPI := binary.BigEndian.Uint32(ourESPSPIBytes[:])
	if ourESPSPI == 0 {
		ourESPSPI = 0x10203040
	}

	// Derive Child SA ESP keys: KEYMAT = prf+(SK_d, Ni | Nr) -> 36B (i->r) + 36B (r->i)
	childSeed := append(append([]byte{}, sess.ni...), sess.nr...)
	childKM := prfPlusSHA256(sess.skD, childSeed, 72)

	blkIn, err := aes.NewCipher(childKM[0:32])
	if err != nil {
		return
	}
	espIn, err := cipher.NewGCM(blkIn)
	if err != nil {
		return
	}
	blkOut, err := aes.NewCipher(childKM[36:68])
	if err != nil {
		return
	}
	espOut, err := cipher.NewGCM(blkOut)
	if err != nil {
		return
	}

	sess.espSPIIn = ourESPSPI
	sess.espSPIOut = clientESPSPI
	sess.espIn = espIn
	copy(sess.espSaltIn[:], childKM[32:36])
	sess.espOut = espOut
	copy(sess.espSaltOut[:], childKM[68:72])
	sess.espSeqOut = 0
	sess.viaRelay = viaRelay
	sess.clientID = clientID
	sess.peerPort = port
	sess.peerAddr = cloneNetUDPAddr(src)
	if meta.valid {
		sess.wdMeta = meta
	}
	sess.lastSeen = time.Now()
	sess.established = true

	// Build IDr (FQDN = type 2) + AUTH_r + CP(Reply: 10.7.0.3, mask /24, DNS 10.7.0.1) + Child SA + TSi + TSr + MOBIKE
	idrData := make([]byte, 4+len(r.serverID))
	idrData[0] = 2 // ID_FQDN
	copy(idrData[4:], r.serverID)

	authR := make([]byte, 4+32)
	authR[0] = 2
	copy(authR[4:], computeIKEPSKAuth(r.psk, sess.initRespRaw, sess.ni, sess.skPr, idrData))

	cpReply := buildCPReply(r.clientIP, [4]byte{255, 255, 255, 0}, r.dnsIP)
	childSAResp := buildChildESPSAResponse(childPropNum, ourESPSPI)
	tsiResp := buildTSIPv4(r.clientIP, r.clientIP)
	tsrResp := buildTSIPv4([4]byte{0, 0, 0, 0}, [4]byte{255, 255, 255, 255})
	mobikeNotify := buildNotifyPayload(0, notifyMOBIKESupported, nil, nil)

	respInner := []ikePayload{
		{pType: ikeNextIDr, data: idrData},
		{pType: ikeNextAUTH, data: authR},
		{pType: ikeNextCP, data: cpReply},
		{pType: ikeNextSA, data: childSAResp},
		{pType: ikeNextTSi, data: tsiResp},
		{pType: ikeNextTSr, data: tsrResp},
		{pType: ikeNextNotify, data: mobikeNotify},
	}

	respRaw, err := encryptSKMessage(sess.spiI, sess.spiR, ikeExAuth, ikeFlagResponse, msgID, sess.aeadOut, sess.saltEr, respInner)
	if err != nil {
		return
	}

	r.mu.Lock()
	r.byESPSPI[ourESPSPI] = sess
	r.active = sess
	r.mu.Unlock()
	ikeClientConnected.Store(true)
	ikeConnectedUnix.Store(time.Now().Unix())

	if viaRelay {
		r.registerESPSPIWithRelay(clientID, ourESPSPI)
	}

	// Hook outbound IPv4 packets destined to 10.7.0.3 into ESP encryption -> iPhone
	r.holder.Set(func(pkt []byte) error {
		return r.sendESPOutbound(sess, pkt)
	})

	wire := respRaw
	if port == 4500 {
		wire = append([]byte{0, 0, 0, 0}, respRaw...)
	}
	_ = r.sendRawReply(sess, port, wire)
	log.Printf("[iOS/IKEv2] iPhone connected via native IKEv2/ESP (port=%d, peer=%v, SPI_in=%08x, SPI_out=%08x)! Virtual IP 10.7.0.3 active (MOBIKE enabled).",
		port, sess.peerAddr, ourESPSPI, clientESPSPI)
}

func (r *ikeResponder) handleIKEInformational(viaRelay bool, clientID uint32, port uint16, src *net.UDPAddr, spiI uint64, msgID uint32, raw []byte, meta winDivertPeerMeta) {
	r.mu.RLock()
	sess := r.byIKESPI[spiI]
	r.mu.RUnlock()
	if sess == nil {
		return
	}

	sess.mu.Lock()
	defer sess.mu.Unlock()

	innerPayloads, err := decryptSKMessage(sess.aeadIn, sess.saltEi, raw)
	if err != nil {
		return
	}

	// Update peer address on DPD or MOBIKE UPDATE_SA_ADDRESSES
	sess.viaRelay = viaRelay
	sess.clientID = clientID
	sess.peerPort = port
	sess.peerAddr = cloneNetUDPAddr(src)
	if meta.valid {
		sess.wdMeta = meta
	}
	sess.lastSeen = time.Now()

	var respPayloads []ikePayload
	isDelete := false
	for _, p := range innerPayloads {
		if p.pType == ikeNextDelete {
			isDelete = true
		} else if p.pType == ikeNextNotify && len(p.data) >= 4 {
			nt := binary.BigEndian.Uint16(p.data[2:4])
			if nt == notifyUpdateSAAddrs {
				log.Printf("[iOS/IKEv2] MOBIKE network switch handled seamlessly (Wi-Fi <-> 5G).")
			}
		}
	}

	respRaw, err := encryptSKMessage(sess.spiI, sess.spiR, ikeExInformational, ikeFlagResponse, msgID, sess.aeadOut, sess.saltEr, respPayloads)
	if err != nil {
		return
	}
	wire := respRaw
	if port == 4500 {
		wire = append([]byte{0, 0, 0, 0}, respRaw...)
	}
	_ = r.sendRawReply(sess, port, wire)

	if isDelete {
		log.Printf("[iOS/IKEv2] iPhone disconnected cleanly.")
		r.mu.Lock()
		delete(r.byIKESPI, spiI)
		if sess.espSPIIn != 0 {
			delete(r.byESPSPI, sess.espSPIIn)
		}
		if r.active == sess {
			r.active = nil
			ikeClientConnected.Store(false)
			ikeConnectedUnix.Store(0)
		}
		r.mu.Unlock()
	}
}

func (r *ikeResponder) handleESPInbound(viaRelay bool, clientID uint32, src *net.UDPAddr, esp []byte, meta winDivertPeerMeta) {
	// Minimum ESP AES-GCM-16: 4B SPI + 4B Seq + 8B IV + 16B Tag = 32 bytes
	if len(esp) < 32 {
		return
	}
	spi := binary.BigEndian.Uint32(esp[0:4])
	r.mu.RLock()
	sess := r.byESPSPI[spi]
	r.mu.RUnlock()
	if sess == nil || sess.espIn == nil {
		log.Printf("[iOS/IKEv2] ESP drop: unknown SPI %08x from %v (len=%d)", spi, src, len(esp))
		return
	}

	var nonce [12]byte
	copy(nonce[0:4], sess.espSaltIn[:])
	copy(nonce[4:12], esp[8:16])

	plain, err := sess.espIn.Open(nil, nonce[:], esp[16:], esp[0:8])
	if err != nil || len(plain) < 22 {
		nErr := atomic.AddUint64(&sess.rxErrCount, 1)
		if nErr <= 5 {
			log.Printf("[iOS/IKEv2] ESP decrypt failed #%d (SPI=%08x len=%d err=%v)", nErr, spi, len(esp), err)
		}
		return
	}

	// Dynamic address refresh on authenticated ESP packet (zero-drop roaming)
	sess.mu.Lock()
	sess.viaRelay = viaRelay
	sess.clientID = clientID
	sess.peerPort = 4500
	sess.peerAddr = cloneNetUDPAddr(src)
	if meta.valid {
		sess.wdMeta = meta
	}
	sess.lastSeen = time.Now()
	sess.mu.Unlock()

	nextHdr := plain[len(plain)-1]
	padLen := int(plain[len(plain)-2])
	if padLen+2 > len(plain) {
		return
	}
	if nextHdr != 4 { // NextHeader 4 = IPv4
		nErr := atomic.AddUint64(&sess.rxErrCount, 1)
		if nErr <= 5 {
			log.Printf("[iOS/IKEv2] ESP non-IPv4 packet ignored (nextHdr=%d len=%d)", nextHdr, len(plain))
		}
		return
	}
	innerIPv4 := plain[:len(plain)-2-padLen]
	if len(innerIPv4) >= 20 && (innerIPv4[0]>>4) == 4 {
		nRx := atomic.AddUint64(&sess.rxPackets, 1)
		if nRx <= 5 {
			log.Printf("[iOS/IKEv2] ESP RX #%d: proto=%d %d.%d.%d.%d -> %d.%d.%d.%d (%dB)",
				nRx, innerIPv4[9],
				innerIPv4[12], innerIPv4[13], innerIPv4[14], innerIPv4[15],
				innerIPv4[16], innerIPv4[17], innerIPv4[18], innerIPv4[19], len(innerIPv4))
		}
		r.nat.HandlePacketFromClient(innerIPv4)
	}
}

func (r *ikeResponder) sendESPOutbound(sess *ikeSession, innerIPv4 []byte) error {
	if sess == nil || sess.espOut == nil || len(innerIPv4) < 20 {
		return nil
	}
	seq := atomic.AddUint32(&sess.espSeqOut, 1)

	// Pad to 4-byte boundary: inner + padding + padLen(1) + nextHdr(1=4 for IPv4)
	padLen := (4 - ((len(innerIPv4) + 2) % 4)) % 4
	plain := make([]byte, len(innerIPv4)+padLen+2)
	copy(plain, innerIPv4)
	for i := 0; i < padLen; i++ {
		plain[len(innerIPv4)+i] = byte(i + 1)
	}
	plain[len(plain)-2] = byte(padLen)
	plain[len(plain)-1] = 4 // IPv4

	var iv [8]byte
	binary.BigEndian.PutUint64(iv[:], uint64(seq))
	var nonce [12]byte
	copy(nonce[0:4], sess.espSaltOut[:])
	copy(nonce[4:12], iv[:])

	out := make([]byte, 16, 16+len(plain)+16)
	binary.BigEndian.PutUint32(out[0:4], sess.espSPIOut)
	binary.BigEndian.PutUint32(out[4:8], seq)
	copy(out[8:16], iv[:])
	out = sess.espOut.Seal(out, nonce[:], plain, out[0:8])

	err := r.sendRawReply(sess, 4500, out)
	nTx := atomic.AddUint64(&sess.txPackets, 1)
	if nTx <= 5 || err != nil {
		log.Printf("[iOS/IKEv2] ESP TX #%d: proto=%d %d.%d.%d.%d -> %d.%d.%d.%d (%dB, err=%v)",
			nTx, innerIPv4[9],
			innerIPv4[12], innerIPv4[13], innerIPv4[14], innerIPv4[15],
			innerIPv4[16], innerIPv4[17], innerIPv4[18], innerIPv4[19], len(innerIPv4), err)
	}
	return err
}

// ============================================================================
// IKEv2 BINARY CODEC & CRYPTO HELPERS (RFC 7296 / RFC 4106)
// ============================================================================

func hmacSHA256(key, data []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(data)
	return m.Sum(nil)
}

func prfPlusSHA256(key, seed []byte, outLen int) []byte {
	out := make([]byte, 0, outLen+32)
	var prev []byte
	for i := byte(1); len(out) < outLen; i++ {
		m := hmac.New(sha256.New, key)
		m.Write(prev)
		m.Write(seed)
		m.Write([]byte{i})
		prev = m.Sum(nil)
		out = append(out, prev...)
	}
	return out[:outLen]
}

func computeIKEPSKAuth(psk, initMsgRaw, peerNonce, skP, idPayloadData []byte) []byte {
	idHash := hmacSHA256(skP, idPayloadData)
	signedOctets := make([]byte, 0, len(initMsgRaw)+len(peerNonce)+len(idHash))
	signedOctets = append(signedOctets, initMsgRaw...)
	signedOctets = append(signedOctets, peerNonce...)
	signedOctets = append(signedOctets, idHash...)
	keyPad := hmacSHA256(psk, []byte("Key Pad for IKEv2"))
	return hmacSHA256(keyPad, signedOctets)
}

func natDetHash(spiI, spiR uint64, ip net.IP, port uint16) []byte {
	h := sha1.New()
	var buf [22]byte
	binary.BigEndian.PutUint64(buf[0:8], spiI)
	binary.BigEndian.PutUint64(buf[8:16], spiR)
	copy(buf[16:20], ip.To4())
	binary.BigEndian.PutUint16(buf[20:22], port)
	h.Write(buf[:])
	return h.Sum(nil)
}

func parseIKEPayloads(firstType byte, body []byte) ([]ikePayload, error) {
	var out []ikePayload
	curType := firstType
	off := 0
	for curType != ikeNextNone {
		if off+4 > len(body) {
			return nil, errors.New("truncated IKE payload header")
		}
		nextType := body[off]
		pLen := int(binary.BigEndian.Uint16(body[off+2 : off+4]))
		if pLen < 4 || off+pLen > len(body) {
			return nil, errors.New("invalid IKE payload length")
		}
		out = append(out, ikePayload{
			pType: curType,
			data:  body[off+4 : off+pLen],
		})
		off += pLen
		curType = nextType
	}
	return out, nil
}

func encodeIKEPayloads(payloads []ikePayload) (byte, []byte) {
	if len(payloads) == 0 {
		return ikeNextNone, nil
	}
	var body []byte
	for i, p := range payloads {
		nextType := byte(ikeNextNone)
		if i+1 < len(payloads) {
			nextType = payloads[i+1].pType
		}
		var hdr [4]byte
		hdr[0] = nextType
		binary.BigEndian.PutUint16(hdr[2:4], uint16(4+len(p.data)))
		body = append(body, hdr[:]...)
		body = append(body, p.data...)
	}
	return payloads[0].pType, body
}

func encodeIKEMessage(spiI, spiR uint64, exType, flags byte, msgID uint32, payloads []ikePayload) []byte {
	firstType, body := encodeIKEPayloads(payloads)
	msg := make([]byte, 28+len(body))
	binary.BigEndian.PutUint64(msg[0:8], spiI)
	binary.BigEndian.PutUint64(msg[8:16], spiR)
	msg[16] = firstType
	msg[17] = 0x20 // IKEv2
	msg[18] = exType
	msg[19] = flags
	binary.BigEndian.PutUint32(msg[20:24], msgID)
	binary.BigEndian.PutUint32(msg[24:28], uint32(len(msg)))
	copy(msg[28:], body)
	return msg
}

func decryptSKMessage(aead cipher.AEAD, salt [4]byte, raw []byte) ([]ikePayload, error) {
	if len(raw) < 28+4+8+16 || raw[16] != ikeNextSK {
		return nil, errors.New("missing SK payload")
	}
	innerFirstType := raw[28]
	skLen := int(binary.BigEndian.Uint16(raw[30:32]))
	if skLen < 4+8+16 || 28+skLen > len(raw) {
		return nil, errors.New("invalid SK payload length")
	}
	iv := raw[32:40]
	ct := raw[40 : 28+skLen]
	aad := raw[0:32]

	var nonce [12]byte
	copy(nonce[0:4], salt[:])
	copy(nonce[4:12], iv)

	plain, err := aead.Open(nil, nonce[:], ct, aad)
	if err != nil {
		return nil, err
	}
	if len(plain) < 1 {
		return nil, errors.New("empty SK plaintext")
	}
	padLen := int(plain[len(plain)-1])
	if padLen+1 > len(plain) {
		return nil, errors.New("invalid SK padding")
	}
	return parseIKEPayloads(innerFirstType, plain[:len(plain)-1-padLen])
}

func encryptSKMessage(spiI, spiR uint64, exType, flags byte, msgID uint32, aead cipher.AEAD, salt [4]byte, inner []ikePayload) ([]byte, error) {
	innerFirst, innerBody := encodeIKEPayloads(inner)
	// Plaintext = innerBody + 1B padLen (0)
	plain := append(innerBody, 0x00)

	var iv [8]byte
	_, _ = rand.Read(iv[:])
	var nonce [12]byte
	copy(nonce[0:4], salt[:])
	copy(nonce[4:12], iv[:])

	skLen := 4 + 8 + len(plain) + aead.Overhead()
	totalLen := 28 + skLen
	hdr := make([]byte, 32)
	binary.BigEndian.PutUint64(hdr[0:8], spiI)
	binary.BigEndian.PutUint64(hdr[8:16], spiR)
	hdr[16] = ikeNextSK
	hdr[17] = 0x20
	hdr[18] = exType
	hdr[19] = flags
	binary.BigEndian.PutUint32(hdr[20:24], msgID)
	binary.BigEndian.PutUint32(hdr[24:28], uint32(totalLen))
	hdr[28] = innerFirst
	binary.BigEndian.PutUint16(hdr[30:32], uint16(skLen))

	ct := aead.Seal(nil, nonce[:], plain, hdr)
	out := make([]byte, 0, totalLen)
	out = append(out, hdr...)
	out = append(out, iv[:]...)
	out = append(out, ct...)
	return out, nil
}

func findMatchingIKEProposal(saData []byte) (byte, bool) {
	off := 0
	for off+8 <= len(saData) {
		lastSub := saData[off]
		pLen := int(binary.BigEndian.Uint16(saData[off+2 : off+4]))
		if pLen < 8 || off+pLen > len(saData) {
			break
		}
		propNum := saData[off+4]
		spiSz := int(saData[off+6])
		numTransforms := int(saData[off+7])
		tOff := off + 8 + spiSz
		var hasEncr, hasPRF, hasDH bool
		for i := 0; i < numTransforms && tOff+8 <= off+pLen; i++ {
			tLen := int(binary.BigEndian.Uint16(saData[tOff+2 : tOff+4]))
			if tLen < 8 || tOff+tLen > off+pLen {
				break
			}
			tType := saData[tOff+4]
			tID := binary.BigEndian.Uint16(saData[tOff+6 : tOff+8])
			if tType == ikeTransformEncr && tID == encrAESGCM16 {
				if tLen >= 12 && binary.BigEndian.Uint16(saData[tOff+8:tOff+10]) == 0x800e && binary.BigEndian.Uint16(saData[tOff+10:tOff+12]) == 256 {
					hasEncr = true
				}
			} else if tType == ikeTransformPRF && tID == prfHMACSHA256 {
				hasPRF = true
			} else if tType == ikeTransformDH && tID == dhGroupECP256 {
				hasDH = true
			}
			tOff += tLen
		}
		if hasEncr && hasPRF && hasDH {
			return propNum, true
		}
		off += pLen
		if lastSub == 0 {
			break
		}
	}
	return 0, false
}

func buildIKESAResponse(propNum byte) []byte {
	// 3 transforms: ENCR AES-256-GCM-16 (12B), PRF HMAC-SHA256 (8B), DH ECP-256 (8B)
	tEncr := []byte{3, 0, 0, 12, ikeTransformEncr, 0, 0, encrAESGCM16, 0x80, 0x0e, 0x01, 0x00}
	tPRF := []byte{3, 0, 0, 8, ikeTransformPRF, 0, 0, prfHMACSHA256}
	tDH := []byte{0, 0, 0, 8, ikeTransformDH, 0, 0, dhGroupECP256}
	pLen := 8 + len(tEncr) + len(tPRF) + len(tDH)
	prop := make([]byte, 0, pLen)
	prop = append(prop, 0, 0, byte(pLen>>8), byte(pLen), propNum, 1, 0, 3) // proto 1 = IKE
	prop = append(prop, tEncr...)
	prop = append(prop, tPRF...)
	prop = append(prop, tDH...)
	return prop
}

func findMatchingChildESPProposal(saData []byte) (byte, uint32, bool) {
	off := 0
	for off+8 <= len(saData) {
		lastSub := saData[off]
		pLen := int(binary.BigEndian.Uint16(saData[off+2 : off+4]))
		if pLen < 8 || off+pLen > len(saData) {
			break
		}
		propNum := saData[off+4]
		protoID := saData[off+5]
		spiSz := int(saData[off+6])
		numTransforms := int(saData[off+7])
		if protoID == 3 && spiSz == 4 && off+12 <= off+pLen {
			clientSPI := binary.BigEndian.Uint32(saData[off+8 : off+12])
			tOff := off + 8 + spiSz
			hasEncr := false
			for i := 0; i < numTransforms && tOff+8 <= off+pLen; i++ {
				tLen := int(binary.BigEndian.Uint16(saData[tOff+2 : tOff+4]))
				if tLen < 8 || tOff+tLen > off+pLen {
					break
				}
				tType := saData[tOff+4]
				tID := binary.BigEndian.Uint16(saData[tOff+6 : tOff+8])
				if tType == ikeTransformEncr && tID == encrAESGCM16 {
					if tLen >= 12 && binary.BigEndian.Uint16(saData[tOff+8:tOff+10]) == 0x800e && binary.BigEndian.Uint16(saData[tOff+10:tOff+12]) == 256 {
						hasEncr = true
					}
				}
				tOff += tLen
			}
			if hasEncr {
				return propNum, clientSPI, true
			}
		}
		off += pLen
		if lastSub == 0 {
			break
		}
	}
	return 0, 0, false
}

func buildChildESPSAResponse(propNum byte, spi uint32) []byte {
	tEncr := []byte{3, 0, 0, 12, ikeTransformEncr, 0, 0, encrAESGCM16, 0x80, 0x0e, 0x01, 0x00}
	tESN := []byte{0, 0, 0, 8, ikeTransformESN, 0, 0, 0} // No ESN
	pLen := 8 + 4 + len(tEncr) + len(tESN)
	prop := make([]byte, 0, pLen)
	prop = append(prop, 0, 0, byte(pLen>>8), byte(pLen), propNum, 3, 4, 2) // proto 3 = ESP, spiSz = 4
	var sb [4]byte
	binary.BigEndian.PutUint32(sb[:], spi)
	prop = append(prop, sb[:]...)
	prop = append(prop, tEncr...)
	prop = append(prop, tESN...)
	return prop
}

func buildNotifyPayload(protoID byte, notifyType uint16, spi, data []byte) []byte {
	out := make([]byte, 4+len(spi)+len(data))
	out[0] = protoID
	out[1] = byte(len(spi))
	binary.BigEndian.PutUint16(out[2:4], notifyType)
	copy(out[4:], spi)
	copy(out[4+len(spi):], data)
	return out
}

func buildCPReply(ip, mask, dns [4]byte) []byte {
	// CFG_REPLY (2) + 3B reserved +
	//   INTERNAL_IP4_ADDRESS (1, 4B) +
	//   INTERNAL_IP4_NETMASK (2, 4B) +
	//   INTERNAL_IP4_DNS (3, 4B) +
	//   INTERNAL_IP4_DNS (3, 4B -> 8.8.8.8) +
	//   INTERNAL_IP4_SUBNET (13, 8B -> 0.0.0.0/0.0.0.0)
	out := make([]byte, 4+8+8+8+8+12)
	out[0] = 2 // CFG_REPLY
	// INTERNAL_IP4_ADDRESS (1)
	binary.BigEndian.PutUint16(out[4:6], 1)
	binary.BigEndian.PutUint16(out[6:8], 4)
	copy(out[8:12], ip[:])
	// INTERNAL_IP4_NETMASK (2)
	binary.BigEndian.PutUint16(out[12:14], 2)
	binary.BigEndian.PutUint16(out[14:16], 4)
	copy(out[16:20], mask[:])
	// INTERNAL_IP4_DNS (3) primary
	binary.BigEndian.PutUint16(out[20:22], 3)
	binary.BigEndian.PutUint16(out[22:24], 4)
	copy(out[24:28], dns[:])
	// INTERNAL_IP4_DNS (3) secondary (8.8.8.8)
	binary.BigEndian.PutUint16(out[28:30], 3)
	binary.BigEndian.PutUint16(out[30:32], 4)
	copy(out[32:36], []byte{8, 8, 8, 8})
	// INTERNAL_IP4_SUBNET (13) full tunnel 0.0.0.0/0.0.0.0
	binary.BigEndian.PutUint16(out[36:38], 13)
	binary.BigEndian.PutUint16(out[38:40], 8)
	// bytes 40..48 already 0.0.0.0 / 0.0.0.0
	return out
}

func buildTSIPv4(startIP, endIP [4]byte) []byte {
	// 1 TS entry (16B): type=7(TS_IPV4_ADDR_RANGE), proto=0(any), len=16, startPort=0, endPort=65535
	out := make([]byte, 4+16)
	out[0] = 1
	out[4] = 7
	out[5] = 0
	binary.BigEndian.PutUint16(out[6:8], 16)
	binary.BigEndian.PutUint16(out[8:10], 0)
	binary.BigEndian.PutUint16(out[10:12], 65535)
	copy(out[12:16], startIP[:])
	copy(out[16:20], endIP[:])
	return out
}

func cloneNetUDPAddr(a *net.UDPAddr) *net.UDPAddr {
	if a == nil {
		return nil
	}
	ip := make(net.IP, len(a.IP))
	copy(ip, a.IP)
	return &net.UDPAddr{IP: ip, Port: a.Port, Zone: a.Zone}
}

func formatIKECodeHashAndAuth(code, fingerprint string) (string, string) {
	ch := sha256.Sum256([]byte("dromos-ike-code:" + strings.TrimSpace(code)))
	ak := sha256.Sum256([]byte("dromos-ike-auth:" + strings.ToLower(strings.TrimSpace(fingerprint))))
	return fmt.Sprintf("%x", ch[:]), fmt.Sprintf("%x", ak[:])
}
