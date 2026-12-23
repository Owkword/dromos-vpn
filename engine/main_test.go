package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestExtractWSSTokenIgnoresDirectFallbacks(t *testing.T) {
	legacyPayload := "192.168.1.50:443#abcdef;203.0.113.10:443#abcdef;wss://foo.lhr.life#abcdef;wss://bar-baz.trycloudflare.com#abcdef"
	got := extractWSSToken(legacyPayload)
	want := "wss://bar-baz.trycloudflare.com#abcdef"
	if got != want {
		t.Fatalf("extractWSSToken() = %q, want %q", got, want)
	}

	directOnly := "192.168.1.50:443#abcdef;203.0.113.10:443#abcdef"
	if got := extractWSSToken(directOnly); got != "" {
		t.Fatalf("expected empty for direct-only tokens, got %q", got)
	}
}

func TestParseWSSToken(t *testing.T) {
	h, p, fp, err := parseWSSToken("wss://abc-123.trycloudflare.com#0123456789ABCDEF")
	if err != nil {
		t.Fatalf("parseWSSToken failed: %v", err)
	}
	if h != "abc-123.trycloudflare.com" || p != "443" || fp != "0123456789abcdef" {
		t.Fatalf("unexpected parse: %q %q %q", h, p, fp)
	}
}

func TestRendezvousEncryptDecrypt(t *testing.T) {
	code := "482916"
	pair := "wss://demo-host.trycloudflare.com#deadbeef"
	enc, err := encryptPairingPayload(code, pair)
	if err != nil {
		t.Fatalf("encrypt failed: %v", err)
	}
	dec, ts, err := decryptPairingPayload(code, enc)
	if err != nil {
		t.Fatalf("decrypt failed: %v", err)
	}
	if dec != pair || ts <= 0 {
		t.Fatalf("decrypt mismatch: got %q ts=%d", dec, ts)
	}
}

func TestActiveSessionHolderClearGuard(t *testing.T) {
	h := &activeSessionHolder{}
	var called int
	id1 := h.Set(func([]byte) error { called = 1; return nil })
	id2 := h.Set(func([]byte) error { called = 2; return nil })
	// Clearing stale session id1 must NOT clobber active session id2
	h.Clear(id1)
	_ = h.Send([]byte("pkt"))
	if called != 2 {
		t.Fatalf("expected active session 2, got %d", called)
	}
	h.Clear(id2)
	called = 0
	_ = h.Send([]byte("pkt"))
	if called != 0 {
		t.Fatalf("expected cleared session, got %d", called)
	}
}

func TestWSFrameRoundTrip(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	payload := bytes.Repeat([]byte{0x45, 0x00, 0xAB, 0xCD}, 100)
	var mu sync.Mutex
	errCh := make(chan error, 1)
	go func() {
		errCh <- writeWSFrameWithDeadline(c1, &mu, 0x02, payload, true, 2*time.Second)
	}()

	op, got, err := readWSFrame(bufio.NewReader(c2))
	if err != nil {
		t.Fatalf("readWSFrame failed: %v", err)
	}
	if werr := <-errCh; werr != nil {
		t.Fatalf("writeWSFrameWithDeadline failed: %v", werr)
	}
	if op != 0x02 || !bytes.Equal(got, payload) {
		t.Fatalf("frame mismatch: op=%d len=%d", op, len(got))
	}
}

func TestDeriveVLESSUUID(t *testing.T) {
	fp := "0123456789abcdef0123456789abcdef11111111111111111111111111111111"
	u, s := deriveVLESSUUID(fp)
	want := "01234567-89ab-cdef-0123-456789abcdef"
	if s != want {
		t.Fatalf("deriveVLESSUUID = %q, want %q", s, want)
	}
	if u[0] != 0x01 || u[15] != 0xef {
		t.Fatalf("unexpected uuid bytes: %x", u)
	}
}

func TestVLESSWebSocketTCPEcho(t *testing.T) {
	// Spin up local TCP echo server
	echoLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("echo listen: %v", err)
	}
	defer echoLn.Close()
	go func() {
		c, err := echoLn.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = io.Copy(c, c)
	}()
	echoPort := echoLn.Addr().(*net.TCPAddr).Port

	fp := "0123456789abcdef0123456789abcdef00000000000000000000000000000000"
	uuidBytes, _ := deriveVLESSUUID(fp)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handleVLESSWebSocket(ctx, w, r, uuidBytes)
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial test server: %v", err)
	}
	defer conn.Close()

	req := "GET /vless HTTP/1.1\r\nHost: " + addr + "\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatalf("write upgrade: %v", err)
	}
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil || !strings.Contains(status, "101") {
		t.Fatalf("bad upgrade status: %q err=%v", status, err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read header: %v", err)
		}
		if strings.TrimSpace(line) == "" {
			break
		}
	}

	// Build VLESS v0 TCP header targeting 127.0.0.1:echoPort + payload "hello-dromos-ios"
	var pkt bytes.Buffer
	pkt.WriteByte(0x00)                  // version 0
	pkt.Write(uuidBytes[:])              // 16B UUID
	pkt.WriteByte(0x00)                  // addons len 0
	pkt.WriteByte(0x01)                  // cmd TCP
	var pb [2]byte
	binary.BigEndian.PutUint16(pb[:], uint16(echoPort))
	pkt.Write(pb[:])                     // port
	pkt.WriteByte(0x01)                  // addrType IPv4
	pkt.Write([]byte{127, 0, 0, 1})      // 127.0.0.1
	pkt.WriteString("hello-dromos-ios")  // initial payload

	var mu sync.Mutex
	if err := writeWSFrameWithDeadline(conn, &mu, 0x02, pkt.Bytes(), true, 2*time.Second); err != nil {
		t.Fatalf("write vless frame: %v", err)
	}

	// Read VLESS response header [0x00, 0x00] + echoed payload
	var got bytes.Buffer
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for got.Len() < 2+len("hello-dromos-ios") {
		op, payload, err := readWSFrame(br)
		if err != nil {
			t.Fatalf("readWSFrame: %v", err)
		}
		if op == 0x02 {
			got.Write(payload)
		}
	}
	raw := got.Bytes()
	if raw[0] != 0x00 || raw[1] != 0x00 {
		t.Fatalf("bad VLESS response header: %x", raw[:2])
	}
	if string(raw[2:]) != "hello-dromos-ios" {
		t.Fatalf("echo mismatch: got %q", string(raw[2:]))
	}
}

func TestIKEv2FullHandshakeAndESPRoundTrip(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Bind local UDP sockets to simulate client <-> responder
	srvConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer srvConn.Close()
	cliConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer cliConn.Close()

	holder := &activeSessionHolder{}
	resp := &ikeResponder{
		ctx:        ctx,
		psk:        []byte(dromosDefaultIKEPSK),
		serverID:   "dromos.vpn",
		clientIP:   [4]byte{10, 7, 0, 3},
		dnsIP:      [4]byte{10, 7, 0, 1},
		holder:     holder,
		direct4500: srvConn,
		byIKESPI:   make(map[uint64]*ikeSession),
		byESPSPI:   make(map[uint32]*ikeSession),
	}

	// Client generates ECP-256 keypair and IKE_SA_INIT
	cliPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cliPubRaw := cliPriv.PublicKey().Bytes()[1:]
	spiI := uint64(0x0102030405060708)
	ni := bytes.Repeat([]byte{0xAA}, 32)

	keInit := make([]byte, 4+64)
	binary.BigEndian.PutUint16(keInit[0:2], dhGroupECP256)
	copy(keInit[4:], cliPubRaw)

	initReq := encodeIKEMessage(spiI, 0, ikeExInit, ikeFlagInitiator, 0, []ikePayload{
		{pType: ikeNextSA, data: buildIKESAResponse(1)},
		{pType: ikeNextKE, data: keInit},
		{pType: ikeNextNonce, data: ni},
	})

	resp.handlePacket(false, 0, 4500, cliConn.LocalAddr().(*net.UDPAddr), append([]byte{0, 0, 0, 0}, initReq...))

	_ = cliConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 4096)
	n, _, err := cliConn.ReadFromUDP(buf)
	if err != nil || n < 32 {
		t.Fatalf("did not receive IKE_SA_INIT response: err=%v n=%d", err, n)
	}
	initResp := append([]byte{}, buf[4:n]...) // strip 4B zero non-ESP marker (copy!)
	spiR := binary.BigEndian.Uint64(initResp[8:16])
	initRespPayloads, err := parseIKEPayloads(initResp[16], initResp[28:])
	if err != nil {
		t.Fatalf("parse IKE_SA_INIT response: %v", err)
	}
	var srvPubRaw, nr []byte
	for _, p := range initRespPayloads {
		if p.pType == ikeNextKE {
			srvPubRaw = p.data[4:]
		} else if p.pType == ikeNextNonce {
			nr = p.data
		}
	}
	if len(srvPubRaw) != 64 || len(nr) < 16 {
		t.Fatalf("missing KE/Nonce in IKE_SA_INIT response")
	}

	// Client derives shared secret and IKE SA keys
	srvPub, err := ecdh.P256().NewPublicKey(append([]byte{0x04}, srvPubRaw...))
	if err != nil {
		t.Fatal(err)
	}
	shared, err := cliPriv.ECDH(srvPub)
	if err != nil {
		t.Fatal(err)
	}
	skeyseed := hmacSHA256(append(append([]byte{}, ni...), nr...), shared)
	var spib [16]byte
	binary.BigEndian.PutUint64(spib[0:8], spiI)
	binary.BigEndian.PutUint64(spib[8:16], spiR)
	seed := append(append(append([]byte{}, ni...), nr...), spib[:]...)
	km := prfPlusSHA256(skeyseed, seed, 168)
	skD := km[0:32]
	skEi, skEr := km[32:64], km[68:100]
	var saltEi, saltEr [4]byte
	copy(saltEi[:], km[64:68])
	copy(saltEr[:], km[100:104])
	skPi, skPr := km[104:136], km[136:168]

	blkEi, _ := aes.NewCipher(skEi)
	aeadEi, _ := cipher.NewGCM(blkEi)
	blkEr, _ := aes.NewCipher(skEr)
	aeadEr, _ := cipher.NewGCM(blkEr)

	// Build IKE_AUTH request
	idi := append([]byte{2, 0, 0, 0}, []byte("iphone@dromos.vpn")...)
	authI := append([]byte{2, 0, 0, 0}, computeIKEPSKAuth([]byte(dromosDefaultIKEPSK), initReq, nr, skPi, idi)...)
	clientESPSPI := uint32(0xCAFEBABE)
	authReq, err := encryptSKMessage(spiI, spiR, ikeExAuth, ikeFlagInitiator, 1, aeadEi, saltEi, []ikePayload{
		{pType: ikeNextIDi, data: idi},
		{pType: ikeNextAUTH, data: authI},
		{pType: ikeNextSA, data: buildChildESPSAResponse(1, clientESPSPI)},
	})
	if err != nil {
		t.Fatal(err)
	}

	resp.handlePacket(false, 0, 4500, cliConn.LocalAddr().(*net.UDPAddr), append([]byte{0, 0, 0, 0}, authReq...))

	n, _, err = cliConn.ReadFromUDP(buf)
	if err != nil || n < 32 {
		t.Fatalf("did not receive IKE_AUTH response: err=%v n=%d", err, n)
	}
	authRespPayloads, err := decryptSKMessage(aeadEr, saltEr, buf[4:n])
	if err != nil {
		t.Fatalf("decrypt IKE_AUTH response: %v", err)
	}

	var gotIDr, gotAuthR, gotCP []byte
	var hasMOBIKE bool
	for _, p := range authRespPayloads {
		switch p.pType {
		case ikeNextIDr:
			gotIDr = p.data
		case ikeNextAUTH:
			gotAuthR = p.data
		case ikeNextCP:
			gotCP = p.data
		case ikeNextNotify:
			if len(p.data) >= 4 && binary.BigEndian.Uint16(p.data[2:4]) == notifyMOBIKESupported {
				hasMOBIKE = true
			}
		}
	}
	if !hasMOBIKE || len(gotCP) < 28 {
		t.Fatalf("expected MOBIKE and CP reply, got mobike=%v cpLen=%d", hasMOBIKE, len(gotCP))
	}
	wantAuthR := computeIKEPSKAuth([]byte(dromosDefaultIKEPSK), initResp, ni, skPr, gotIDr)
	if !bytes.Equal(wantAuthR, gotAuthR[4:]) {
		t.Fatalf("server AUTH_r verification failed")
	}

	// Verify outbound ESP encryption to client (10.7.0.3) decrypts cleanly with Child KEYMAT
	childKM := prfPlusSHA256(skD, append(append([]byte{}, ni...), nr...), 72)
	blkOut, _ := aes.NewCipher(childKM[36:68])
	cliESPIn, _ := cipher.NewGCM(blkOut)
	var cliESPSalt [4]byte
	copy(cliESPSalt[:], childKM[68:72])

	fakeIPv4 := make([]byte, 28)
	fakeIPv4[0] = 0x45
	binary.BigEndian.PutUint16(fakeIPv4[2:4], 28)
	fakeIPv4[16], fakeIPv4[17], fakeIPv4[18], fakeIPv4[19] = 10, 7, 0, 3

	if err := holder.Send(fakeIPv4); err != nil {
		t.Fatalf("send outbound ESP: %v", err)
	}
	n, _, err = cliConn.ReadFromUDP(buf)
	if err != nil || n < 32 {
		t.Fatalf("client did not receive ESP packet: err=%v n=%d", err, n)
	}
	esp := buf[:n]
	if binary.BigEndian.Uint32(esp[0:4]) != clientESPSPI {
		t.Fatalf("wrong ESP SPI: got %x", binary.BigEndian.Uint32(esp[0:4]))
	}
	var espNonce [12]byte
	copy(espNonce[0:4], cliESPSalt[:])
	copy(espNonce[4:12], esp[8:16])
	plain, err := cliESPIn.Open(nil, espNonce[:], esp[16:], esp[0:8])
	if err != nil {
		t.Fatalf("decrypt ESP failed: %v", err)
	}
	padLen := int(plain[len(plain)-2])
	gotIPv4 := plain[:len(plain)-2-padLen]
	if !bytes.Equal(gotIPv4, fakeIPv4) {
		t.Fatalf("ESP inner IPv4 mismatch")
	}
}
