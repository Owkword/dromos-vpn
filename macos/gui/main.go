package main

import (
	"bufio"
	"crypto/rand"
	"embed"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed ui.html logo.png gsap.min.js Flip.min.js
var embeddedUI embed.FS

type appState struct {
	mu             sync.RWMutex
	Role           string `json:"role"`
	HostCode       string `json:"hostCode"`
	ClientCode     string `json:"clientCode"`
	Status         string `json:"status"`
	Connected      bool   `json:"connected"`
	Connecting     bool   `json:"connecting"`
	IsErr          bool   `json:"isErr"`
	VIP            string `json:"vip"`
	ConnectedSince int64  `json:"connectedSince"`
	StartAtLogin   bool   `json:"startAtLogin"`

	logs        []logItem
	subscribers map[chan string]struct{}

	hostCmd       *exec.Cmd
	clientTailCmd *exec.Cmd
	clientRunning bool
	appSupportDir string
	macOSBinDir   string
}

type logItem struct {
	Line string `json:"line"`
	Kind string `json:"kind"`
}

type savedPrefs struct {
	Role       string `json:"role"`
	ClientCode string `json:"clientCode"`
}

func newAppState() *appState {
	home, _ := os.UserHomeDir()
	supportDir := filepath.Join(home, "Library", "Application Support", "DromosVPN")
	_ = os.MkdirAll(supportDir, 0700)

	exePath, _ := os.Executable()
	binDir := filepath.Dir(exePath)

	st := &appState{
		Role:          "server",
		VIP:           "10.7.0.1",
		Status:        "Ready to host",
		subscribers:   make(map[chan string]struct{}),
		appSupportDir: supportDir,
		macOSBinDir:   binDir,
	}
	st.loadConfig()
	return st
}

func (s *appState) configPath() string      { return filepath.Join(s.appSupportDir, "config.json") }
func (s *appState) hostCodePath() string    { return filepath.Join(s.appSupportDir, "host_code.txt") }
func (s *appState) clientLogPath() string   { return filepath.Join(s.appSupportDir, "client_tunnel.log") }
func (s *appState) clientPidPath() string   { return filepath.Join(s.appSupportDir, "client_tunnel.pid") }
func (s *appState) guiUrlPath() string      { return filepath.Join(s.appSupportDir, "gui_url.txt") }
func (s *appState) launchAgentPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", "com.dromos.vpn.plist")
}

func (s *appState) loadConfig() {
	if raw, err := os.ReadFile(s.configPath()); err == nil {
		var p savedPrefs
		if json.Unmarshal(raw, &p) == nil {
			if p.Role == "server" || p.Role == "client" {
				s.Role = p.Role
			}
			s.ClientCode = p.ClientCode
		}
	}
	s.HostCode = s.getOrCreateHostCode()
	_, err := os.Stat(s.launchAgentPath())
	s.StartAtLogin = (err == nil)
	if s.Role == "server" {
		s.VIP = "10.7.0.1"
		s.Status = fmt.Sprintf("Ready to host • [%s]", s.HostCode)
	} else {
		s.VIP = "10.7.0.2"
		if len(s.ClientCode) == 6 {
			s.Status = fmt.Sprintf("Client Ready • [%s]", s.ClientCode)
		} else {
			s.Status = "Client Ready • Tap Connect"
		}
	}
}

func (s *appState) saveConfig() {
	p := savedPrefs{Role: s.Role, ClientCode: s.ClientCode}
	if b, err := json.MarshalIndent(p, "", "  "); err == nil {
		_ = os.WriteFile(s.configPath(), b, 0600)
	}
}

func (s *appState) getOrCreateHostCode() string {
	if b, err := os.ReadFile(s.hostCodePath()); err == nil {
		c := strings.TrimSpace(string(b))
		if len(c) == 6 && isDigits(c) {
			return c
		}
	}
	var r [4]byte
	_, _ = io.ReadFull(rand.Reader, r[:])
	code := fmt.Sprintf("%06d", (binary.BigEndian.Uint32(r[:])%900000)+100000)
	_ = os.WriteFile(s.hostCodePath(), []byte(code), 0600)
	return code
}

func isDigits(v string) bool {
	if len(v) == 0 {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return false
		}
	}
	return true
}

func (s *appState) broadcast(evt map[string]any) {
	b, err := json.Marshal(evt)
	if err != nil {
		return
	}
	msg := string(b)
	s.mu.RLock()
	for ch := range s.subscribers {
		select {
		case ch <- msg:
		default:
		}
	}
	s.mu.RUnlock()
}

func (s *appState) addLog(line, kind string) {
	s.mu.Lock()
	s.logs = append(s.logs, logItem{Line: line, Kind: kind})
	if len(s.logs) > 250 {
		s.logs = s.logs[len(s.logs)-250:]
	}
	s.mu.Unlock()
	s.broadcast(map[string]any{"type": "log", "line": line, "kind": kind})
}

func (s *appState) setState(status string, connected, connecting bool, vip string, isErr bool) {
	s.mu.Lock()
	s.Status = status
	s.Connected = connected
	s.Connecting = connecting
	s.VIP = vip
	s.IsErr = isErr
	if connected && s.ConnectedSince == 0 {
		s.ConnectedSince = time.Now().Unix()
	} else if !connected {
		s.ConnectedSince = 0
	}
	snap := s.snapshotLocked()
	s.mu.Unlock()
	s.broadcast(snap)
}

func (s *appState) snapshotLocked() map[string]any {
	return map[string]any{
		"type":           "state",
		"role":           s.Role,
		"hostCode":       s.HostCode,
		"clientCode":     s.ClientCode,
		"status":         s.Status,
		"connected":      s.Connected,
		"connecting":     s.Connecting,
		"isErr":          s.IsErr,
		"vip":            s.VIP,
		"connectedSince": s.ConnectedSince,
		"startAtLogin":   s.StartAtLogin,
	}
}

func (s *appState) archBin(base string) string {
	arch := "amd64"
	if runtime.GOARCH == "arm64" {
		arch = "arm64"
	}
	cand := filepath.Join(s.macOSBinDir, fmt.Sprintf("%s-%s", base, arch))
	if _, err := os.Stat(cand); err == nil {
		return cand
	}
	return filepath.Join(s.macOSBinDir, base)
}

func (s *appState) startTunnel(role, code string) {
	s.mu.Lock()
	if s.hostCmd != nil || s.clientRunning {
		s.mu.Unlock()
		return
	}
	s.Role = role
	s.saveConfig()
	s.mu.Unlock()

	homevpn := s.archBin("homevpn")
	if _, err := os.Stat(homevpn); err != nil {
		s.addLog("[Error] Bundled homevpn binary not found.", "err")
		s.setState("Engine binary missing", false, false, "10.7.0.1", true)
		return
	}

	if role == "server" {
		hostCode := s.getOrCreateHostCode()
		cfPath := s.archBin("cloudflared")
		s.setState(fmt.Sprintf("Starting Host [%s]...", hostCode), false, true, "10.7.0.1", false)
		s.addLog(fmt.Sprintf("[Starting] homevpn -mode server -notun -code %q -cloudbridge=true", hostCode), "")

		cmd := exec.Command(homevpn,
			"-mode", "server",
			"-notun",
			"-code", hostCode,
			"-cloudbridge=true",
			"-datadir", s.appSupportDir,
			"-cloudflared", cfPath,
		)
		pr, pw := io.Pipe()
		cmd.Stdout = pw
		cmd.Stderr = pw
		if err := cmd.Start(); err != nil {
			s.addLog("[Error] Failed to start host engine: "+err.Error(), "err")
			s.setState("Failed to start host", false, false, "10.7.0.1", true)
			return
		}
		s.mu.Lock()
		s.hostCmd = cmd
		s.mu.Unlock()

		go func() {
			sc := bufio.NewScanner(pr)
			for sc.Scan() {
				s.handleEngineLine(strings.TrimSpace(sc.Text()), "server")
			}
		}()
		go func() {
			_ = cmd.Wait()
			_ = pw.Close()
			s.mu.Lock()
			s.hostCmd = nil
			hc := s.HostCode
			s.mu.Unlock()
			s.addLog("[Stopped] Host tunnel closed.", "")
			s.setState(fmt.Sprintf("Ready to host • [%s]", hc), false, false, "10.7.0.1", false)
		}()
		return
	}

	// Client mode: launch privileged homevpn via native macOS Touch ID / Admin prompt
	clean := filterDigits(code)
	if len(clean) != 6 {
		s.setState("Enter your host device's 6-digit code.", false, false, "10.7.0.2", true)
		return
	}
	s.mu.Lock()
	s.ClientCode = clean
	s.saveConfig()
	s.mu.Unlock()

	s.setState("Authorizing macOS VPN tunnel...", false, true, "10.7.0.2", false)
	s.addLog(fmt.Sprintf("[Starting] homevpn -mode client -code %q -ifname utun -fullroute=true", clean), "")

	_ = os.WriteFile(s.clientLogPath(), []byte{}, 0600)
	_ = os.Remove(s.clientPidPath())

	shellCmd := fmt.Sprintf("nohup %s -mode client -code %s -ifname utun -fullroute=true -datadir %s > %s 2>&1 & echo $! > %s",
		shQuote(homevpn), clean, shQuote(s.appSupportDir), shQuote(s.clientLogPath()), shQuote(s.clientPidPath()))
	as := fmt.Sprintf(`do shell script "%s" with administrator privileges with prompt "Dromos VPN needs administrator access to create the virtual macOS VPN tunnel."`, escAppleScript(shellCmd))

	go func() {
		out, err := exec.Command("/usr/bin/osascript", "-e", as).CombinedOutput()
		if err != nil {
			msg := strings.TrimSpace(string(out))
			if msg == "" {
				msg = err.Error()
			}
			s.addLog("[Cancelled] "+msg, "err")
			s.setState("Authorization cancelled", false, false, "10.7.0.2", true)
			return
		}
		s.mu.Lock()
		s.clientRunning = true
		s.mu.Unlock()
		s.setState(fmt.Sprintf("Connecting to host [%s]...", clean), false, true, "10.7.0.2", false)

		tail := exec.Command("/usr/bin/tail", "-n", "+1", "-f", s.clientLogPath())
		stdout, _ := tail.StdoutPipe()
		if tail.Start() == nil {
			s.mu.Lock()
			s.clientTailCmd = tail
			s.mu.Unlock()
			sc := bufio.NewScanner(stdout)
			for sc.Scan() {
				s.handleEngineLine(strings.TrimSpace(sc.Text()), "client")
			}
			_ = tail.Wait()
		}
	}()
}

func (s *appState) handleEngineLine(line, role string) {
	if line == "" {
		return
	}
	if strings.HasPrefix(line, "PAIRING_CODE=") {
		c := strings.TrimSpace(strings.TrimPrefix(line, "PAIRING_CODE="))
		if len(c) == 6 {
			s.mu.Lock()
			s.HostCode = c
			s.mu.Unlock()
			s.broadcast(map[string]any{"type": "hostCode", "code": c})
		}
		return
	}
	if strings.HasPrefix(line, "CLOUD_PAIRING_TOKEN=") || strings.HasPrefix(line, "VLESS_UUID=") {
		return
	}
	if strings.HasPrefix(line, "TUNNEL_RECONNECTING=") {
		msg := strings.TrimPrefix(line, "TUNNEL_RECONNECTING=")
		s.setState(msg, false, true, "10.7.0.2", false)
		return
	}

	kind := ""
	if strings.Contains(line, "ERROR") || strings.Contains(line, "Failed") || strings.Contains(line, "failed") {
		kind = "err"
	} else if strings.Contains(line, "READY!") || strings.Contains(line, "ESTABLISHED") || strings.Contains(line, "Client connected") || strings.Contains(line, "iPhone connected") {
		kind = "ok"
	}
	s.addLog(line, kind)

	s.mu.RLock()
	hc := s.HostCode
	cc := s.ClientCode
	s.mu.RUnlock()

	if role == "server" {
		if strings.Contains(line, "6-Digit Access Code") && strings.Contains(line, "active") {
			s.setState(fmt.Sprintf("Host Online • Waiting for client [%s]", hc), true, false, "10.7.0.1", false)
		} else if strings.Contains(line, "Client connected") || strings.Contains(line, "iPhone connected") {
			s.setState(fmt.Sprintf("Host Active • Client Connected [%s]", hc), true, false, "10.7.0.1", false)
		} else if strings.Contains(line, "session ended") || strings.Contains(line, "disconnected") {
			s.setState(fmt.Sprintf("Host Online • Waiting for client [%s]", hc), true, false, "10.7.0.1", false)
		}
	} else {
		if strings.Contains(line, "TUNNEL ESTABLISHED") {
			s.setState(fmt.Sprintf("Connected • [%s]", cc), true, false, "10.7.0.2", false)
		}
	}
}

func (s *appState) stopTunnel() {
	s.mu.Lock()
	hCmd := s.hostCmd
	cRun := s.clientRunning
	cTail := s.clientTailCmd
	s.hostCmd = nil
	s.clientRunning = false
	s.clientTailCmd = nil
	hc := s.HostCode
	cc := s.ClientCode
	s.mu.Unlock()

	if hCmd != nil && hCmd.Process != nil {
		_ = hCmd.Process.Signal(syscall.SIGTERM)
		time.AfterFunc(1200*time.Millisecond, func() { _ = hCmd.Process.Kill() })
		s.setState(fmt.Sprintf("Ready to host • [%s]", hc), false, false, "10.7.0.1", false)
	}
	if cTail != nil && cTail.Process != nil {
		_ = cTail.Process.Kill()
	}
	if cRun {
		s.setState("Disconnecting...", false, true, "10.7.0.2", false)
		pidStr := ""
		if b, err := os.ReadFile(s.clientPidPath()); err == nil {
			pidStr = strings.TrimSpace(string(b))
		}
		cleanup := "route -n delete -net 0.0.0.0/1 10.7.0.1 >/dev/null 2>&1; route -n delete -net 128.0.0.0/1 10.7.0.1 >/dev/null 2>&1; dscacheutil -flushcache >/dev/null 2>&1; killall -HUP mDNSResponder >/dev/null 2>&1"
		if len(pidStr) > 0 && isDigits(pidStr) {
			cleanup = fmt.Sprintf("kill -TERM %s >/dev/null 2>&1; sleep 0.6; kill -KILL %s >/dev/null 2>&1; %s", pidStr, pidStr, cleanup)
		} else {
			cleanup = "pkill -TERM -f 'homevpn-.* -mode client' >/dev/null 2>&1; sleep 0.6; " + cleanup
		}
		as := fmt.Sprintf(`do shell script "%s" with administrator privileges`, escAppleScript(cleanup))
		_ = exec.Command("/usr/bin/osascript", "-e", as).Run()
		_ = os.Remove(s.clientPidPath())
		s.addLog("[Stopped] Client tunnel closed & macOS routes restored.", "")
		s.setState(fmt.Sprintf("Client Ready • [%s]", cc), false, false, "10.7.0.2", false)
	}
}

func (s *appState) setStartAtLogin(enabled bool) {
	p := s.launchAgentPath()
	_ = os.MkdirAll(filepath.Dir(p), 0755)
	if enabled {
		launcher := filepath.Join(s.macOSBinDir, "DromosVPN")
		plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>com.dromos.vpn</string>
  <key>ProgramArguments</key><array><string>%s</string></array>
  <key>RunAtLoad</key><true/>
</dict></plist>`, launcher)
		_ = os.WriteFile(p, []byte(plist), 0644)
		s.addLog("[Startup] Start at Login enabled.", "")
	} else {
		_ = os.Remove(p)
		s.addLog("[Startup] Start at Login disabled.", "")
	}
	s.mu.Lock()
	s.StartAtLogin = enabled
	snap := s.snapshotLocked()
	s.mu.Unlock()
	s.broadcast(snap)
}

func openMacWindow(url string) {
	// Prefer Chromium-based --app mode so Dromos opens as a clean frameless desktop app window
	appBrowsers := []string{
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Brave Browser.app/Contents/MacOS/Brave Browser",
		"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
		"/Applications/Chromium.app/Contents/MacOS/Chromium",
	}
	for _, b := range appBrowsers {
		if _, err := os.Stat(b); err == nil {
			_ = exec.Command(b, "--app="+url, "--window-size=548,510").Start()
			return
		}
	}
	_ = exec.Command("/usr/bin/open", url).Start()
}

func filterDigits(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			b.WriteByte(s[i])
		}
	}
	res := b.String()
	if len(res) > 6 {
		res = res[:6]
	}
	return res
}

func shQuote(s string) string         { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
func escAppleScript(s string) string  { return strings.ReplaceAll(strings.ReplaceAll(s, "\\", "\\\\"), "\"", "\\\"") }

func main() {
	st := newAppState()

	// Single-instance check: if Dromos GUI is already running, simply re-open its window!
	if b, err := os.ReadFile(st.guiUrlPath()); err == nil {
		existingURL := strings.TrimSpace(string(b))
		if existingURL != "" {
			client := &http.Client{Timeout: 600 * time.Millisecond}
			if resp, gerr := client.Get(existingURL + "/api/health"); gerr == nil && resp.StatusCode == 200 {
				_ = resp.Body.Close()
				openMacWindow(existingURL)
				return
			}
		}
	}

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		os.Exit(1)
	}
	baseURL := "http://" + ln.Addr().String()
	_ = os.WriteFile(st.guiUrlPath(), []byte(baseURL), 0600)
	defer os.Remove(st.guiUrlPath())

	st.addLog("[Dromos VPN Ready] Static 6-Digit Pairing Code + Outbound Cloud WebSocket Relay active.", "")

	quitCh := make(chan struct{}, 1)
	mux := http.NewServeMux()

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/logo.png":
			data, _ := embeddedUI.ReadFile("logo.png")
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(data)
			return
		case "/gsap.min.js":
			data, _ := embeddedUI.ReadFile("gsap.min.js")
			w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
			_, _ = w.Write(data)
			return
		case "/Flip.min.js":
			data, _ := embeddedUI.ReadFile("Flip.min.js")
			w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
			_, _ = w.Write(data)
			return
		}
		data, _ := embeddedUI.ReadFile("ui.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(data)
	})
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })

	mux.HandleFunc("/api/init", func(w http.ResponseWriter, r *http.Request) {
		st.mu.RLock()
		snap := st.snapshotLocked()
		snap["logs"] = append([]logItem{}, st.logs...)
		st.mu.RUnlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(snap)
	})

	mux.HandleFunc("/api/events", func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "no stream", 500)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		ch := make(chan string, 32)
		st.mu.Lock()
		st.subscribers[ch] = struct{}{}
		st.mu.Unlock()
		defer func() {
			st.mu.Lock()
			delete(st.subscribers, ch)
			st.mu.Unlock()
		}()
		for {
			select {
			case <-r.Context().Done():
				return
			case msg := <-ch:
				_, _ = fmt.Fprintf(w, "data: %s\n\n", msg)
				flusher.Flush()
			}
		}
	})

	mux.HandleFunc("/api/role", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Role string `json:"role"` }
		_ = json.NewDecoder(r.Body).Decode(&req)
		st.mu.Lock()
		if st.hostCmd == nil && !st.clientRunning && (req.Role == "server" || req.Role == "client") {
			st.Role = req.Role
			st.saveConfig()
			if st.Role == "server" {
				st.VIP = "10.7.0.1"
				st.Status = fmt.Sprintf("Ready to host • [%s]", st.HostCode)
			} else {
				st.VIP = "10.7.0.2"
				if len(st.ClientCode) == 6 {
					st.Status = fmt.Sprintf("Client Ready • [%s]", st.ClientCode)
				} else {
					st.Status = "Client Ready • Tap Connect"
				}
			}
			snap := st.snapshotLocked()
			st.mu.Unlock()
			st.broadcast(snap)
			w.WriteHeader(204)
			return
		}
		st.mu.Unlock()
		w.WriteHeader(204)
	})

	mux.HandleFunc("/api/code", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Code string `json:"code"` }
		_ = json.NewDecoder(r.Body).Decode(&req)
		st.mu.Lock()
		st.ClientCode = filterDigits(req.Code)
		st.saveConfig()
		st.mu.Unlock()
		w.WriteHeader(204)
	})

	mux.HandleFunc("/api/toggle", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Role string `json:"role"`
			Code string `json:"code"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		st.mu.RLock()
		active := st.hostCmd != nil || st.clientRunning
		st.mu.RUnlock()
		if active {
			go st.stopTunnel()
		} else {
			go st.startTunnel(req.Role, req.Code)
		}
		w.WriteHeader(204)
	})

	mux.HandleFunc("/api/ping", func(w http.ResponseWriter, r *http.Request) {
		st.mu.RLock()
		target := "10.7.0.1"
		if st.Role == "server" {
			target = "10.7.0.2"
		}
		st.mu.RUnlock()
		st.addLog(fmt.Sprintf("[Ping] Testing tunnel peer %s...", target), "")
		go func() {
			out, err := exec.Command("/sbin/ping", "-c", "2", "-W", "1500", target).CombinedOutput()
			if err == nil {
				for _, l := range strings.Split(string(out), "\n") {
					if strings.Contains(l, "time=") {
						st.addLog(fmt.Sprintf("[Ping] OK (%s): %s", target, strings.TrimSpace(l)), "ok")
						return
					}
				}
				st.addLog(fmt.Sprintf("[Ping] OK (%s): Reply received", target), "ok")
			} else {
				st.addLog(fmt.Sprintf("[Ping] No reply from %s (make sure both devices are connected).", target), "err")
			}
		}()
		w.WriteHeader(204)
	})

	mux.HandleFunc("/api/ip", func(w http.ResponseWriter, r *http.Request) {
		st.addLog("[IP Check] Querying external public IPv4...", "")
		go func() {
			c := &http.Client{Timeout: 5 * time.Second}
			for _, u := range []string{"https://api.ipify.org", "https://icanhazip.com"} {
				resp, err := c.Get(u)
				if err == nil {
					b, _ := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					ip := strings.TrimSpace(string(b))
					if ip != "" {
						st.addLog("[IP Check] Current Public Internet IP: "+ip, "ok")
						return
					}
				}
			}
			st.addLog("[IP Check] Could not reach IP verification service.", "err")
		}()
		w.WriteHeader(204)
	})

	mux.HandleFunc("/api/login-item", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Enabled bool `json:"enabled"` }
		_ = json.NewDecoder(r.Body).Decode(&req)
		st.setStartAtLogin(req.Enabled)
		w.WriteHeader(204)
	})

	mux.HandleFunc("/api/clear-logs", func(w http.ResponseWriter, r *http.Request) {
		st.mu.Lock()
		st.logs = nil
		st.mu.Unlock()
		w.WriteHeader(204)
	})

	mux.HandleFunc("/api/quit", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(204)
		select {
		case quitCh <- struct{}{}:
		default:
		}
	})

	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	openMacWindow(baseURL)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	select {
	case <-sigCh:
	case <-quitCh:
	}
	st.stopTunnel()
	_ = srv.Close()
}
