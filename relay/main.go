package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Stateless blind UDP-500/4500 IKEv2/ESP relay for Dromos VPN.
//
// How it works (zero decryption, zero exit traffic on relay IP):
//  1. Each Home PC sends periodic UDP packets to :4500 prefixed with 8-byte magic
//     "DROMREG1" + 32-byte codeHash (SHA256("dromos-ike-code:" + code)) + 32-byte authKey
//     (SHA256("dromos-ike-auth:" + fingerprint)). This keeps the Home PC's NAT pinhole open.
//  2. When a user taps Connect on their iPhone, the Dromos Web UI sends an HTTP POST /knock
//     with {codeHash, ts, hmac: HMAC-SHA256(authKey, codeHash + ":" + ts)}. The relay validates
//     the HMAC and records a short-lived pending route: clientPublicIP -> codeHash.
//  3. When the iPhone's kernel IKEv2 sends IKE_SA_INIT on UDP 500 or 4500, the relay extracts
//     the 8-byte Initiator SPI (IKE_SPI_i), binds IKE_SPI_i -> (HomePC, iPhoneAddr), and
//     encapsulates the raw IKEv2/ESP packet to the Home PC wrapped in:
//       "DROMPKT1" (8B) | origPort (2B: 500 or 4500) | clientID (4B) | rawPacket...
//  4. When the Home PC sends back "DROMPKT1" | origPort (2B) | clientID (4B) | rawPacket...,
//     the relay unwraps and sends rawPacket directly to the iPhone's latest UDP address.
//  5. MOBIKE (Wi-Fi <-> 5G seamless roaming): whenever an already-bound IKE_SPI_i or ESP_SPI
//     arrives from a NEW iPhone IP/port, the relay updates clientAddr on the fly without dropping!

var (
	magicReg = [8]byte{'D', 'R', 'O', 'M', 'R', 'E', 'G', '1'}
	magicAck = [8]byte{'D', 'R', 'O', 'M', 'A', 'C', 'K', '1'}
	magicPkt = [8]byte{'D', 'R', 'O', 'M', 'P', 'K', 'T', '1'}
	magicEsp = [8]byte{'D', 'R', 'O', 'M', 'E', 'S', 'P', '1'} // HomePC registers ESP SPI -> clientID
)

type hostRegistration struct {
	codeHash [32]byte
	authKey  [32]byte
	addr     *net.UDPAddr
	lastSeen time.Time
}

type knockEntry struct {
	codeHash  [32]byte
	expiresAt time.Time
}

type clientSession struct {
	id         uint32
	codeHash   [32]byte
	ikeSPI     uint64
	espSPI     uint32
	addr500    *net.UDPAddr
	addr4500   *net.UDPAddr
	lastActive time.Time
}

type RelayServer struct {
	mu           sync.RWMutex
	hosts        map[[32]byte]*hostRegistration
	knocksByIP   map[string]*knockEntry
	lastKnock    *knockEntry
	sessionsByID map[uint32]*clientSession
	byIKESPI     map[uint64]*clientSession
	byESPSPI     map[uint32]*clientSession
	nextClientID uint32

	conn500  *net.UDPConn
	conn4500 *net.UDPConn
}

func NewRelayServer() *RelayServer {
	return &RelayServer{
		hosts:        make(map[[32]byte]*hostRegistration),
		knocksByIP:   make(map[string]*knockEntry),
		sessionsByID: make(map[uint32]*clientSession),
		byIKESPI:     make(map[uint64]*clientSession),
		byESPSPI:     make(map[uint32]*clientSession),
		nextClientID: 1,
	}
}

func (r *RelayServer) HandleUDP(port uint16, src *net.UDPAddr, data []byte) {
	if len(data) < 8 {
		return
	}

	// 1. Home PC registration heartbeat: "DROMREG1" (8) + codeHash (32) + authKey (32)
	if len(data) >= 72 && [8]byte(data[:8]) == magicReg {
		var codeHash, authKey [32]byte
		copy(codeHash[:], data[8:40])
		copy(authKey[:], data[40:72])
		r.mu.Lock()
		r.hosts[codeHash] = &hostRegistration{
			codeHash: codeHash,
			authKey:  authKey,
			addr:     cloneUDPAddr(src),
			lastSeen: time.Now(),
		}
		r.mu.Unlock()
		if r.conn4500 != nil {
			_, _ = r.conn4500.WriteToUDP(magicAck[:], src)
		}
		return
	}

	// 2. Home PC announces inbound ESP SPI for MOBIKE tracking: "DROMESP1"(8) + clientID(4) + espSPI(4)
	if len(data) >= 16 && [8]byte(data[:8]) == magicEsp {
		cid := binary.BigEndian.Uint32(data[8:12])
		espSPI := binary.BigEndian.Uint32(data[12:16])
		r.mu.Lock()
		if sess, ok := r.sessionsByID[cid]; ok {
			if sess.espSPI != 0 {
				delete(r.byESPSPI, sess.espSPI)
			}
			sess.espSPI = espSPI
			if espSPI != 0 {
				r.byESPSPI[espSPI] = sess
			}
		}
		r.mu.Unlock()
		return
	}

	// 3. Home PC returning a raw IKEv2/ESP packet to iPhone: "DROMPKT1"(8) + origPort(2) + clientID(4) + payload
	if len(data) > 14 && [8]byte(data[:8]) == magicPkt {
		origPort := binary.BigEndian.Uint16(data[8:10])
		cid := binary.BigEndian.Uint32(data[10:14])
		payload := data[14:]
		r.mu.RLock()
		sess := r.sessionsByID[cid]
		var dst *net.UDPAddr
		if sess != nil {
			if origPort == 500 && sess.addr500 != nil {
				dst = sess.addr500
			} else if sess.addr4500 != nil {
				dst = sess.addr4500
			} else {
				dst = sess.addr500
			}
		}
		r.mu.RUnlock()
		if dst == nil {
			return
		}
		if origPort == 500 && r.conn500 != nil {
			_, _ = r.conn500.WriteToUDP(payload, dst)
		} else if r.conn4500 != nil {
			_, _ = r.conn4500.WriteToUDP(payload, dst)
		}
		return
	}

	// 4. Incoming packet from iPhone (standard IKEv2 on port 500/4500 or NAT-T ESP on port 4500)
	r.forwardFromClient(port, src, data)
}

func (r *RelayServer) forwardFromClient(port uint16, src *net.UDPAddr, data []byte) {
	isNATKeepalive := len(data) == 1 && data[0] == 0xff
	if isNATKeepalive {
		return
	}

	var isIKE bool
	var ikeSPI uint64
	var espSPI uint32

	if port == 500 {
		if len(data) < 28 {
			return
		}
		isIKE = true
		ikeSPI = binary.BigEndian.Uint64(data[0:8])
	} else {
		// Port 4500: 4 zero bytes = Non-ESP marker -> IKEv2; otherwise first 4 bytes = ESP SPI
		if len(data) >= 32 && binary.BigEndian.Uint32(data[0:4]) == 0 {
			isIKE = true
			ikeSPI = binary.BigEndian.Uint64(data[4:12])
		} else if len(data) >= 8 {
			espSPI = binary.BigEndian.Uint32(data[0:4])
		} else {
			return
		}
	}

	srcIP := src.IP.String()
	now := time.Now()

	r.mu.Lock()
	var sess *clientSession
	if isIKE {
		sess = r.byIKESPI[ikeSPI]
	} else if espSPI != 0 {
		sess = r.byESPSPI[espSPI]
	}

	if sess == nil && isIKE {
		// Bind a brand-new IKEv2 session using the authenticated /knock for this iPhone's IP
		// (or recent 15s knock fallback if cellular CGNAT uses a different egress IP for UDP vs TCP)
		kn, ok := r.knocksByIP[srcIP]
		if (!ok || !now.Before(kn.expiresAt)) && r.lastKnock != nil && now.Before(r.lastKnock.expiresAt) {
			if r.lastKnock.expiresAt.Sub(now) > 75*time.Second { // within 15s of knock (90s TTL)
				kn = r.lastKnock
				ok = true
			}
		}
		if ok && now.Before(kn.expiresAt) {
			if _, hostOK := r.hosts[kn.codeHash]; hostOK {
				cid := r.nextClientID
				r.nextClientID++
				sess = &clientSession{
					id:         cid,
					codeHash:   kn.codeHash,
					ikeSPI:     ikeSPI,
					lastActive: now,
				}
				r.sessionsByID[cid] = sess
				r.byIKESPI[ikeSPI] = sess
				log.Printf("[Relay] Bound iPhone %s (port %d, cid=%d) to Home PC", srcIP, port, cid)
			}
		}
	}

	if sess == nil {
		r.mu.Unlock()
		return
	}

	// Dynamic MOBIKE roaming update: always refresh latest iPhone IP:port
	if port == 500 {
		sess.addr500 = cloneUDPAddr(src)
	} else {
		sess.addr4500 = cloneUDPAddr(src)
	}
	sess.lastActive = now

	host := r.hosts[sess.codeHash]
	var hostAddr *net.UDPAddr
	if host != nil && now.Sub(host.lastSeen) < 2*time.Minute {
		hostAddr = host.addr
	}
	cid := sess.id
	r.mu.Unlock()

	if hostAddr == nil || r.conn4500 == nil {
		return
	}

	wrapped := make([]byte, 14+len(data))
	copy(wrapped[0:8], magicPkt[:])
	binary.BigEndian.PutUint16(wrapped[8:10], port)
	binary.BigEndian.PutUint32(wrapped[10:14], cid)
	copy(wrapped[14:], data)
	_, _ = r.conn4500.WriteToUDP(wrapped, hostAddr)
}

type knockRequest struct {
	CodeHash string `json:"codeHash"`
	Ts       int64  `json:"ts"`
	HMAC     string `json:"hmac"`
}

func (r *RelayServer) HandleKnockHTTP(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
	if req.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if req.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}

	var kr knockRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4096)).Decode(&kr); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}

	chBytes, err := hex.DecodeString(strings.TrimSpace(kr.CodeHash))
	if err != nil || len(chBytes) != 32 {
		http.Error(w, "invalid codeHash", http.StatusBadRequest)
		return
	}
	var codeHash [32]byte
	copy(codeHash[:], chBytes)

	now := time.Now().Unix()
	if kr.Ts < now-180 || kr.Ts > now+180 {
		http.Error(w, "timestamp expired", http.StatusUnauthorized)
		return
	}

	r.mu.RLock()
	host := r.hosts[codeHash]
	var authKey [32]byte
	online := false
	if host != nil && time.Since(host.lastSeen) < 2*time.Minute {
		authKey = host.authKey
		online = true
	}
	r.mu.RUnlock()

	if !online {
		http.Error(w, "Home PC is not connected to relay", http.StatusNotFound)
		return
	}

	mac := hmac.New(sha256.New, authKey[:])
	mac.Write([]byte(strings.ToLower(strings.TrimSpace(kr.CodeHash)) + ":" + strconv.FormatInt(kr.Ts, 10)))
	expected := mac.Sum(nil)
	got, err := hex.DecodeString(strings.TrimSpace(kr.HMAC))
	if err != nil || !hmac.Equal(expected, got) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	clientIP := extractClientIP(req)
	entry := &knockEntry{
		codeHash:  codeHash,
		expiresAt: time.Now().Add(90 * time.Second),
	}
	r.mu.Lock()
	r.knocksByIP[clientIP] = entry
	r.lastKnock = entry
	r.mu.Unlock()
	log.Printf("[Relay] Authenticated /knock from %s", clientIP)

	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"ok":true,"ip":%q,"ttl":90}`, clientIP)
}

func (r *RelayServer) SweepLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		now := time.Now()
		r.mu.Lock()
		for k, h := range r.hosts {
			if now.Sub(h.lastSeen) > 3*time.Minute {
				delete(r.hosts, k)
			}
		}
		for ip, kn := range r.knocksByIP {
			if now.After(kn.expiresAt) {
				delete(r.knocksByIP, ip)
			}
		}
		for cid, s := range r.sessionsByID {
			if now.Sub(s.lastActive) > 20*time.Minute {
				delete(r.byIKESPI, s.ikeSPI)
				if s.espSPI != 0 {
					delete(r.byESPSPI, s.espSPI)
				}
				delete(r.sessionsByID, cid)
			}
		}
		r.mu.Unlock()
	}
}

func extractClientIP(req *http.Request) string {
	if xff := req.Header.Get("X-Forwarded-For"); xff != "" {
		first := strings.TrimSpace(strings.Split(xff, ",")[0])
		if ip := net.ParseIP(first); ip != nil {
			return ip.String()
		}
	}
	host, _, err := net.SplitHostPort(req.RemoteAddr)
	if err == nil {
		if ip := net.ParseIP(host); ip != nil {
			return ip.String()
		}
	}
	return req.RemoteAddr
}

func cloneUDPAddr(a *net.UDPAddr) *net.UDPAddr {
	if a == nil {
		return nil
	}
	ip := make(net.IP, len(a.IP))
	copy(ip, a.IP)
	return &net.UDPAddr{IP: ip, Port: a.Port, Zone: a.Zone}
}

func main() {
	httpAddr := flag.String("http", ":8080", "HTTP knock API listen address (put behind Caddy/Nginx TLS on :443)")
	udp500Addr := flag.String("udp500", ":500", "IKEv2 UDP 500 listen address")
	udp4500Addr := flag.String("udp4500", ":4500", "IKEv2 NAT-T & Home PC registration UDP 4500 listen address")
	flag.Parse()

	srv := NewRelayServer()

	c500, err := net.ListenPacket("udp4", *udp500Addr)
	if err != nil {
		log.Fatalf("listen udp 500: %v", err)
	}
	srv.conn500 = c500.(*net.UDPConn)

	c4500, err := net.ListenPacket("udp4", *udp4500Addr)
	if err != nil {
		log.Fatalf("listen udp 4500: %v", err)
	}
	srv.conn4500 = c4500.(*net.UDPConn)

	go srv.SweepLoop()

	serveUDP := func(port uint16, conn *net.UDPConn) {
		buf := make([]byte, 4096)
		for {
			n, src, err := conn.ReadFromUDP(buf)
			if err != nil {
				continue
			}
			pkt := make([]byte, n)
			copy(pkt, buf[:n])
			srv.HandleUDP(port, src, pkt)
		}
	}
	go serveUDP(500, srv.conn500)
	go serveUDP(4500, srv.conn4500)

	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		_, _ = w.Write([]byte("Dromos Blind UDP-4500 Relay Ready"))
	})
	mux.HandleFunc("/knock", srv.HandleKnockHTTP)

	log.Printf("Dromos Blind IKEv2/ESP Relay listening on UDP %s, UDP %s, HTTP %s", *udp500Addr, *udp4500Addr, *httpAddr)
	log.Fatal(http.ListenAndServe(*httpAddr, mux))
}
