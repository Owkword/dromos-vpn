package main

import (
	"bufio"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.zx2c4.com/wireguard/tun"
)

const (
	DefaultMTU      = 1280
	MaxPacketSz     = 2048
	TCPClampMSS     = 1200
	CertFileName    = "host_identity.pem"
	WSGUID          = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	ClientPingEvery = 10 * time.Second
	ClientReadLimit = 25 * time.Second
	ServerPingEvery = 15 * time.Second
	ServerReadLimit = 45 * time.Second
)

var (
	customDataDir     string
	customCloudflared string
	useTUNBridge      bool
)

func dataFilePath(name string) string {
	if customDataDir != "" {
		_ = os.MkdirAll(customDataDir, 0700)
		return filepath.Join(customDataDir, name)
	}
	exePath, err := os.Executable()
	if err == nil && exePath != "" {
		return filepath.Join(filepath.Dir(exePath), name)
	}
	return name
}

//go:embed ios_app.html
var embeddedIOSAppHTML []byte

//go:embed webassets/*
var embeddedWebAssets embed.FS

type packetSender func([]byte) error

type activeSessionHolder struct {
	mu   sync.RWMutex
	id   uint64
	send packetSender
}

func (h *activeSessionHolder) Set(fn packetSender) uint64 {
	h.mu.Lock()
	h.id++
	id := h.id
	h.send = fn
	h.mu.Unlock()
	return id
}

func (h *activeSessionHolder) Clear(id uint64) {
	h.mu.Lock()
	if h.id == id {
		h.send = nil
	}
	h.mu.Unlock()
}

func (h *activeSessionHolder) Send(pkt []byte) error {
	h.mu.RLock()
	fn := h.send
	h.mu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn(pkt)
}

func tunPacketOffset() int {
	if runtime.GOOS == "darwin" {
		return 16
	}
	return 0
}

func writeIPv4ToTUN(dev tun.Device, pkt []byte) error {
	if runtime.GOOS == "darwin" {
		offset := 16
		buf := make([]byte, offset+len(pkt))
		copy(buf[offset:], pkt)
		_, err := dev.Write([][]byte{buf}, offset)
		return err
	}
	_, err := dev.Write([][]byte{pkt}, 0)
	return err
}

func main() {
	log.SetFlags(log.Ltime)
	mode := flag.String("mode", "server", "Mode: 'server' or 'client'")
	wsLocalAddr := flag.String("wslocal", "127.0.0.1:8444", "Local WebSocket listener for Outbound Cloud Relay")
	cloudBridge := flag.Bool("cloudbridge", true, "Start automatic Outbound Cloud Relay (cloudflared) on server")
	pairToken := flag.String("pair", "", "Direct WSS pairing string (wss://<domain>#<fp>)")
	pairCode := flag.String("code", "", "Static 6-digit pairing code for automatic Cloud Relay rendezvous")
	iosRelay := flag.String("iosrelay", "", "Optional blind UDP-4500 relay host:port for behind-CGNAT iOS IKEv2")
	ifName := flag.String("ifname", "HomeTunnel", "Wintun virtual adapter name")
	tunIP := flag.String("ip", "", "Tunnel IPv4 address")
	fullRoute := flag.Bool("fullroute", true, "Route all traffic through tunnel (client mode)")
	dataDir := flag.String("datadir", "", "Writable directory for persistent host identity, 6-digit code, and cache")
	cfBinFlag := flag.String("cloudflared", "", "Optional explicit path to cloudflared binary")
	noTUN := flag.Bool("notun", false, "Use pure-Go userspace TCP/IP NAT in server mode (no root / no kernel TUN needed)")
	tunBridge := flag.String("tunbridge", "", "Connect to local Android VpnService packet bridge (127.0.0.1:port) instead of kernel TUN")

	// Legacy flags accepted as no-ops for CLI backwards compatibility
	_ = flag.String("listen", "0.0.0.0:443", "Deprecated (WSS-only mode)")
	_ = flag.String("altport", "8443", "Deprecated (WSS-only mode)")
	_ = flag.String("public", "", "Deprecated (WSS-only mode)")
	_ = flag.String("transport", "ws", "Deprecated (WSS-only mode)")
	_ = flag.Bool("upnp", false, "Deprecated (WSS-only mode)")
	flag.Parse()

	customDataDir = strings.TrimSpace(*dataDir)
	customCloudflared = strings.TrimSpace(*cfBinFlag)
	useTUNBridge = strings.TrimSpace(*tunBridge) != ""

	assignedIP := *tunIP
	if assignedIP == "" {
		if strings.EqualFold(*mode, "server") {
			assignedIP = "10.7.0.1"
		} else {
			assignedIP = "10.7.0.2"
		}
	}

	ensureWindowsFirewallRules()

	var dev tun.Device
	realName := *ifName

	if strings.EqualFold(*mode, "server") && *noTUN {
		log.Printf("Host mode starting in Pure-Go Userspace NAT mode (zero root / no kernel TUN required).")
	} else if useTUNBridge {
		var err error
		dev, err = dialBridgeTUN(strings.TrimSpace(*tunBridge))
		if err != nil {
			log.Fatalf("Failed to connect to TUN bridge: %v", err)
		}
		defer dev.Close()
		realName = "AndroidVpnTUN"
		log.Printf("Connected to Android VpnService TUN bridge (%s, MTU %d)", strings.TrimSpace(*tunBridge), DefaultMTU)
	} else {
		reqIfName := *ifName
		if runtime.GOOS == "darwin" && !strings.HasPrefix(reqIfName, "utun") {
			reqIfName = "utun"
		}
		var err error
		dev, err = tun.CreateTUN(reqIfName, DefaultMTU)
		if err != nil {
			log.Fatalf("Failed to create TUN interface: %v", err)
		}
		defer dev.Close()

		if rn, rerr := dev.Name(); rerr == nil && rn != "" {
			realName = rn
		} else {
			realName = reqIfName
		}
		log.Printf("Created TUN interface %q (MTU %d)", realName, DefaultMTU)

		if err := configureInterfaceIP(realName, assignedIP, "255.255.255.0"); err != nil {
			log.Printf("Notice: interface IP setup output: %v", err)
		} else {
			log.Printf("Assigned %s/24 to interface %q (DAD disabled for instant readiness)", assignedIP, realName)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if strings.EqualFold(line, "STOP") {
				stop()
				return
			}
		}
	}()

	switch strings.ToLower(*mode) {
	case "server":
		relayTarget := strings.TrimSpace(*iosRelay)
		if relayTarget == "" {
			relayTarget = loadIOSRelayConfig()
		}
		if err := runServer(ctx, dev, *wsLocalAddr, *cloudBridge, *pairCode, relayTarget); err != nil && !errors.Is(err, context.Canceled) {
			log.Fatalf("Server stopped with error: %v", err)
		}
	case "client":
		if *pairToken == "" && *pairCode == "" {
			log.Fatal("Client mode requires -code \"<6-digit-code>\" or -pair \"wss://<domain>#<fingerprint>\"")
		}
		if err := runWSSClientLoop(ctx, dev, realName, *pairToken, *pairCode, *fullRoute); err != nil && !errors.Is(err, context.Canceled) {
			log.Fatalf("Client stopped with error: %v", err)
		}
	default:
		log.Fatalf("Unknown -mode %q", *mode)
	}
}

func ensureWindowsFirewallRules() {
	if runtime.GOOS != "windows" {
		return
	}
	exePath, err := os.Executable()
	if err == nil && exePath != "" {
		_ = exec.Command("netsh", "advfirewall", "firewall", "delete", "rule", "name=HomeVPN QUIC Tunnel").Run()
		_ = exec.Command("netsh", "advfirewall", "firewall", "delete", "rule", "name=HomeVPN WSS Tunnel").Run()
		_ = exec.Command("netsh", "advfirewall", "firewall", "add", "rule", "name=HomeVPN WSS Tunnel",
			"dir=in", "action=allow", "program="+exePath, "profile=any", "enable=yes").Run()
	}
	_ = exec.Command("netsh", "advfirewall", "firewall", "delete", "rule", "name=HomeVPN Ports").Run()
	_ = exec.Command("netsh", "advfirewall", "firewall", "add", "rule", "name=HomeVPN Ports",
		"dir=in", "action=allow", "protocol=UDP", "localport=500,4500,48444", "profile=any", "enable=yes").Run()
	_ = exec.Command("netsh", "advfirewall", "firewall", "add", "rule", "name=HomeVPN Ports",
		"dir=in", "action=allow", "protocol=TCP", "localport=8444", "profile=any", "enable=yes").Run()
	_ = exec.Command("netsh", "advfirewall", "firewall", "delete", "rule", "name=HomeVPN Virtual Subnet").Run()
	_ = exec.Command("netsh", "advfirewall", "firewall", "add", "rule", "name=HomeVPN Virtual Subnet",
		"dir=in", "action=allow", "localip=10.7.0.0/24", "remoteip=10.7.0.0/24", "profile=any", "enable=yes").Run()
}

// ============================================================================
// SERVER MODE (WSS Outbound Cloud Relay + Auto-DNS NAT)
// ============================================================================

func loadIOSRelayConfig() string {
	if v := strings.TrimSpace(os.Getenv("DROMOS_IOS_RELAY")); v != "" {
		return v
	}
	if b, err := os.ReadFile(dataFilePath("ios_relay.txt")); err == nil {
		return strings.TrimSpace(string(b))
	}
	return ""
}

func runServer(ctx context.Context, dev tun.Device, wsLocalAddr string, enableCloudBridge bool, pairCode, iosRelay string) error {
	_, fingerprint, isExisting, err := loadOrCreatePersistentCert()
	if err != nil {
		return fmt.Errorf("failed to load or generate host identity: %w", err)
	}

	activeCode := loadOrCreateHostPairingCode(pairCode, fingerprint)
	fmt.Printf("PAIRING_CODE=%s\n", activeCode)

	holder := &activeSessionHolder{}
	ikeHolder := &activeSessionHolder{}
	nat, err := newHostNATEngine(ctx, dev, holder, ikeHolder)
	if err != nil {
		return fmt.Errorf("failed to initialize NAT engine: %w", err)
	}

	if isExisting {
		log.Printf("Loaded permanent Host Identity (%s) - Pairing fingerprint is unchanging.", CertFileName)
	} else {
		log.Printf("Created and saved permanent Host Identity (%s) - Pairing fingerprint is now locked in.", CertFileName)
	}
	log.Printf("HOME HOST READY - Outbound Cloud WebSocket Relay mode (local bridge %s)", wsLocalAddr)
	if nat.userspaceTCP != nil {
		defer nat.userspaceTCP.Close()
		log.Printf("NAT & Transparent DNS Engine active (Pure-Go Userspace TCP/IP + Full-Cone UDP/DNS/ICMP gateway)")
	} else {
		log.Printf("NAT & Transparent DNS Engine active (TCP relay port %d + Full-Cone UDP/DNS/ICMP gateway)", nat.tcpProxyPort)
	}

	go startLocalWebSocketServer(ctx, wsLocalAddr, activeCode, iosRelay, fingerprint, holder, nat)
	go startIKEv2Server(ctx, activeCode, fingerprint, iosRelay, nat, ikeHolder)

	if enableCloudBridge {
		go startCloudflaredBridge(ctx, wsLocalAddr, fingerprint, activeCode)
	}

	if dev != nil {
		go func() {
			offset := tunPacketOffset()
			bufs := [][]byte{make([]byte, MaxPacketSz+64)}
			sizes := []int{0}
			for {
				n, err := dev.Read(bufs, sizes, offset)
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					log.Printf("tun read warning: %v", err)
					return
				}
				for i := 0; i < n; i++ {
					pktLen := sizes[i]
					if pktLen < 20 {
						continue
					}
					raw := bufs[i][offset : offset+pktLen]
					if (raw[0] >> 4) != 4 {
						continue
					}
					pkt := make([]byte, pktLen)
					copy(pkt, raw)
					nat.HandlePacketFromHostTUN(pkt)
				}
			}
		}()
	}

	<-ctx.Done()
	return ctx.Err()
}

// ============================================================================
// OUTBOUND CLOUD RELAY (WebSocket RFC 6455 + cloudflared integration)
// ============================================================================

func startLocalWebSocketServer(ctx context.Context, wsLocalAddr, activeCode, iosRelay, fingerprint string, holder *activeSessionHolder, nat *hostNATEngine) {
	mux := http.NewServeMux()
	vlessUUID, vlessUUIDStr := deriveVLESSUUID(fingerprint)
	if vlessUUIDStr != "" {
		fmt.Printf("VLESS_UUID=%s\n", vlessUUIDStr)
		log.Printf("[iOS/VLESS] Companion VLESS-WSS endpoint active on /vless (UUID %s)", vlessUUIDStr)
	}

	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("Dromos VPN Ready"))
	})

	mux.HandleFunc("/ios", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/ios/", http.StatusMovedPermanently)
	})

	mux.HandleFunc("/ios/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ios/" {
			http.NotFound(w, r)
			return
		}
		lanIP := getLocalLANIP()
		if lanIP == "127.0.0.1" {
			lanIP = ""
		}
		autoScript := fmt.Sprintf(`<script>window.DROMOS_AUTO={code:%q,relay:%q,lanIP:%q,ikeDirectReady:%t,ikeRelayReady:%t};</script>`,
			activeCode, iosRelay, lanIP, isIKEDirectReady(), ikeRelayReady.Load())
		page := strings.Replace(string(embeddedIOSAppHTML), "<!--DROMOS_AUTO_CONFIG-->", autoScript, 1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(page))
	})

	mux.HandleFunc("/ios/info", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		w.Header().Set("Cache-Control", "no-store")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		lanIP := getLocalLANIP()
		if lanIP == "127.0.0.1" {
			lanIP = ""
		}
		ikeConn, ikeSince := isIKEClientConnected()
		resp := struct {
			Code              string `json:"code"`
			LANIP             string `json:"lanIP"`
			PublicIP          string `json:"publicIP"`
			Relay             string `json:"relay"`
			IKEDirectReady    bool   `json:"ikeDirectReady"`
			IKERelayReady     bool   `json:"ikeRelayReady"`
			IKEConnected      bool   `json:"ikeConnected"`
			IKEConnectedSince int64  `json:"ikeConnectedSince"`
		}{
			Code:              activeCode,
			LANIP:             lanIP,
			PublicIP:          getUPnPPublicIP(),
			Relay:             iosRelay,
			IKEDirectReady:    isIKEDirectReady(),
			IKERelayReady:     ikeRelayReady.Load(),
			IKEConnected:      ikeConn,
			IKEConnectedSince: ikeSince,
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})

	mux.HandleFunc("/ios/assets/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/ios/assets/")
		if name == "" || strings.Contains(name, "..") || strings.Contains(name, "/") {
			http.NotFound(w, r)
			return
		}
		data, err := embeddedWebAssets.ReadFile("webassets/" + name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if strings.HasSuffix(name, ".png") {
			w.Header().Set("Content-Type", "image/png")
		} else if strings.HasSuffix(name, ".ttf") {
			w.Header().Set("Content-Type", "font/ttf")
		} else if strings.HasSuffix(name, ".js") {
			w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		}
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(data)
	})

	mux.HandleFunc("/ios/profile", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST required", http.StatusMethodNotAllowed)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		xmlData := r.FormValue("xml")
		if !strings.Contains(xmlData, "<plist") {
			http.Error(w, "invalid mobileconfig", http.StatusBadRequest)
			return
		}
		fname := strings.TrimSpace(r.FormValue("filename"))
		if fname == "" || strings.ContainsAny(fname, "/\\\"") {
			fname = "DromosVPN.mobileconfig"
		}
		w.Header().Set("Content-Type", "application/x-apple-aspen-config")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", fname))
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(xmlData))
	})

	mux.HandleFunc("/vless", func(w http.ResponseWriter, r *http.Request) {
		handleVLESSWebSocket(ctx, w, r, vlessUUID)
	})

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("HomeVPN WebSocket Relay Ready"))
			return
		}

		clientToken := strings.ToLower(strings.TrimSpace(r.Header.Get("X-HomeVPN-Token")))
		if clientToken != "" && clientToken != strings.ToLower(fingerprint) {
			http.Error(w, "Unauthorized fingerprint", http.StatusUnauthorized)
			return
		}

		wsKey := r.Header.Get("Sec-WebSocket-Key")
		if wsKey == "" {
			http.Error(w, "Missing Sec-WebSocket-Key", http.StatusBadRequest)
			return
		}
		sum := sha1.Sum([]byte(wsKey + WSGUID))
		acceptKey := base64.StdEncoding.EncodeToString(sum[:])

		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "Hijacking not supported", http.StatusInternalServerError)
			return
		}
		conn, bufrw, err := hj.Hijack()
		if err != nil {
			return
		}
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetNoDelay(true)
			_ = tc.SetKeepAlive(true)
			_ = tc.SetKeepAlivePeriod(15 * time.Second)
		}

		resp := "HTTP/1.1 101 Switching Protocols\r\n" +
			"Upgrade: websocket\r\n" +
			"Connection: Upgrade\r\n" +
			"Sec-WebSocket-Accept: " + acceptKey + "\r\n" +
			"X-HomeVPN-FP: " + fingerprint + "\r\n\r\n"
		if _, err := bufrw.WriteString(resp); err != nil {
			conn.Close()
			return
		}
		if err := bufrw.Flush(); err != nil {
			conn.Close()
			return
		}

		log.Printf("Client connected via Outbound Cloud WebSocket Relay!")

		sessCtx, cancelSess := context.WithCancel(ctx)
		var writeMu sync.Mutex
		sid := holder.Set(func(pkt []byte) error {
			return writeWSFrameWithDeadline(conn, &writeMu, 0x02, pkt, false, 8*time.Second)
		})

		defer func() {
			cancelSess()
			holder.Clear(sid)
			conn.Close()
		}()

		// Server-side keepalive pings to detect dead/slept remote clients promptly
		go func() {
			ticker := time.NewTicker(ServerPingEvery)
			defer ticker.Stop()
			for {
				select {
				case <-sessCtx.Done():
					return
				case <-ticker.C:
					if err := writeWSFrameWithDeadline(conn, &writeMu, 0x09, []byte("hb"), false, 8*time.Second); err != nil {
						conn.Close()
						return
					}
				}
			}
		}()

		for {
			_ = conn.SetReadDeadline(time.Now().Add(ServerReadLimit))
			opcode, payload, err := readWSFrame(bufrw.Reader)
			if err != nil {
				log.Printf("Cloud WebSocket session ended: %v", err)
				return
			}
			switch opcode {
			case 0x08:
				log.Printf("Cloud WebSocket session closed by client.")
				return
			case 0x09:
				_ = writeWSFrameWithDeadline(conn, &writeMu, 0x0A, payload, false, 8*time.Second)
			case 0x0A:
				// Pong received; read deadline will be refreshed on next loop
			case 0x02:
				if len(payload) >= 20 {
					nat.HandlePacketFromClient(payload)
				}
			}
		}
	})

	srv := &http.Server{
		Addr:    wsLocalAddr,
		Handler: mux,
	}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	_ = srv.ListenAndServe()
}

func startCloudflaredBridge(ctx context.Context, wsLocalAddr, fingerprint, activeCode string) {
	exePath, err := os.Executable()
	cfBinName := "cloudflared.exe"
	if runtime.GOOS != "windows" {
		cfBinName = "cloudflared"
	}
	cfPath := ""
	if customCloudflared != "" {
		if _, serr := os.Stat(customCloudflared); serr == nil {
			cfPath = customCloudflared
		}
	}
	if cfPath == "" && err == nil && exePath != "" {
		exeDir := filepath.Dir(exePath)
		for _, candName := range []string{cfBinName, "libcloudflared.so"} {
			candidate := filepath.Join(exeDir, candName)
			if _, serr := os.Stat(candidate); serr == nil {
				cfPath = candidate
				break
			}
		}
	}
	if cfPath == "" {
		if sysCf, lerr := exec.LookPath(cfBinName); lerr == nil {
			cfPath = sysCf
		}
	}

	if cfPath == "" {
		log.Printf("[CloudRelay] ERROR: %s not found in application folder. Please reinstall Dromos VPN.", cfBinName)
		return
	}

	log.Printf("[CloudRelay] Starting Outbound HTTPS WebSocket Relay (cloudflared)...")

	urlRegex := regexp.MustCompile(`https://[a-zA-Z0-9-]+\.trycloudflare\.com`)
	protocols := [][]string{
		{"tunnel", "--url", "http://" + wsLocalAddr, "--no-autoupdate"},
		{"tunnel", "--url", "http://" + wsLocalAddr, "--no-autoupdate", "--protocol", "http2", "--edge-ip-version", "4"},
	}

	for attempt := 0; ctx.Err() == nil; attempt++ {
		args := protocols[attempt%len(protocols)]
		cmd := exec.CommandContext(ctx, cfPath, args...)
		stderr, err := cmd.StderrPipe()
		if err != nil {
			time.Sleep(2 * time.Second)
			continue
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			time.Sleep(2 * time.Second)
			continue
		}
		if err := cmd.Start(); err != nil {
			log.Printf("[CloudRelay] Could not start cloudflared.exe: %v", err)
			time.Sleep(3 * time.Second)
			continue
		}

		found := false
		var mu sync.Mutex
		readyCh := make(chan struct{}, 1)

		scanPipe := func(r io.Reader) {
			scanner := bufio.NewScanner(r)
			for scanner.Scan() {
				line := scanner.Text()
				match := urlRegex.FindString(line)
				if match != "" {
					mu.Lock()
					if !found {
						found = true
						wsHost := strings.TrimPrefix(match, "https://")
						cloudPair := fmt.Sprintf("wss://%s#%s", wsHost, fingerprint)
						fmt.Printf("CLOUD_PAIRING_TOKEN=%s\n", cloudPair)
						log.Printf("[CloudRelay] READY! Outbound Cloud WebSocket Relay active (%s)", wsHost)
						startCodeRendezvousPublisher(ctx, activeCode, cloudPair)
						select {
						case readyCh <- struct{}{}:
						default:
						}
					}
					mu.Unlock()
				}
			}
		}

		go scanPipe(stderr)
		go scanPipe(stdout)

		waitCh := make(chan error, 1)
		go func() {
			waitCh <- cmd.Wait()
		}()

		select {
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			return
		case <-readyCh:
			<-waitCh
			if ctx.Err() == nil {
				log.Printf("[CloudRelay] cloudflared exited; restarting relay...")
			}
		case <-waitCh:
			if ctx.Err() == nil {
				log.Printf("[CloudRelay] cloudflared exited before ready; retrying...")
			}
		case <-time.After(14 * time.Second):
			mu.Lock()
			isReady := found
			mu.Unlock()
			if !isReady {
				log.Printf("[CloudRelay] Primary edge handshake slow; retrying with alternate edge transport...")
				_ = cmd.Process.Kill()
				<-waitCh
			} else {
				<-waitCh
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(1 * time.Second):
		}
	}
}

func writeWSFrameWithDeadline(conn net.Conn, mu *sync.Mutex, opcode byte, payload []byte, mask bool, timeout time.Duration) error {
	pLen := len(payload)
	if pLen > 65535 {
		return nil
	}
	hdrLen := 2
	if pLen >= 126 {
		hdrLen += 2
	}
	if mask {
		hdrLen += 4
	}
	frame := make([]byte, hdrLen+pLen)
	frame[0] = 0x80 | (opcode & 0x0f)

	idx := 2
	maskBit := byte(0)
	if mask {
		maskBit = 0x80
	}
	if pLen < 126 {
		frame[1] = maskBit | byte(pLen)
	} else {
		frame[1] = maskBit | 126
		binary.BigEndian.PutUint16(frame[2:4], uint16(pLen))
		idx = 4
	}

	if mask {
		var maskKey [4]byte
		if _, err := io.ReadFull(rand.Reader, maskKey[:]); err != nil {
			maskKey = [4]byte{0x37, 0xfa, 0x21, 0x3d}
		}
		copy(frame[idx:idx+4], maskKey[:])
		idx += 4
		for i := 0; i < pLen; i++ {
			frame[idx+i] = payload[i] ^ maskKey[i&3]
		}
	} else {
		copy(frame[idx:], payload)
	}

	mu.Lock()
	if timeout > 0 {
		_ = conn.SetWriteDeadline(time.Now().Add(timeout))
	}
	_, err := conn.Write(frame)
	mu.Unlock()
	return err
}

func readWSFrame(r io.Reader) (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	opcode := hdr[0] & 0x0f
	masked := (hdr[1] & 0x80) != 0
	pLen := int(hdr[1] & 0x7f)

	if pLen == 126 {
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		pLen = int(binary.BigEndian.Uint16(ext[:]))
	} else if pLen == 127 {
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		pLen = int(binary.BigEndian.Uint64(ext[:]))
	}

	if pLen > 128*1024 || pLen < 0 {
		return 0, nil, fmt.Errorf("invalid ws frame length: %d", pLen)
	}

	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(r, maskKey[:]); err != nil {
			return 0, nil, err
		}
	}

	payload := make([]byte, pLen)
	if pLen > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, nil, err
		}
		if masked {
			for i := 0; i < pLen; i++ {
				payload[i] ^= maskKey[i&3]
			}
		}
	}
	return opcode, payload, nil
}

// ============================================================================
// COMPANION VLESS-OVER-WEBSOCKET SERVER (/vless) FOR iOS & STANDARD CLIENTS
// ============================================================================

func deriveVLESSUUID(fingerprint string) ([16]byte, string) {
	var u [16]byte
	clean := strings.ToLower(strings.TrimSpace(fingerprint))
	if len(clean) >= 32 {
		if raw, err := hex.DecodeString(clean[:32]); err == nil && len(raw) == 16 {
			copy(u[:], raw)
		} else {
			sum := sha256.Sum256([]byte(clean))
			copy(u[:], sum[:16])
		}
	} else {
		sum := sha256.Sum256([]byte(clean))
		copy(u[:], sum[:16])
	}
	uuidStr := fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
	return u, uuidStr
}

type wsBinaryReader struct {
	conn    net.Conn
	br      *bufio.Reader
	writeMu *sync.Mutex
	buf     []byte
	timeout time.Duration
}

func (r *wsBinaryReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		if r.timeout > 0 {
			_ = r.conn.SetReadDeadline(time.Now().Add(r.timeout))
		}
		op, payload, err := readWSFrame(r.br)
		if err != nil {
			return 0, err
		}
		switch op {
		case 0x08:
			return 0, io.EOF
		case 0x09:
			_ = writeWSFrameWithDeadline(r.conn, r.writeMu, 0x0A, payload, false, 8*time.Second)
		case 0x0A:
			// Pong
		case 0x00, 0x01, 0x02:
			if len(payload) > 0 {
				r.buf = payload
			}
		}
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

func handleVLESSWebSocket(ctx context.Context, w http.ResponseWriter, r *http.Request, expectedUUID [16]byte) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("Dromos VPN VLESS-WSS Ready"))
		return
	}

	wsKey := r.Header.Get("Sec-WebSocket-Key")
	if wsKey == "" {
		http.Error(w, "Missing Sec-WebSocket-Key", http.StatusBadRequest)
		return
	}
	sum := sha1.Sum([]byte(wsKey + WSGUID))
	acceptKey := base64.StdEncoding.EncodeToString(sum[:])

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "Hijacking not supported", http.StatusInternalServerError)
		return
	}
	conn, bufrw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()

	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(15 * time.Second)
	}

	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + acceptKey + "\r\n\r\n"
	if _, err := bufrw.WriteString(resp); err != nil {
		return
	}
	if err := bufrw.Flush(); err != nil {
		return
	}

	var writeMu sync.Mutex
	wsr := &wsBinaryReader{
		conn:    conn,
		br:      bufrw.Reader,
		writeMu: &writeMu,
		timeout: 90 * time.Second,
	}

	// Optional early data from Sec-WebSocket-Protocol (Xray/Streisand ed=2048 support)
	if protoHdr := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Protocol")); protoHdr != "" {
		if raw, err := base64.RawURLEncoding.DecodeString(protoHdr); err == nil && len(raw) > 0 {
			wsr.buf = raw
		}
	}

	// Parse VLESS v0 header: [1B ver][16B uuid][1B addonsLen][addons][1B cmd][2B port][1B addrType][addr]
	var head [18]byte
	if _, err := io.ReadFull(wsr, head[:]); err != nil {
		return
	}
	if head[0] != 0 {
		return
	}
	var gotUUID [16]byte
	copy(gotUUID[:], head[1:17])
	if gotUUID != expectedUUID {
		log.Printf("[iOS/VLESS] Rejected unauthorized UUID connection.")
		return
	}
	addonsLen := int(head[17])
	if addonsLen > 0 {
		addons := make([]byte, addonsLen)
		if _, err := io.ReadFull(wsr, addons); err != nil {
			return
		}
	}

	var cmdPortType [4]byte
	if _, err := io.ReadFull(wsr, cmdPortType[:]); err != nil {
		return
	}
	cmd := cmdPortType[0]
	dstPort := binary.BigEndian.Uint16(cmdPortType[1:3])
	addrType := cmdPortType[3]

	var dstHost string
	switch addrType {
	case 1: // IPv4
		var ip [4]byte
		if _, err := io.ReadFull(wsr, ip[:]); err != nil {
			return
		}
		dstHost = net.IPv4(ip[0], ip[1], ip[2], ip[3]).String()
	case 2: // Domain
		var lb [1]byte
		if _, err := io.ReadFull(wsr, lb[:]); err != nil {
			return
		}
		dom := make([]byte, int(lb[0]))
		if _, err := io.ReadFull(wsr, dom); err != nil {
			return
		}
		dstHost = string(dom)
	case 3: // IPv6
		var ip [16]byte
		if _, err := io.ReadFull(wsr, ip[:]); err != nil {
			return
		}
		dstHost = net.IP(ip[:]).String()
	default:
		return
	}

	targetAddr := net.JoinHostPort(dstHost, strconv.Itoa(int(dstPort)))
	if dstPort == 53 {
		targetAddr = "1.1.1.1:53"
	}

	switch cmd {
	case 1: // TCP
		dialer := net.Dialer{Timeout: 10 * time.Second}
		remote, err := dialer.DialContext(ctx, "tcp", targetAddr)
		if err != nil {
			return
		}
		defer remote.Close()
		if tc, ok := remote.(*net.TCPConn); ok {
			_ = tc.SetNoDelay(true)
		}

		// Send VLESS v0 response header (version 0, 0 addons)
		if err := writeWSFrameWithDeadline(conn, &writeMu, 0x02, []byte{0x00, 0x00}, false, 8*time.Second); err != nil {
			return
		}

		done := make(chan struct{}, 2)
		go func() {
			_, _ = io.Copy(remote, wsr)
			done <- struct{}{}
		}()
		go func() {
			buf := make([]byte, 16*1024)
			for {
				_ = remote.SetReadDeadline(time.Now().Add(90 * time.Second))
				n, rerr := remote.Read(buf)
				if n > 0 {
					if werr := writeWSFrameWithDeadline(conn, &writeMu, 0x02, buf[:n], false, 10*time.Second); werr != nil {
						break
					}
				}
				if rerr != nil {
					break
				}
			}
			done <- struct{}{}
		}()

		select {
		case <-ctx.Done():
		case <-done:
		}

	case 2: // UDP (VLESS length-prefixed datagrams: [2B big-endian len][payload])
		if err := writeWSFrameWithDeadline(conn, &writeMu, 0x02, []byte{0x00, 0x00}, false, 8*time.Second); err != nil {
			return
		}

		if dstPort == 53 {
			var lenHdr [2]byte
			for {
				if _, err := io.ReadFull(wsr, lenHdr[:]); err != nil {
					return
				}
				pktLen := int(binary.BigEndian.Uint16(lenHdr[:]))
				if pktLen <= 0 || pktLen > 4096 {
					continue
				}
				query := make([]byte, pktLen)
				if _, err := io.ReadFull(wsr, query); err != nil {
					return
				}
				respData := forwardDNSQueryUDP(query)
				if len(respData) > 0 && len(respData) <= 4096 {
					out := make([]byte, 2+len(respData))
					binary.BigEndian.PutUint16(out[0:2], uint16(len(respData)))
					copy(out[2:], respData)
					if err := writeWSFrameWithDeadline(conn, &writeMu, 0x02, out, false, 8*time.Second); err != nil {
						return
					}
				}
			}
		}

		udpConn, err := net.DialTimeout("udp", targetAddr, 5*time.Second)
		if err != nil {
			return
		}
		defer udpConn.Close()

		done := make(chan struct{}, 2)
		go func() {
			var lenHdr [2]byte
			for {
				if _, err := io.ReadFull(wsr, lenHdr[:]); err != nil {
					break
				}
				pktLen := int(binary.BigEndian.Uint16(lenHdr[:]))
				if pktLen <= 0 || pktLen > 65507 {
					continue
				}
				pkt := make([]byte, pktLen)
				if _, err := io.ReadFull(wsr, pkt); err != nil {
					break
				}
				if _, err := udpConn.Write(pkt); err != nil {
					break
				}
			}
			done <- struct{}{}
		}()
		go func() {
			buf := make([]byte, 4096)
			for {
				_ = udpConn.SetReadDeadline(time.Now().Add(60 * time.Second))
				n, rerr := udpConn.Read(buf)
				if n > 0 {
					out := make([]byte, 2+n)
					binary.BigEndian.PutUint16(out[0:2], uint16(n))
					copy(out[2:], buf[:n])
					if werr := writeWSFrameWithDeadline(conn, &writeMu, 0x02, out, false, 8*time.Second); werr != nil {
						break
					}
				}
				if rerr != nil {
					break
				}
			}
			done <- struct{}{}
		}()

		select {
		case <-ctx.Done():
		case <-done:
		}
	}
}

func forwardDNSQueryUDP(query []byte) []byte {
	if len(query) < 12 {
		return nil
	}
	for _, upstream := range []string{"1.1.1.1:53", "8.8.8.8:53", "9.9.9.9:53"} {
		c, err := net.DialTimeout("udp4", upstream, 2*time.Second)
		if err != nil {
			continue
		}
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := c.Write(query); err != nil {
			c.Close()
			continue
		}
		tmp := make([]byte, 1400)
		n, err := c.Read(tmp)
		c.Close()
		if err == nil && n >= 12 {
			return tmp[:n]
		}
	}
	return nil
}

// ============================================================================
// HOST NAT & TRANSPARENT DNS INTERCEPTOR ENGINE
// ============================================================================

type clientFlowKey struct {
	ip   [4]byte
	port uint16
}

type tcpFlowEntry struct {
	origDstIP   [4]byte
	origDstPort uint16
	lastSeen    time.Time
}

type udpFlowEntry struct {
	conn       *net.UDPConn
	clientIP   [4]byte
	clientPort uint16
	lastSeen   time.Time
}

type hostNATEngine struct {
	ctx          context.Context
	dev          tun.Device
	tunWriteMu   sync.Mutex
	holder       *activeSessionHolder
	ikeHolder    *activeSessionHolder
	userspaceTCP *userspaceTCPStack
	tcpListener  *net.TCPListener
	tcpProxyPort uint16
	tcpMu        sync.RWMutex
	tcpFlows     map[clientFlowKey]*tcpFlowEntry
	udpMu        sync.Mutex
	udpFlows     map[clientFlowKey]*udpFlowEntry
}

func newHostNATEngine(ctx context.Context, dev tun.Device, holder, ikeHolder *activeSessionHolder) (*hostNATEngine, error) {
	eng := &hostNATEngine{
		ctx:       ctx,
		dev:       dev,
		holder:    holder,
		ikeHolder: ikeHolder,
		tcpFlows:  make(map[clientFlowKey]*tcpFlowEntry),
		udpFlows:  make(map[clientFlowKey]*udpFlowEntry),
	}

	if dev == nil {
		utcp, err := newUserspaceTCPStack(ctx, eng.sendToClient)
		if err != nil {
			return nil, err
		}
		eng.userspaceTCP = utcp
		return eng, nil
	}

	addr := &net.TCPAddr{IP: net.IPv4zero, Port: 0}
	ln, err := net.ListenTCP("tcp4", addr)
	if err != nil {
		return nil, err
	}

	eng.tcpListener = ln
	eng.tcpProxyPort = uint16(ln.Addr().(*net.TCPAddr).Port)
	go eng.acceptTCPProxyLoop()
	return eng, nil
}

func (e *hostNATEngine) sendToClient(clientIP [4]byte, pkt []byte) {
	if clientIP == [4]byte{10, 7, 0, 3} && e.ikeHolder != nil {
		_ = e.ikeHolder.Send(pkt)
		return
	}
	if e.holder != nil {
		_ = e.holder.Send(pkt)
	}
}

func (e *hostNATEngine) writeToHostTUN(pkt []byte) {
	e.tunWriteMu.Lock()
	_ = writeIPv4ToTUN(e.dev, pkt)
	e.tunWriteMu.Unlock()
}

func (e *hostNATEngine) HandlePacketFromClient(pkt []byte) {
	version := pkt[0] >> 4
	if version != 4 {
		return
	}
	ihl := int(pkt[0]&0x0f) * 4
	totalLen := int(binary.BigEndian.Uint16(pkt[2:4]))
	if ihl < 20 || totalLen > len(pkt) || totalLen < ihl {
		return
	}
	pkt = pkt[:totalLen]

	var srcIP, dstIP [4]byte
	copy(srcIP[:], pkt[12:16])
	copy(dstIP[:], pkt[16:20])
	proto := pkt[9]

	if proto == 17 && totalLen >= ihl+8 {
		srcPort := binary.BigEndian.Uint16(pkt[ihl : ihl+2])
		dstPort := binary.BigEndian.Uint16(pkt[ihl+2 : ihl+4])
		if dstPort == 53 {
			payload := make([]byte, totalLen-(ihl+8))
			copy(payload, pkt[ihl+8:totalLen])
			go e.handleTransparentDNSUDP(srcIP, srcPort, dstIP, payload)
			return
		}
	}

	if dstIP == [4]byte{10, 7, 0, 1} {
		// In pure userspace NAT mode (dev == nil), respond to Ping Tunnel (ICMP Echo to 10.7.0.1) directly!
		if e.dev == nil && proto == 1 && totalLen >= ihl+8 && pkt[ihl] == 8 {
			id := binary.BigEndian.Uint16(pkt[ihl+4 : ihl+6])
			seq := binary.BigEndian.Uint16(pkt[ihl+6 : ihl+8])
			payload := make([]byte, totalLen-(ihl+8))
			copy(payload, pkt[ihl+8:totalLen])
			e.sendSyntheticICMPEchoReply(srcIP, dstIP, id, seq, payload)
			return
		}
		isTCPDNS := false
		if proto == 6 && totalLen >= ihl+20 {
			dstPort := binary.BigEndian.Uint16(pkt[ihl+2 : ihl+4])
			if dstPort == 53 {
				isTCPDNS = true
			}
		}
		if !isTCPDNS {
			if e.dev != nil {
				e.writeToHostTUN(pkt)
			}
			return
		}
	}

	switch proto {
	case 6:
		if totalLen < ihl+20 {
			return
		}
		if e.userspaceTCP != nil {
			clampTCPMSS(pkt, ihl, TCPClampMSS)
			updateIPv4AndL4Checksum(pkt, ihl, 6)
			e.userspaceTCP.InjectIPv4(pkt)
			return
		}
		srcPort := binary.BigEndian.Uint16(pkt[ihl : ihl+2])
		dstPort := binary.BigEndian.Uint16(pkt[ihl+2 : ihl+4])

		e.tcpMu.Lock()
		e.tcpFlows[clientFlowKey{ip: srcIP, port: srcPort}] = &tcpFlowEntry{
			origDstIP:   dstIP,
			origDstPort: dstPort,
			lastSeen:    time.Now(),
		}
		e.tcpMu.Unlock()

		pkt[16], pkt[17], pkt[18], pkt[19] = 10, 7, 0, 1
		binary.BigEndian.PutUint16(pkt[ihl+2:ihl+4], e.tcpProxyPort)
		clampTCPMSS(pkt, ihl, TCPClampMSS)
		updateIPv4AndL4Checksum(pkt, ihl, 6)
		e.writeToHostTUN(pkt)

	case 17:
		if totalLen < ihl+8 {
			return
		}
		srcPort := binary.BigEndian.Uint16(pkt[ihl : ihl+2])
		dstPort := binary.BigEndian.Uint16(pkt[ihl+2 : ihl+4])
		payload := pkt[ihl+8 : totalLen]
		e.handleClientUDP(srcIP, srcPort, dstIP, dstPort, payload)

	case 1:
		if totalLen < ihl+8 {
			return
		}
		icmpType := pkt[ihl]
		if icmpType == 8 {
			id := binary.BigEndian.Uint16(pkt[ihl+4 : ihl+6])
			seq := binary.BigEndian.Uint16(pkt[ihl+6 : ihl+8])
			payload := make([]byte, totalLen-(ihl+8))
			copy(payload, pkt[ihl+8:totalLen])
			go e.handleClientICMPPing(srcIP, dstIP, id, seq, payload)
		}
	}
}

func (e *hostNATEngine) handleTransparentDNSUDP(clientIP [4]byte, clientPort uint16, origDstIP [4]byte, queryPayload []byte) {
	if len(queryPayload) < 12 {
		return
	}
	upstreams := []string{"1.1.1.1:53", "8.8.8.8:53", "9.9.9.9:53"}
	var respBuf []byte

	for _, upstream := range upstreams {
		conn, err := net.DialTimeout("udp4", upstream, 2*time.Second)
		if err != nil {
			continue
		}
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		_, err = conn.Write(queryPayload)
		if err != nil {
			conn.Close()
			continue
		}
		tmp := make([]byte, 1400)
		n, err := conn.Read(tmp)
		conn.Close()
		if err == nil && n >= 12 {
			respBuf = tmp[:n]
			break
		}
	}

	if len(respBuf) == 0 {
		return
	}

	totalLen := 20 + 8 + len(respBuf)
	pkt := make([]byte, totalLen)
	pkt[0] = 0x45
	pkt[1] = 0x00
	binary.BigEndian.PutUint16(pkt[2:4], uint16(totalLen))
	pkt[8] = 64
	pkt[9] = 17
	copy(pkt[12:16], origDstIP[:])
	copy(pkt[16:20], clientIP[:])

	binary.BigEndian.PutUint16(pkt[20:22], 53)
	binary.BigEndian.PutUint16(pkt[22:24], clientPort)
	binary.BigEndian.PutUint16(pkt[24:26], uint16(8+len(respBuf)))
	copy(pkt[28:], respBuf)

	updateIPv4AndL4Checksum(pkt, 20, 17)
	e.sendToClient(clientIP, pkt)
}

func (e *hostNATEngine) HandlePacketFromHostTUN(pkt []byte) {
	if len(pkt) < 20 || (pkt[0]>>4) != 4 {
		return
	}
	ihl := int(pkt[0]&0x0f) * 4
	totalLen := int(binary.BigEndian.Uint16(pkt[2:4]))
	if ihl < 20 || totalLen > len(pkt) || totalLen < ihl {
		return
	}
	pkt = pkt[:totalLen]

	var dstIP [4]byte
	copy(dstIP[:], pkt[16:20])
	if dstIP != ([4]byte{10, 7, 0, 2}) && dstIP != ([4]byte{10, 7, 0, 3}) {
		return
	}

	proto := pkt[9]
	if proto == 6 && totalLen >= ihl+20 {
		srcPort := binary.BigEndian.Uint16(pkt[ihl : ihl+2])
		dstPort := binary.BigEndian.Uint16(pkt[ihl+2 : ihl+4])
		if srcPort == e.tcpProxyPort {
			e.tcpMu.RLock()
			flow := e.tcpFlows[clientFlowKey{ip: dstIP, port: dstPort}]
			e.tcpMu.RUnlock()
			if flow != nil {
				copy(pkt[12:16], flow.origDstIP[:])
				binary.BigEndian.PutUint16(pkt[ihl:ihl+2], flow.origDstPort)
				clampTCPMSS(pkt, ihl, TCPClampMSS)
				updateIPv4AndL4Checksum(pkt, ihl, 6)
			}
		}
	}

	e.sendToClient(dstIP, pkt)
}

func (e *hostNATEngine) acceptTCPProxyLoop() {
	for {
		clientConn, err := e.tcpListener.AcceptTCP()
		if err != nil {
			if e.ctx.Err() != nil {
				return
			}
			continue
		}
		go e.handleProxiedTCPConn(clientConn)
	}
}

func (e *hostNATEngine) handleProxiedTCPConn(clientConn *net.TCPConn) {
	defer clientConn.Close()
	_ = clientConn.SetNoDelay(true)

	remoteAddr := clientConn.RemoteAddr().(*net.TCPAddr)
	ip4 := remoteAddr.IP.To4()
	if ip4 == nil {
		return
	}
	var cIP [4]byte
	copy(cIP[:], ip4)
	clientPort := uint16(remoteAddr.Port)

	e.tcpMu.RLock()
	flow := e.tcpFlows[clientFlowKey{ip: cIP, port: clientPort}]
	e.tcpMu.RUnlock()
	if flow == nil {
		return
	}

	var targetAddr string
	if flow.origDstPort == 53 {
		targetAddr = "1.1.1.1:53"
	} else {
		targetAddr = fmt.Sprintf("%d.%d.%d.%d:%d",
			flow.origDstIP[0], flow.origDstIP[1], flow.origDstIP[2], flow.origDstIP[3], flow.origDstPort)
	}

	dialer := net.Dialer{Timeout: 10 * time.Second}
	remoteConn, err := dialer.DialContext(e.ctx, "tcp4", targetAddr)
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
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(clientConn, remoteConn)
		done <- struct{}{}
	}()
	<-done
}

func (e *hostNATEngine) handleClientUDP(clientIP [4]byte, clientPort uint16, dstIP [4]byte, dstPort uint16, payload []byte) {
	if dstIP[0] >= 224 || dstIP == [4]byte{255, 255, 255, 255} {
		return
	}

	key := clientFlowKey{ip: clientIP, port: clientPort}
	e.udpMu.Lock()
	entry, ok := e.udpFlows[key]
	if !ok {
		udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
		if err != nil {
			e.udpMu.Unlock()
			return
		}
		entry = &udpFlowEntry{
			conn:       udpConn,
			clientIP:   clientIP,
			clientPort: clientPort,
			lastSeen:   time.Now(),
		}
		e.udpFlows[key] = entry
		go e.readUDPResponsesLoop(entry)
	}
	entry.lastSeen = time.Now()
	e.udpMu.Unlock()

	target := &net.UDPAddr{
		IP:   net.IPv4(dstIP[0], dstIP[1], dstIP[2], dstIP[3]),
		Port: int(dstPort),
	}
	_, _ = entry.conn.WriteToUDP(payload, target)
}

func (e *hostNATEngine) readUDPResponsesLoop(entry *udpFlowEntry) {
	key := clientFlowKey{ip: entry.clientIP, port: entry.clientPort}
	defer func() {
		entry.conn.Close()
		e.udpMu.Lock()
		delete(e.udpFlows, key)
		e.udpMu.Unlock()
	}()

	buf := make([]byte, MaxPacketSz)
	for {
		_ = entry.conn.SetReadDeadline(time.Now().Add(120 * time.Second))
		n, raddr, err := entry.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if n > MaxPacketSz-28 {
			continue
		}
		srcIP4 := raddr.IP.To4()
		if srcIP4 == nil {
			continue
		}

		totalLen := 20 + 8 + n
		pkt := make([]byte, totalLen)
		pkt[0] = 0x45
		pkt[1] = 0x00
		binary.BigEndian.PutUint16(pkt[2:4], uint16(totalLen))
		binary.BigEndian.PutUint16(pkt[4:6], 0)
		binary.BigEndian.PutUint16(pkt[6:8], 0)
		pkt[8] = 64
		pkt[9] = 17
		copy(pkt[12:16], srcIP4)
		copy(pkt[16:20], entry.clientIP[:])

		binary.BigEndian.PutUint16(pkt[20:22], uint16(raddr.Port))
		binary.BigEndian.PutUint16(pkt[22:24], entry.clientPort)
		binary.BigEndian.PutUint16(pkt[24:26], uint16(8+n))
		copy(pkt[28:], buf[:n])

		updateIPv4AndL4Checksum(pkt, 20, 17)
		e.sendToClient(entry.clientIP, pkt)
	}
}

func (e *hostNATEngine) handleClientICMPPing(clientIP [4]byte, dstIP [4]byte, id, seq uint16, payload []byte) {
	targetStr := fmt.Sprintf("%d.%d.%d.%d", dstIP[0], dstIP[1], dstIP[2], dstIP[3])
	pingOK := false

	if conn, err := net.DialTimeout("ip4:icmp", targetStr, 2*time.Second); err == nil {
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		req := make([]byte, 8+len(payload))
		req[0] = 8
		req[1] = 0
		binary.BigEndian.PutUint16(req[4:6], id)
		binary.BigEndian.PutUint16(req[6:8], seq)
		copy(req[8:], payload)
		binary.BigEndian.PutUint16(req[2:4], internetChecksum(req))
		if _, err := conn.Write(req); err == nil {
			rb := make([]byte, 1500)
			if n, err := conn.Read(rb); err == nil && n >= 8 {
				pingOK = true
			}
		}
		conn.Close()
	}

	if !pingOK {
		var cmd *exec.Cmd
		if runtime.GOOS == "windows" {
			cmd = exec.Command("ping", "-n", "1", "-w", "1800", targetStr)
		} else if runtime.GOOS == "darwin" {
			cmd = exec.Command("ping", "-c", "1", "-W", "1800", targetStr)
		} else {
			cmd = exec.Command("ping", "-c", "1", "-W", "2", targetStr)
		}
		if err := cmd.Run(); err == nil {
			pingOK = true
		}
	}

	if !pingOK {
		return
	}

	e.sendSyntheticICMPEchoReply(clientIP, dstIP, id, seq, payload)
}

func (e *hostNATEngine) sendSyntheticICMPEchoReply(clientIP [4]byte, dstIP [4]byte, id, seq uint16, payload []byte) {
	totalLen := 20 + 8 + len(payload)
	pkt := make([]byte, totalLen)
	pkt[0] = 0x45
	pkt[1] = 0x00
	binary.BigEndian.PutUint16(pkt[2:4], uint16(totalLen))
	pkt[8] = 56
	pkt[9] = 1
	copy(pkt[12:16], dstIP[:])
	copy(pkt[16:20], clientIP[:])

	pkt[20] = 0
	pkt[21] = 0
	binary.BigEndian.PutUint16(pkt[24:26], id)
	binary.BigEndian.PutUint16(pkt[26:28], seq)
	copy(pkt[28:], payload)

	binary.BigEndian.PutUint16(pkt[22:24], internetChecksum(pkt[20:]))
	binary.BigEndian.PutUint16(pkt[10:12], internetChecksum(pkt[:20]))

	e.sendToClient(clientIP, pkt)
}

// ============================================================================
// CLIENT MODE (WSS-Only Persistent Auto-Reconnect + Sleep/Wake Recovery)
// ============================================================================

// extractWSSToken extracts the single best wss:// (or ws://) token from a
// semicolon-separated token list, preferring trycloudflare.com and ignoring
// legacy direct IP:port tokens.
func extractWSSToken(tokenList string) string {
	var bestFallback string
	for _, part := range strings.Split(tokenList, ";") {
		cand := strings.TrimSpace(part)
		if cand == "" || !strings.Contains(cand, "#") {
			continue
		}
		lower := strings.ToLower(cand)
		if !strings.HasPrefix(lower, "wss://") && !strings.HasPrefix(lower, "ws://") {
			continue
		}
		if strings.Contains(lower, ".trycloudflare.com") {
			return cand
		}
		if bestFallback == "" {
			bestFallback = cand
		}
	}
	return bestFallback
}

func parseWSSToken(pairToken string) (host, port, expectedFP string, err error) {
	parts := strings.SplitN(strings.TrimSpace(pairToken), "#", 2)
	if len(parts) != 2 {
		return "", "", "", fmt.Errorf("invalid WSS pairing token; expected wss://<domain>#<sha256-fingerprint>")
	}
	remoteEndpoint := strings.TrimSpace(parts[0])
	expectedFP = strings.ToLower(strings.TrimSpace(parts[1]))
	lower := strings.ToLower(remoteEndpoint)
	if !strings.HasPrefix(lower, "wss://") && !strings.HasPrefix(lower, "ws://") {
		return "", "", "", fmt.Errorf("unsupported non-WSS endpoint: %s", remoteEndpoint)
	}
	cleanHostPort := remoteEndpoint[strings.Index(remoteEndpoint, "://")+3:]
	cleanHostPort = strings.TrimSuffix(cleanHostPort, "/")
	if !strings.Contains(cleanHostPort, ":") {
		cleanHostPort += ":443"
	}
	host, port, err = net.SplitHostPort(cleanHostPort)
	if err != nil {
		host = cleanHostPort
		port = "443"
	}
	if host == "" || expectedFP == "" {
		return "", "", "", fmt.Errorf("incomplete WSS pairing token")
	}
	return host, port, expectedFP, nil
}

func runWSSClientLoop(ctx context.Context, dev tun.Device, ifName, pairToken, pairCode string, fullRoute bool) error {
	staticToken := extractWSSToken(pairToken)
	cleanCode := strings.TrimSpace(pairCode)
	if staticToken == "" && strings.Contains(cleanCode, "#") {
		staticToken = extractWSSToken(cleanCode)
		cleanCode = ""
	}
	if staticToken == "" && cleanCode == "" {
		return fmt.Errorf("client requires a 6-digit code or wss:// pairing token")
	}

	// Single persistent TUN reader goroutine for the entire lifetime of the client process.
	// Active WebSocket sessions plug into clientHolder so reconnects never leak TUN readers.
	clientHolder := &activeSessionHolder{}
	tunErrCh := make(chan error, 1)
	go func() {
		offset := tunPacketOffset()
		bufs := [][]byte{make([]byte, MaxPacketSz+64)}
		sizes := []int{0}
		for {
			n, err := dev.Read(bufs, sizes, offset)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				select {
				case tunErrCh <- fmt.Errorf("tun read error: %w", err):
				default:
				}
				return
			}
			for i := 0; i < n; i++ {
				pktLen := sizes[i]
				if pktLen < 20 || pktLen > 65535 {
					continue
				}
				raw := bufs[i][offset : offset+pktLen]
				if (raw[0] >> 4) != 4 {
					continue
				}
				_ = clientHolder.Send(raw)
			}
		}
	}()

	var lastGoodToken string
	if staticToken != "" {
		lastGoodToken = staticToken
	} else if cached := extractWSSToken(loadLocalCodeCache(cleanCode)); cached != "" {
		lastGoodToken = cached
	}

	everConnected := false
	backoff := 1500 * time.Millisecond
	const maxBackoff = 6 * time.Second

	for ctx.Err() == nil {
		select {
		case err := <-tunErrCh:
			return err
		default:
		}

		// Always sweep any leftover split routes from a prior sleep/drop before waiting or dialing.
		cleanupOrphanedSplitRoutes()

		// Step 1: Ensure physical network (gateway + outbound HTTPS) is actually ready.
		physLANIP, physGW, err := waitForPhysicalNetwork(ctx, everConnected)
		if err != nil {
			return err
		}

		// Step 2: Try the last known good WSS endpoint first for instant wake-from-sleep recovery.
		triedFastToken := ""
		if lastGoodToken != "" {
			if everConnected {
				fmt.Printf("TUNNEL_RECONNECTING=Reconnecting to Home PC [%s]...\n", cleanCode)
			}
			triedFastToken = lastGoodToken
			wasEstablished, sessErr := connectAndRunWSSSession(ctx, dev, clientHolder, ifName, lastGoodToken, fullRoute, physLANIP, physGW, 5*time.Second)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if wasEstablished {
				everConnected = true
				backoff = 1500 * time.Millisecond
				log.Printf("[Reconnect] Tunnel interrupted (%v). Reconnecting automatically...", sessErr)
				fmt.Printf("TUNNEL_RECONNECTING=Connection interrupted - reconnecting...\n")
				sleepWithContext(ctx, 800*time.Millisecond)
				continue
			}
			log.Printf("[Reconnect] Cached relay endpoint unavailable (%v); refreshing from Code Relay...", sessErr)
		}

		// Step 3: If using a 6-digit code, resolve the latest live WSS endpoint from the Home PC.
		activeToken := staticToken
		if activeToken == "" && cleanCode != "" {
			if everConnected {
				fmt.Printf("TUNNEL_RECONNECTING=Looking up Home PC [%s]...\n", cleanCode)
			}
			resolved, rerr := resolveWSSPairingCode(ctx, cleanCode, everConnected || triedFastToken != "")
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if rerr != nil {
				log.Printf("[Reconnect] %v. Retrying in %s...", rerr, backoff)
				fmt.Printf("TUNNEL_RECONNECTING=Waiting for Home PC [%s]...\n", cleanCode)
				sleepWithContext(ctx, backoff)
				backoff = nextBackoff(backoff, maxBackoff)
				continue
			}
			activeToken = resolved
		}

		// Avoid immediately redialing the exact same token we just failed on 200ms ago unless backoff passed
		if activeToken == "" {
			sleepWithContext(ctx, backoff)
			backoff = nextBackoff(backoff, maxBackoff)
			continue
		}

		// Re-check gateway right before dialing in case network settled during rendezvous
		if freshGW := detectPhysicalGateway(); freshGW != "" {
			physGW = freshGW
		}
		if freshLAN := getLocalLANIP(); freshLAN != "" && freshLAN != "127.0.0.1" && !strings.HasPrefix(freshLAN, "10.7.0.") {
			physLANIP = freshLAN
		}

		wasEstablished, sessErr := connectAndRunWSSSession(ctx, dev, clientHolder, ifName, activeToken, fullRoute, physLANIP, physGW, 8*time.Second)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if wasEstablished {
			everConnected = true
			lastGoodToken = activeToken
			if cleanCode != "" {
				saveLocalCodeCache(cleanCode, activeToken)
			}
			backoff = 1500 * time.Millisecond
			log.Printf("[Reconnect] Tunnel interrupted (%v). Reconnecting automatically...", sessErr)
			fmt.Printf("TUNNEL_RECONNECTING=Connection interrupted - reconnecting...\n")
			sleepWithContext(ctx, 800*time.Millisecond)
			continue
		}

		if activeToken == lastGoodToken {
			// Clear stale cached token if fresh dial also failed
			lastGoodToken = ""
		}
		log.Printf("[Reconnect] Cloud WebSocket dial failed (%v). Retrying in %s...", sessErr, backoff)
		if cleanCode != "" {
			fmt.Printf("TUNNEL_RECONNECTING=Retrying Home PC [%s]...\n", cleanCode)
		} else {
			fmt.Printf("TUNNEL_RECONNECTING=Retrying Cloud Relay...\n")
		}
		sleepWithContext(ctx, backoff)
		backoff = nextBackoff(backoff, maxBackoff)
	}

	return ctx.Err()
}

func nextBackoff(cur, max time.Duration) time.Duration {
	next := cur + 1500*time.Millisecond
	if next > max {
		return max
	}
	return next
}

func sleepWithContext(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func waitForPhysicalNetwork(ctx context.Context, reconnecting bool) (string, string, error) {
	logged := false
	for ctx.Err() == nil {
		if useTUNBridge {
			if probeInternetReachable(ctx) {
				lan := getLocalLANIP()
				if logged {
					log.Printf("[Network] Active network online (LAN %s).", lan)
				}
				return lan, "", nil
			}
		} else {
			gw := detectPhysicalGateway()
			lan := getLocalLANIP()
			if gw != "" && lan != "" && lan != "127.0.0.1" && !strings.HasPrefix(lan, "10.7.0.") {
				if probeInternetReachable(ctx) {
					if logged {
						log.Printf("[Network] Physical network online (LAN %s, Gateway %s).", lan, gw)
					}
					return lan, gw, nil
				}
			}
		}
		if !logged {
			logged = true
			if reconnecting {
				log.Printf("[Reconnect] Waiting for Wi-Fi / internet connection after wake or network change...")
				fmt.Printf("TUNNEL_RECONNECTING=Waiting for Wi-Fi / network...\n")
			} else {
				log.Printf("[Network] Waiting for active internet connection...")
				fmt.Printf("TUNNEL_RECONNECTING=Waiting for network...\n")
			}
		}
		sleepWithContext(ctx, 1500*time.Millisecond)
	}
	return "", "", ctx.Err()
}

func probeInternetReachable(ctx context.Context) bool {
	targets := []string{"1.1.1.1:443", "8.8.8.8:443"}
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	for _, addr := range targets {
		pCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		conn, err := dialer.DialContext(pCtx, "tcp4", addr)
		cancel()
		if err == nil {
			conn.Close()
			return true
		}
	}
	return false
}

func connectAndRunWSSSession(
	ctx context.Context,
	dev tun.Device,
	clientHolder *activeSessionHolder,
	ifName, pairToken string,
	fullRoute bool,
	physLANIP, origGW string,
	dialTimeout time.Duration,
) (bool, error) {
	hostOnly, portOnly, expectedFP, err := parseWSSToken(pairToken)
	if err != nil {
		return false, err
	}

	log.Printf("Dialing Home Host via Outbound Cloud WebSocket Relay (HTTPS Port %s) at %s...", portOnly, hostOnly)
	conn, br, dialedIPv4, err := dialCloudWebSocket(ctx, hostOnly, portOnly, expectedFP, dialTimeout)
	if err != nil {
		return false, err
	}

	cleanupRoutes := func() {}
	if fullRoute && !useTUNBridge {
		cleanupRoutes = setupClientSplitRoutes(ifName, dialedIPv4, physLANIP, origGW)
	}
	defer func() {
		cleanupRoutes()
		conn.Close()
	}()

	log.Printf("TUNNEL ESTABLISHED via Cloud WebSocket Relay (%s -> %s)! Virtual IP 10.7.0.2 active.", hostOnly, dialedIPv4)
	err = bridgeClientWebSocket(ctx, dev, clientHolder, conn, br)
	return true, err
}

func dialCloudWebSocket(ctx context.Context, host, port, expectedFP string, timeout time.Duration) (net.Conn, *bufio.Reader, string, error) {
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Resolve IPv4 explicitly so we can pin the exact remote IP in the /32 split-route bypass
	ips, err := net.DefaultResolver.LookupIP(dialCtx, "ip4", host)
	if err != nil || len(ips) == 0 {
		if err != nil {
			return nil, nil, "", fmt.Errorf("DNS lookup failed for %s: %w", host, err)
		}
		return nil, nil, "", fmt.Errorf("no IPv4 address found for %s", host)
	}

	var rawConn net.Conn
	var dialedIP string
	var lastDialErr error
	dialer := &net.Dialer{Timeout: timeout, KeepAlive: 10 * time.Second}
	for _, ip := range ips {
		ip4 := ip.To4()
		if ip4 == nil {
			continue
		}
		candIP := ip4.String()
		c, derr := dialer.DialContext(dialCtx, "tcp4", net.JoinHostPort(candIP, port))
		if derr == nil {
			rawConn = c
			dialedIP = candIP
			break
		}
		lastDialErr = derr
	}
	if rawConn == nil {
		return nil, nil, "", fmt.Errorf("TCP dial to %s failed: %w", host, lastDialErr)
	}

	if tc, ok := rawConn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(10 * time.Second)
	}

	tlsConf := &tls.Config{
		ServerName: host,
		MinVersion: tls.VersionTLS12,
	}
	tlsConn := tls.Client(rawConn, tlsConf)
	if err := tlsConn.HandshakeContext(dialCtx); err != nil {
		rawConn.Close()
		return nil, nil, "", fmt.Errorf("TLS handshake failed: %w", err)
	}

	_ = tlsConn.SetDeadline(time.Now().Add(timeout))

	var keyBytes [16]byte
	_, _ = rand.Read(keyBytes[:])
	wsKey := base64.StdEncoding.EncodeToString(keyBytes[:])

	req := fmt.Sprintf("GET /tunnel HTTP/1.1\r\n"+
		"Host: %s\r\n"+
		"Upgrade: websocket\r\n"+
		"Connection: Upgrade\r\n"+
		"Sec-WebSocket-Key: %s\r\n"+
		"Sec-WebSocket-Version: 13\r\n"+
		"X-HomeVPN-Token: %s\r\n"+
		"User-Agent: Mozilla/5.0 (Windows NT 10.0; Win64; x64)\r\n\r\n",
		host, wsKey, expectedFP)

	if _, err := tlsConn.Write([]byte(req)); err != nil {
		tlsConn.Close()
		return nil, nil, "", err
	}

	br := bufio.NewReader(tlsConn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		tlsConn.Close()
		return nil, nil, "", err
	}
	if !strings.Contains(statusLine, "101") {
		tlsConn.Close()
		return nil, nil, "", fmt.Errorf("unexpected HTTP upgrade status: %s", strings.TrimSpace(statusLine))
	}

	serverFP := ""
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			tlsConn.Close()
			return nil, nil, "", err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			break
		}
		if strings.HasPrefix(strings.ToLower(line), "x-homevpn-fp:") {
			serverFP = strings.ToLower(strings.TrimSpace(line[len("x-homevpn-fp:"):]))
		}
	}

	if serverFP != "" && serverFP != expectedFP {
		tlsConn.Close()
		return nil, nil, "", fmt.Errorf("host fingerprint mismatch: got %s, expected %s", serverFP, expectedFP)
	}

	_ = tlsConn.SetDeadline(time.Time{})
	return tlsConn, br, dialedIP, nil
}

func bridgeClientWebSocket(ctx context.Context, dev tun.Device, clientHolder *activeSessionHolder, conn net.Conn, br *bufio.Reader) error {
	sessCtx, cancelSess := context.WithCancel(ctx)
	defer cancelSess()

	errCh := make(chan error, 4)
	reportErr := func(err error) {
		select {
		case errCh <- err:
		default:
		}
		cancelSess()
		_ = conn.Close()
	}

	var writeMu sync.Mutex
	sid := clientHolder.Set(func(pkt []byte) error {
		if err := writeWSFrameWithDeadline(conn, &writeMu, 0x02, pkt, true, 6*time.Second); err != nil {
			reportErr(fmt.Errorf("ws write error: %w", err))
			return err
		}
		return nil
	})
	defer clientHolder.Clear(sid)

	// Active WebSocket Ping keepalive + system sleep/Modern Standby wall-clock jump detector
	go func() {
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		lastWall := time.Now().Round(0)
		lastPing := time.Now()
		for {
			select {
			case <-sessCtx.Done():
				return
			case now := <-ticker.C:
				wallNow := now.Round(0)
				wallGap := wallNow.Sub(lastWall)
				lastWall = wallNow

				// If wall clock jumped > 6 seconds across a 1-second tick, the laptop slept/hibernated
				if wallGap > 6*time.Second || wallGap < -6*time.Second {
					log.Printf("[Power] System sleep/resume detected (gap %.1fs) - refreshing tunnel...", wallGap.Seconds())
					reportErr(fmt.Errorf("system sleep/resume detected"))
					return
				}

				if time.Since(lastPing) >= ClientPingEvery {
					lastPing = time.Now()
					if err := writeWSFrameWithDeadline(conn, &writeMu, 0x09, []byte("hb"), true, 5*time.Second); err != nil {
						reportErr(fmt.Errorf("ws keepalive ping failed: %w", err))
						return
					}
				}
			}
		}
	}()

	// WebSocket receive loop with read deadline enforced on every frame
	go func() {
		for {
			_ = conn.SetReadDeadline(time.Now().Add(ClientReadLimit))
			opcode, payload, err := readWSFrame(br)
			if err != nil {
				reportErr(fmt.Errorf("ws receive error: %w", err))
				return
			}
			switch opcode {
			case 0x08:
				reportErr(errors.New("ws closed by peer"))
				return
			case 0x09:
				_ = writeWSFrameWithDeadline(conn, &writeMu, 0x0A, payload, true, 5*time.Second)
			case 0x0A:
				// Pong received; connection is alive
			case 0x02:
				if len(payload) >= 20 {
					if err := writeIPv4ToTUN(dev, payload); err != nil {
						reportErr(fmt.Errorf("tun write error: %w", err))
						return
					}
				}
			}
		}
	}()

	select {
	case <-ctx.Done():
		_ = writeWSFrameWithDeadline(conn, &writeMu, 0x08, nil, true, 500*time.Millisecond)
		_ = conn.Close()
		return ctx.Err()
	case err := <-errCh:
		return err
	}
}

// ============================================================================
// ROUTING & AUTO-DNS PRESERVATION HELPERS
// ============================================================================

func detectPhysicalGateway() string {
	if runtime.GOOS == "linux" {
		return ""
	}
	if runtime.GOOS == "darwin" {
		out, err := exec.Command("route", "-n", "get", "default").CombinedOutput()
		if err == nil {
			for _, line := range strings.Split(string(out), "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, "gateway:") {
					gw := strings.TrimSpace(strings.TrimPrefix(line, "gateway:"))
					if net.ParseIP(gw) != nil && gw != "10.7.0.1" {
						return gw
					}
				}
			}
		}
		return ""
	}

	// Fast path: parse `route print 0.0.0.0` (~15ms, avoids PowerShell startup overhead)
	if out, err := exec.Command("route", "print", "0.0.0.0").CombinedOutput(); err == nil {
		bestGW := ""
		bestMetric := int(^uint(0) >> 1)
		for _, line := range strings.Split(string(out), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 5 && fields[0] == "0.0.0.0" && fields[1] == "0.0.0.0" {
				gw := fields[2]
				ifaceIP := fields[3]
				if gw == "0.0.0.0" || gw == "10.7.0.1" || strings.HasPrefix(ifaceIP, "10.7.0.") {
					continue
				}
				if ip := net.ParseIP(gw); ip == nil || ip.To4() == nil {
					continue
				}
				metric, merr := strconv.Atoi(fields[4])
				if merr != nil {
					metric = 9999
				}
				if metric < bestMetric {
					bestMetric = metric
					bestGW = gw
				}
			}
		}
		if bestGW != "" {
			return bestGW
		}
	}

	// Fallback: PowerShell Get-NetRoute
	psCmd := `(Get-NetRoute -DestinationPrefix '0.0.0.0/0' | Where-Object { $_.NextHop -ne '0.0.0.0' -and $_.NextHop -ne '10.7.0.1' } | Sort-Object { $_.RouteMetric + $_.InterfaceMetric } | Select-Object -First 1).NextHop`
	out, err := exec.Command("powershell", "-NoProfile", "-Command", psCmd).CombinedOutput()
	if err == nil {
		gw := strings.TrimSpace(string(out))
		if net.ParseIP(gw) != nil {
			return gw
		}
	}
	return ""
}

func detectAutoDNSServers() []string {
	if runtime.GOOS == "darwin" {
		out, err := exec.Command("scutil", "--dns").CombinedOutput()
		if err != nil {
			return nil
		}
		seen := map[string]bool{}
		var result []string
		for _, line := range strings.Split(string(out), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "nameserver[") {
				parts := strings.SplitN(line, ":", 2)
				if len(parts) == 2 {
					ipStr := strings.TrimSpace(parts[1])
					ip := net.ParseIP(ipStr)
					if ip != nil && ip.To4() != nil && !strings.HasPrefix(ipStr, "10.7.0.") && !seen[ipStr] {
						seen[ipStr] = true
						result = append(result, ipStr)
					}
				}
			}
		}
		return result
	}
	psCmd := `(Get-NetIPConfiguration | Where-Object { $_.IPv4DefaultGateway -ne $null }).DNSServer.ServerAddresses`
	out, err := exec.Command("powershell", "-NoProfile", "-Command", psCmd).CombinedOutput()
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var result []string
	for _, line := range strings.Split(string(out), "\n") {
		ipStr := strings.TrimSpace(line)
		ip := net.ParseIP(ipStr)
		if ip != nil && ip.To4() != nil && !strings.HasPrefix(ipStr, "10.7.0.") && !seen[ipStr] {
			seen[ipStr] = true
			result = append(result, ipStr)
		}
	}
	return result
}

func isSameLANPrefix(ipA, ipB string) bool {
	a := net.ParseIP(ipA).To4()
	b := net.ParseIP(ipB).To4()
	if a == nil || b == nil {
		return false
	}
	return a[0] == b[0] && a[1] == b[1] && (a[2]&0xfc) == (b[2]&0xfc)
}

func cleanupOrphanedSplitRoutes() {
	if useTUNBridge || runtime.GOOS == "linux" {
		return
	}
	if runtime.GOOS == "darwin" {
		_ = exec.Command("route", "-n", "delete", "-net", "0.0.0.0/1", "10.7.0.1").Run()
		_ = exec.Command("route", "-n", "delete", "-net", "128.0.0.0/1", "10.7.0.1").Run()
		return
	}
	_ = exec.Command("route", "delete", "0.0.0.0", "mask", "128.0.0.0", "10.7.0.1").Run()
	_ = exec.Command("route", "delete", "128.0.0.0", "mask", "128.0.0.0", "10.7.0.1").Run()
}

func setupClientSplitRoutes(ifName, hostIP, physLANIP, origGW string) func() {
	log.Printf("Configuring Split-Tunnel Gateway Routes (Wi-Fi kept on Automatic DHCP DNS)...")

	if runtime.GOOS == "darwin" {
		addedHostRoute := false
		if origGW != "" && hostIP != "" && hostIP != "127.0.0.1" && !isSameLANPrefix(hostIP, physLANIP) {
			_ = exec.Command("route", "-n", "delete", "-host", hostIP).Run()
			if out, err := exec.Command("route", "-n", "add", "-host", hostIP, origGW).CombinedOutput(); err != nil {
				log.Printf("Notice: macOS host route setup: %v (%s)", err, strings.TrimSpace(string(out)))
			} else {
				addedHostRoute = true
			}
		}

		autoDNSList := detectAutoDNSServers()
		var routedDNS []string
		for _, dnsIP := range autoDNSList {
			if dnsIP != origGW && dnsIP != hostIP && dnsIP != physLANIP {
				_ = exec.Command("route", "-n", "add", "-host", dnsIP, "10.7.0.1").Run()
				routedDNS = append(routedDNS, dnsIP)
			}
		}

		_ = exec.Command("route", "-n", "add", "-net", "0.0.0.0/1", "10.7.0.1").Run()
		_ = exec.Command("route", "-n", "add", "-net", "128.0.0.0/1", "10.7.0.1").Run()
		_ = exec.Command("dscacheutil", "-flushcache").Run()
		_ = exec.Command("killall", "-HUP", "mDNSResponder").Run()

		log.Printf("Full-Tunnel Routing ACTIVE on macOS (Automatic DNS preserved; all Port 53 lookups tunneled transparently).")

		return func() {
			log.Printf("Restoring original macOS network routes...")
			_ = exec.Command("route", "-n", "delete", "-net", "0.0.0.0/1", "10.7.0.1").Run()
			_ = exec.Command("route", "-n", "delete", "-net", "128.0.0.0/1", "10.7.0.1").Run()
			for _, dnsIP := range routedDNS {
				_ = exec.Command("route", "-n", "delete", "-host", dnsIP, "10.7.0.1").Run()
			}
			if addedHostRoute && hostIP != "" && hostIP != "127.0.0.1" {
				_ = exec.Command("route", "-n", "delete", "-host", hostIP, origGW).Run()
			}
			_ = exec.Command("dscacheutil", "-flushcache").Run()
			_ = exec.Command("killall", "-HUP", "mDNSResponder").Run()
			log.Printf("Original macOS network routes restored.")
		}
	}

	addedHostRoute := false
	if origGW != "" && hostIP != "" && hostIP != "127.0.0.1" && !isSameLANPrefix(hostIP, physLANIP) {
		_ = exec.Command("route", "delete", hostIP).Run()
		if out, err := exec.Command("route", "add", hostIP, "mask", "255.255.255.255", origGW, "metric", "1").CombinedOutput(); err != nil {
			log.Printf("Notice: host route setup: %v (%s)", err, strings.TrimSpace(string(out)))
		} else {
			addedHostRoute = true
		}
	}

	autoDNSList := detectAutoDNSServers()
	var routedDNS []string
	for _, dnsIP := range autoDNSList {
		if dnsIP != origGW && dnsIP != hostIP && dnsIP != physLANIP {
			_ = exec.Command("route", "add", dnsIP, "mask", "255.255.255.255", "10.7.0.1", "metric", "1").Run()
			routedDNS = append(routedDNS, dnsIP)
		}
	}

	_ = exec.Command("netsh", "interface", "ip", "set", "dns", fmt.Sprintf("name=%s", ifName), "static", "10.7.0.1", "validate=no").Run()
	_ = exec.Command("netsh", "interface", "ip", "set", "interface", ifName, "metric=2").Run()

	_ = exec.Command("route", "add", "0.0.0.0", "mask", "128.0.0.0", "10.7.0.1", "metric", "2").Run()
	_ = exec.Command("route", "add", "128.0.0.0", "mask", "128.0.0.0", "10.7.0.1", "metric", "2").Run()
	_ = exec.Command("ipconfig", "/flushdns").Run()

	log.Printf("Full-Tunnel Routing ACTIVE (Automatic DNS preserved; all Port 53 lookups tunneled transparently).")

	return func() {
		log.Printf("Restoring original network routes...")
		_ = exec.Command("route", "delete", "0.0.0.0", "mask", "128.0.0.0", "10.7.0.1").Run()
		_ = exec.Command("route", "delete", "128.0.0.0", "mask", "128.0.0.0", "10.7.0.1").Run()
		for _, dnsIP := range routedDNS {
			_ = exec.Command("route", "delete", dnsIP, "mask", "255.255.255.255", "10.7.0.1").Run()
		}
		if addedHostRoute && hostIP != "" && hostIP != "127.0.0.1" {
			_ = exec.Command("route", "delete", hostIP, "mask", "255.255.255.255").Run()
		}
		_ = exec.Command("ipconfig", "/flushdns").Run()
		log.Printf("Original network routes restored.")
	}
}

func getLocalLANIP() string {
	conn, err := net.Dial("udp4", "8.8.8.8:80")
	if err != nil {
		return "127.0.0.1"
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).IP.String()
}

func clampTCPMSS(pkt []byte, ihl int, maxMSS uint16) {
	if len(pkt) < ihl+20 {
		return
	}
	flags := pkt[ihl+13]
	if (flags & 0x02) == 0 {
		return
	}
	dataOffset := int(pkt[ihl+12]>>4) * 4
	if dataOffset <= 20 || len(pkt) < ihl+dataOffset {
		return
	}
	opts := pkt[ihl+20 : ihl+dataOffset]
	for i := 0; i < len(opts); {
		kind := opts[i]
		if kind == 0 {
			break
		}
		if kind == 1 {
			i++
			continue
		}
		if i+1 >= len(opts) {
			break
		}
		optLen := int(opts[i+1])
		if optLen < 2 || i+optLen > len(opts) {
			break
		}
		if kind == 2 && optLen == 4 {
			curMSS := binary.BigEndian.Uint16(opts[i+2 : i+4])
			if curMSS > maxMSS {
				binary.BigEndian.PutUint16(opts[i+2:i+4], maxMSS)
			}
			return
		}
		i += optLen
	}
}

func updateIPv4AndL4Checksum(pkt []byte, ihl int, proto byte) {
	pkt[10], pkt[11] = 0, 0
	binary.BigEndian.PutUint16(pkt[10:12], internetChecksum(pkt[:ihl]))

	totalLen := len(pkt)
	l4Len := totalLen - ihl
	if proto == 6 && l4Len >= 20 {
		pkt[ihl+16], pkt[ihl+17] = 0, 0
	} else if proto == 17 && l4Len >= 8 {
		pkt[ihl+6], pkt[ihl+7] = 0, 0
	} else {
		return
	}

	var sum uint32
	sum += uint32(binary.BigEndian.Uint16(pkt[12:14]))
	sum += uint32(binary.BigEndian.Uint16(pkt[14:16]))
	sum += uint32(binary.BigEndian.Uint16(pkt[16:18]))
	sum += uint32(binary.BigEndian.Uint16(pkt[18:20]))
	sum += uint32(proto)
	sum += uint32(l4Len)

	l4 := pkt[ihl:totalLen]
	for i := 0; i+1 < len(l4); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(l4[i : i+2]))
	}
	if len(l4)%2 == 1 {
		sum += uint32(l4[len(l4)-1]) << 8
	}
	for (sum >> 16) > 0 {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	csum := ^uint16(sum)
	if proto == 6 {
		binary.BigEndian.PutUint16(pkt[ihl+16:ihl+18], csum)
	} else if proto == 17 {
		if csum == 0 {
			csum = 0xffff
		}
		binary.BigEndian.PutUint16(pkt[ihl+6:ihl+8], csum)
	}
}

func internetChecksum(data []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(data); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(data[i : i+2]))
	}
	if len(data)%2 == 1 {
		sum += uint32(data[len(data)-1]) << 8
	}
	for (sum >> 16) > 0 {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return ^uint16(sum)
}

func configureInterfaceIP(ifName, ipAddr, mask string) error {
	if runtime.GOOS == "darwin" {
		peerIP := "10.7.0.1"
		if ipAddr == "10.7.0.1" {
			peerIP = "10.7.0.2"
		}
		out, err := exec.Command("ifconfig", ifName, "inet", ipAddr, peerIP, "mtu", fmt.Sprintf("%d", DefaultMTU), "up").CombinedOutput()
		if err != nil {
			return fmt.Errorf("%v (%s)", err, strings.TrimSpace(string(out)))
		}
		_ = exec.Command("route", "-n", "add", "-net", "10.7.0.0/24", "-interface", ifName).Run()
		return nil
	}

	_ = exec.Command("netsh", "interface", "ipv4", "set", "interface", ifName, "dadtransmits=0", "store=active").Run()

	var lastErr error
	for attempt := 0; attempt < 6; attempt++ {
		if attempt > 0 {
			time.Sleep(250 * time.Millisecond)
		}
		cmd := exec.Command("netsh", "interface", "ip", "set", "address",
			fmt.Sprintf("name=%s", ifName), "static", ipAddr, mask)
		out, err := cmd.CombinedOutput()
		if err == nil {
			return nil
		}
		lastErr = fmt.Errorf("%v (%s)", err, strings.TrimSpace(string(out)))
	}
	return lastErr
}

func loadOrCreatePersistentCert() (tls.Certificate, string, bool, error) {
	certPath := dataFilePath(CertFileName)

	if data, err := os.ReadFile(certPath); err == nil {
		var certBlock, keyBlock *pem.Block
		rest := data
		for {
			var b *pem.Block
			b, rest = pem.Decode(rest)
			if b == nil {
				break
			}
			if b.Type == "CERTIFICATE" {
				certBlock = b
			} else if strings.Contains(b.Type, "PRIVATE KEY") {
				keyBlock = b
			}
		}
		if certBlock != nil && keyBlock != nil {
			certPEM := pem.EncodeToMemory(certBlock)
			keyPEM := pem.EncodeToMemory(keyBlock)
			if tlsCert, err := tls.X509KeyPair(certPEM, keyPEM); err == nil {
				sum := sha256.Sum256(certBlock.Bytes)
				fp := hex.EncodeToString(sum[:])
				return tlsCert, fp, true, nil
			}
		}
	}

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, "", false, err
	}

	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-1 * time.Hour),
		NotAfter:     time.Now().Add(10 * 365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}

	derBytes, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		return tls.Certificate{}, "", false, err
	}

	sum := sha256.Sum256(derBytes)
	fingerprint := hex.EncodeToString(sum[:])

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes})
	keyBytes, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return tls.Certificate{}, "", false, err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes})

	combined := append([]byte{}, certPEM...)
	combined = append(combined, keyPEM...)
	_ = os.WriteFile(certPath, combined, 0600)

	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	return tlsCert, fingerprint, false, err
}

// ============================================================================
// 6-DIGIT STATIC CODE RENDEZVOUS ENGINE (AES-256-GCM + WSS Discovery)
// ============================================================================

func loadOrCreateHostPairingCode(cliCode, fingerprint string) string {
	cleanCLI := strings.TrimSpace(cliCode)
	codePath := dataFilePath("host_code.txt")

	if len(cleanCLI) == 6 && isAllDigits(cleanCLI) {
		_ = os.WriteFile(codePath, []byte(cleanCLI), 0600)
		return cleanCLI
	}

	if data, err := os.ReadFile(codePath); err == nil {
		saved := strings.TrimSpace(string(data))
		if len(saved) == 6 && isAllDigits(saved) {
			return saved
		}
	}

	var rnd [4]byte
	if _, err := io.ReadFull(rand.Reader, rnd[:]); err != nil {
		sum := sha256.Sum256([]byte(fingerprint))
		copy(rnd[:], sum[:4])
	}
	num := (binary.BigEndian.Uint32(rnd[:]) % 900000) + 100000
	generated := fmt.Sprintf("%06d", num)
	_ = os.WriteFile(codePath, []byte(generated), 0600)
	return generated
}

func isAllDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func deriveRendezvousTopic(code string) string {
	clean := strings.TrimSpace(code)
	sum := sha256.Sum256([]byte("HomeVPN-Phase5-Rendezvous-Topic-v1:" + clean))
	return "hvpn5_" + hex.EncodeToString(sum[:12])
}

func encryptPairingPayload(code, pairingString string) (string, error) {
	clean := strings.TrimSpace(code)
	key := sha256.Sum256([]byte("HomeVPN-Phase5-Rendezvous-Key-v1:" + clean))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	plain := fmt.Sprintf("%d|%s", time.Now().Unix(), strings.TrimSpace(pairingString))
	sealed := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return "HVPN5:" + base64.RawURLEncoding.EncodeToString(sealed), nil
}

func decryptPairingPayload(code, line string) (string, int64, error) {
	idx := strings.Index(line, "HVPN5:")
	if idx == -1 {
		return "", 0, errors.New("no HVPN5 prefix")
	}
	token := strings.TrimSpace(line[idx+len("HVPN5:"):])
	if sp := strings.IndexAny(token, " \t\r\n\"'"); sp != -1 {
		token = token[:sp]
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return "", 0, err
	}
	clean := strings.TrimSpace(code)
	key := sha256.Sum256([]byte("HomeVPN-Phase5-Rendezvous-Key-v1:" + clean))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return "", 0, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", 0, err
	}
	ns := gcm.NonceSize()
	if len(raw) <= ns {
		return "", 0, errors.New("ciphertext too short")
	}
	plainBytes, err := gcm.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", 0, err
	}
	plain := string(plainBytes)
	parts := strings.SplitN(plain, "|", 2)
	if len(parts) != 2 || !strings.Contains(parts[1], "#") {
		return "", 0, errors.New("invalid decrypted format")
	}
	var ts int64
	_, _ = fmt.Sscanf(parts[0], "%d", &ts)
	return strings.TrimSpace(parts[1]), ts, nil
}

func saveLocalCodeCache(code, pairingString string) {
	cachePath := dataFilePath("vpn_code_cache.txt")
	line := fmt.Sprintf("%s=%s\n", strings.TrimSpace(code), strings.TrimSpace(pairingString))
	_ = os.WriteFile(cachePath, []byte(line), 0600)
}

func loadLocalCodeCache(code string) string {
	cachePath := dataFilePath("vpn_code_cache.txt")
	data, err := os.ReadFile(cachePath)
	if err != nil {
		return ""
	}
	prefix := strings.TrimSpace(code) + "="
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, prefix) {
			val := strings.TrimSpace(strings.TrimPrefix(line, prefix))
			if wss := extractWSSToken(val); wss != "" {
				return wss
			}
		}
	}
	return ""
}

var (
	rendezvousMu       sync.RWMutex
	rendezvousCode     string
	rendezvousPayload  string
	rendezvousStarted  bool
	rendezvousUpdateCh = make(chan struct{}, 4)
)

func getRendezvousPairing() (string, string) {
	rendezvousMu.RLock()
	defer rendezvousMu.RUnlock()
	return rendezvousCode, rendezvousPayload
}

func updateCodeRendezvousPayload(code, pairingString string) {
	cleanCode := strings.TrimSpace(code)
	cleanPair := strings.TrimSpace(pairingString)
	if cleanCode == "" || cleanPair == "" {
		return
	}
	rendezvousMu.Lock()
	rendezvousCode = cleanCode
	rendezvousPayload = cleanPair
	rendezvousMu.Unlock()

	saveLocalCodeCache(cleanCode, cleanPair)
	select {
	case rendezvousUpdateCh <- struct{}{}:
	default:
	}
}

func getNtfyRelays() []string {
	return []string{
		"https://ntfy.sh",
		"https://ntfy.envs.net",
		"https://ntfy.tedomum.net",
		"https://ntfy.hostux.net",
	}
}

func getPipingRelays() []string {
	return []string{
		"https://ppng.io",
		"https://piping.nwtgck.org",
	}
}

func startCodeRendezvousPublisher(ctx context.Context, code, pairingString string) {
	cleanCode := strings.TrimSpace(code)
	cleanPair := strings.TrimSpace(pairingString)
	if cleanCode == "" || cleanPair == "" {
		return
	}

	updateCodeRendezvousPayload(cleanCode, cleanPair)

	rendezvousMu.Lock()
	if rendezvousStarted {
		rendezvousMu.Unlock()
		return
	}
	rendezvousStarted = true
	rendezvousMu.Unlock()

	topic := deriveRendezvousTopic(cleanCode)
	ntfyRelays := getNtfyRelays()
	pipingRelays := getPipingRelays()

	var pubMu sync.Mutex
	var lastPub time.Time

	publishToNtfy := func(force bool) {
		pubMu.Lock()
		if !force && time.Since(lastPub) < 500*time.Millisecond {
			pubMu.Unlock()
			return
		}
		lastPub = time.Now()
		pubMu.Unlock()

		curCode, curPair := getRendezvousPairing()
		payload, err := encryptPairingPayload(curCode, curPair)
		if err != nil {
			return
		}
		for _, base := range ntfyRelays {
			go func(b string) {
				client := &http.Client{Timeout: 8 * time.Second}
				req, err := http.NewRequestWithContext(ctx, "POST", b+"/"+topic, strings.NewReader(payload))
				if err != nil {
					return
				}
				req.Header.Set("Cache", "yes")
				req.Header.Set("Title", "HomeVPN")
				req.Header.Set("User-Agent", "HomeVPN/5.0")
				resp, err := client.Do(req)
				if err == nil && resp != nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
			}(base)
		}
	}

	publishToNtfy(true)
	fmt.Printf("CODE_RELAY_READY=%s\n", cleanCode)
	log.Printf("[CodeRelay] 6-Digit Access Code [%s] is active and broadcasting live WSS Relay!", cleanCode)

	go func() {
		ticker := time.NewTicker(20 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-rendezvousUpdateCh:
				publishToNtfy(true)
			case <-ticker.C:
				publishToNtfy(false)
			}
		}
	}()

	for _, base := range ntfyRelays {
		go func(b string) {
			for ctx.Err() == nil {
				req, err := http.NewRequestWithContext(ctx, "GET", b+"/"+topic+"_req/raw", nil)
				if err != nil {
					time.Sleep(4 * time.Second)
					continue
				}
				req.Header.Set("User-Agent", "HomeVPN/5.0")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					time.Sleep(4 * time.Second)
					continue
				}
				scanner := bufio.NewScanner(resp.Body)
				for scanner.Scan() {
					if strings.TrimSpace(scanner.Text()) != "" {
						publishToNtfy(true)
					}
				}
				resp.Body.Close()
				time.Sleep(2 * time.Second)
			}
		}(base)
	}

	for _, pbase := range pipingRelays {
		go func(pb string) {
			client := &http.Client{Timeout: 45 * time.Second}
			for ctx.Err() == nil {
				curCode, curPair := getRendezvousPairing()
				payload, err := encryptPairingPayload(curCode, curPair)
				if err != nil {
					time.Sleep(2 * time.Second)
					continue
				}
				req, err := http.NewRequestWithContext(ctx, "POST", pb+"/"+topic, strings.NewReader(payload))
				if err != nil {
					time.Sleep(4 * time.Second)
					continue
				}
				req.Header.Set("User-Agent", "HomeVPN/5.0")
				resp, err := client.Do(req)
				if err == nil && resp != nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(600 * time.Millisecond):
				}
			}
		}(pbase)
	}

	go func() {
		udpAddr, err := net.ResolveUDPAddr("udp4", "0.0.0.0:48444")
		if err != nil {
			return
		}
		conn, err := net.ListenUDP("udp4", udpAddr)
		if err != nil {
			return
		}
		go func() {
			<-ctx.Done()
			conn.Close()
		}()
		buf := make([]byte, 512)
		wantMsg := "HVPN5_DISCOVER:" + topic
		for {
			n, raddr, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if strings.TrimSpace(string(buf[:n])) == wantMsg {
				curCode, curPair := getRendezvousPairing()
				if payload, err := encryptPairingPayload(curCode, curPair); err == nil {
					_, _ = conn.WriteToUDP([]byte(payload), raddr)
				}
			}
		}
	}()
}

func getLocalBroadcastAddresses() []net.IP {
	seen := map[string]bool{
		"255.255.255.255": true,
		"127.0.0.1":       true,
	}
	out := []net.IP{
		net.IPv4bcast,
		net.IPv4(127, 0, 0, 1),
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return out
	}
	for _, iface := range ifaces {
		if (iface.Flags & net.FlagUp) == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok || ipnet.IP == nil {
				continue
			}
			ip4 := ipnet.IP.To4()
			mask := ipnet.Mask
			if ip4 == nil || len(mask) != 4 || ip4[0] == 127 || (ip4[0] == 10 && ip4[1] == 7 && ip4[2] == 0) {
				continue
			}
			bcast := net.IPv4(
				ip4[0]|(^mask[0]),
				ip4[1]|(^mask[1]),
				ip4[2]|(^mask[2]),
				ip4[3]|(^mask[3]),
			)
			s := bcast.String()
			if !seen[s] {
				seen[s] = true
				out = append(out, bcast)
			}
		}
	}
	return out
}

func resolveWSSPairingCode(ctx context.Context, code string, sendWakeFirst bool) (string, error) {
	cleanCode := strings.TrimSpace(code)
	log.Printf("[CodeRelay] Looking up Home PC WSS Relay for 6-Digit Code [%s]...", cleanCode)
	topic := deriveRendezvousTopic(cleanCode)
	ntfyRelays := getNtfyRelays()
	pipingRelays := getPipingRelays()

	sendWakePing := func() {
		for _, base := range ntfyRelays {
			go func(b string) {
				client := &http.Client{Timeout: 4 * time.Second}
				req, err := http.NewRequestWithContext(ctx, "POST", b+"/"+topic+"_req", strings.NewReader("REQ"))
				if err != nil {
					return
				}
				req.Header.Set("User-Agent", "HomeVPN/5.0")
				resp, err := client.Do(req)
				if err == nil && resp != nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
			}(base)
		}
	}

	if sendWakeFirst {
		sendWakePing()
		sleepWithContext(ctx, 800*time.Millisecond)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
	}

	type candidate struct {
		token string
		ts    int64
	}

	pollOnce := func() string {
		resCh := make(chan candidate, len(ntfyRelays)*2+2)
		var wg sync.WaitGroup

		endpoints := []string{
			"/" + topic + "/raw?poll=1&since=12h",
			"/" + topic + "/json?poll=1&since=12h",
		}

		for _, base := range ntfyRelays {
			for _, ep := range endpoints {
				wg.Add(1)
				go func(urlStr string) {
					defer wg.Done()
					client := &http.Client{Timeout: 4 * time.Second}
					req, err := http.NewRequestWithContext(ctx, "GET", urlStr, nil)
					if err != nil {
						return
					}
					req.Header.Set("User-Agent", "HomeVPN/5.0")
					resp, err := client.Do(req)
					if err != nil {
						return
					}
					defer resp.Body.Close()
					var best candidate
					scanner := bufio.NewScanner(resp.Body)
					for scanner.Scan() {
						tok, ts, err := decryptPairingPayload(cleanCode, scanner.Text())
						if err != nil {
							continue
						}
						wss := extractWSSToken(tok)
						if wss != "" && ts >= best.ts {
							best = candidate{token: wss, ts: ts}
						}
					}
					if best.token != "" {
						resCh <- best
					}
				}(base + ep)
			}
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
			if err != nil {
				return
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(500 * time.Millisecond))
			msg := []byte("HVPN5_DISCOVER:" + topic)
			for _, bcastIP := range getLocalBroadcastAddresses() {
				_, _ = conn.WriteToUDP(msg, &net.UDPAddr{IP: bcastIP, Port: 48444})
			}
			buf := make([]byte, 1024)
			for {
				n, _, err := conn.ReadFromUDP(buf)
				if err != nil || n == 0 {
					break
				}
				if tok, ts, err := decryptPairingPayload(cleanCode, string(buf[:n])); err == nil {
					if wss := extractWSSToken(tok); wss != "" {
						resCh <- candidate{token: wss, ts: ts + 100}
						break
					}
				}
			}
		}()

		wg.Wait()
		close(resCh)

		var winner candidate
		for c := range resCh {
			if c.token == "" {
				continue
			}
			if winner.token == "" || c.ts >= winner.ts {
				winner = c
			}
		}
		return winner.token
	}

	if tok := pollOnce(); tok != "" {
		saveLocalCodeCache(cleanCode, tok)
		log.Printf("[CodeRelay] Resolved 6-Digit Code [%s] to active Home PC WSS Relay!", cleanCode)
		return tok, nil
	}

	sendWakePing()

	liveCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	liveCh := make(chan string, 16)

	for _, base := range ntfyRelays {
		go func(b string) {
			req, err := http.NewRequestWithContext(liveCtx, "GET", b+"/"+topic+"/raw?since=12h", nil)
			if err != nil {
				return
			}
			req.Header.Set("User-Agent", "HomeVPN/5.0")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			scanner := bufio.NewScanner(resp.Body)
			for scanner.Scan() {
				if tok, _, err := decryptPairingPayload(cleanCode, scanner.Text()); err == nil {
					if wss := extractWSSToken(tok); wss != "" {
						select {
						case liveCh <- wss:
						default:
						}
						return
					}
				}
			}
		}(base)
	}

	for _, pbase := range pipingRelays {
		go func(pb string) {
			for liveCtx.Err() == nil {
				req, err := http.NewRequestWithContext(liveCtx, "GET", pb+"/"+topic, nil)
				if err != nil {
					return
				}
				req.Header.Set("User-Agent", "HomeVPN/5.0")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					sleepWithContext(liveCtx, 1200*time.Millisecond)
					continue
				}
				body, rerr := io.ReadAll(io.LimitReader(resp.Body, 4096))
				resp.Body.Close()
				if rerr == nil {
					if tok, _, err := decryptPairingPayload(cleanCode, string(body)); err == nil {
						if wss := extractWSSToken(tok); wss != "" {
							select {
							case liveCh <- wss:
							default:
							}
							return
						}
					}
				}
				sleepWithContext(liveCtx, 800*time.Millisecond)
			}
		}(pbase)
	}

	go func() {
		ticker := time.NewTicker(2500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-liveCtx.Done():
				return
			case <-ticker.C:
				sendWakePing()
				if tok := pollOnce(); tok != "" {
					select {
					case liveCh <- tok:
					default:
					}
					return
				}
			}
		}
	}()

	select {
	case tok := <-liveCh:
		saveLocalCodeCache(cleanCode, tok)
		log.Printf("[CodeRelay] Resolved 6-Digit Code [%s] via live Home PC handshake!", cleanCode)
		return tok, nil
	case <-liveCtx.Done():
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("could not find an active Home PC WSS Relay for code [%s]", cleanCode)
	}
}
