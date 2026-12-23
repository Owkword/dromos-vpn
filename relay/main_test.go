package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func TestRelayKnockAndMOBIKERoaming(t *testing.T) {
	srv := NewRelayServer()

	// Bind local ephemeral UDP sockets for test
	c500, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer c500.Close()
	c4500, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer c4500.Close()
	srv.conn500 = c500
	srv.conn4500 = c4500

	// Simulated Home PC socket
	homePC, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer homePC.Close()

	// Simulated iPhone sockets (Wi-Fi then 5G roam!)
	iphoneWiFi, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer iphoneWiFi.Close()
	iphone5G, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer iphone5G.Close()

	codeHash := sha256.Sum256([]byte("dromos-ike-code:812077"))
	authKey := sha256.Sum256([]byte("dromos-ike-auth:deadbeef"))

	// 1. Register Home PC
	reg := make([]byte, 72)
	copy(reg[0:8], magicReg[:])
	copy(reg[8:40], codeHash[:])
	copy(reg[40:72], authKey[:])
	srv.HandleUDP(4500, homePC.LocalAddr().(*net.UDPAddr), reg)

	// Drain ACK on homePC
	_ = homePC.SetReadDeadline(time.Now().Add(2 * time.Second))
	ackBuf := make([]byte, 64)
	n, _, err := homePC.ReadFromUDP(ackBuf)
	if err != nil || n != 8 || [8]byte(ackBuf[:8]) != magicAck {
		t.Fatalf("expected DROMACK1, got err=%v n=%d", err, n)
	}

	// 2. Authenticated HTTP /knock from iPhone
	ts := time.Now().Unix()
	chHex := hex.EncodeToString(codeHash[:])
	mac := hmac.New(sha256.New, authKey[:])
	mac.Write([]byte(chHex + ":" + strconv.FormatInt(ts, 10)))
	body, _ := json.Marshal(knockRequest{
		CodeHash: chHex,
		Ts:       ts,
		HMAC:     hex.EncodeToString(mac.Sum(nil)),
	})
	req := httptest.NewRequest(http.MethodPost, "/knock", bytes.NewReader(body))
	req.RemoteAddr = "127.0.0.1:54321"
	rec := httptest.NewRecorder()
	srv.HandleKnockHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("knock failed: %d %s", rec.Code, rec.Body.String())
	}

	// 3. iPhone sends IKE_SA_INIT on UDP 4500 (4-byte zero marker + 8-byte SPI_i + rest)
	ikeInit := make([]byte, 40)
	binary.BigEndian.PutUint32(ikeInit[0:4], 0)
	binary.BigEndian.PutUint64(ikeInit[4:12], 0x1122334455667788)
	srv.HandleUDP(4500, iphoneWiFi.LocalAddr().(*net.UDPAddr), ikeInit)

	// Home PC should receive wrapped DROMPKT1
	_ = homePC.SetReadDeadline(time.Now().Add(2 * time.Second))
	pktBuf := make([]byte, 256)
	n, _, err = homePC.ReadFromUDP(pktBuf)
	if err != nil || n != 14+len(ikeInit) || [8]byte(pktBuf[:8]) != magicPkt {
		t.Fatalf("homePC did not receive DROMPKT1: err=%v n=%d", err, n)
	}
	cid := binary.BigEndian.Uint32(pktBuf[10:14])

	// 4. Home PC registers ESP SPI = 0xAABBCCDD for this clientID
	espReg := make([]byte, 16)
	copy(espReg[0:8], magicEsp[:])
	binary.BigEndian.PutUint32(espReg[8:12], cid)
	binary.BigEndian.PutUint32(espReg[12:16], 0xAABBCCDD)
	srv.HandleUDP(4500, homePC.LocalAddr().(*net.UDPAddr), espReg)

	// 5. iPhone roams to 5G (different UDP socket/port!) and sends ESP packet with SPI 0xAABBCCDD
	espPkt := make([]byte, 24)
	binary.BigEndian.PutUint32(espPkt[0:4], 0xAABBCCDD)
	srv.HandleUDP(4500, iphone5G.LocalAddr().(*net.UDPAddr), espPkt)

	// Drain on Home PC
	_, _, err = homePC.ReadFromUDP(pktBuf)
	if err != nil {
		t.Fatalf("homePC missed roamed ESP: %v", err)
	}

	// 6. Home PC sends reply -> MUST land on iphone5G (new roamed address), not old Wi-Fi socket!
	reply := make([]byte, 14+12)
	copy(reply[0:8], magicPkt[:])
	binary.BigEndian.PutUint16(reply[8:10], 4500)
	binary.BigEndian.PutUint32(reply[10:14], cid)
	copy(reply[14:], []byte("esp-response"))
	srv.HandleUDP(4500, homePC.LocalAddr().(*net.UDPAddr), reply)

	_ = iphone5G.SetReadDeadline(time.Now().Add(2 * time.Second))
	got := make([]byte, 64)
	n, _, err = iphone5G.ReadFromUDP(got)
	if err != nil || string(got[:n]) != "esp-response" {
		t.Fatalf("roamed iPhone 5G socket did not receive reply: err=%v got=%q", err, string(got[:n]))
	}
}
