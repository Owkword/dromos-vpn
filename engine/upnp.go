package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

var upnpExternalIPVal atomic.Value // stores string

func getUPnPPublicIP() string {
	if v, ok := upnpExternalIPVal.Load().(string); ok {
		return v
	}
	return ""
}

// startUPnPPortMapper discovers a home router UPnP IGD gateway and maps UDP 500 & 4500
// automatically so iPhones on 5G / away Wi-Fi can reach the Home PC with zero cloud servers.
func startUPnPPortMapper(ctx context.Context) {
	upnpExternalIPVal.Store("")
	tryMap := func() {
		lanIP := getLocalLANIP()
		if lanIP == "" || lanIP == "127.0.0.1" {
			return
		}
		ctrlURL, svcType, err := discoverUPnPControlURL()
		if err != nil {
			return
		}
		err500 := upnpAddPortMapping(ctrlURL, svcType, 500, lanIP, "DromosVPN-IKE")
		err4500 := upnpAddPortMapping(ctrlURL, svcType, 4500, lanIP, "DromosVPN-ESP")
		if err500 != nil && err4500 != nil {
			return
		}
		extIP, _ := upnpGetExternalIP(ctrlURL, svcType)
		prev := getUPnPPublicIP()
		if extIP != "" {
			upnpExternalIPVal.Store(extIP)
			if prev != extIP {
				log.Printf("[iOS/UPnP] Auto-mapped home router UDP 500 & 4500 -> %s (Public IP: %s) — Away/5G direct connect ready!", lanIP, extIP)
			}
		} else if prev == "" {
			log.Printf("[iOS/UPnP] Auto-mapped home router UDP 500 & 4500 -> %s.", lanIP)
		}
	}

	tryMap()
	ticker := time.NewTicker(20 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tryMap()
		}
	}
}

func discoverUPnPControlURL() (string, string, error) {
	targets := []string{
		"urn:schemas-upnp-org:device:InternetGatewayDevice:1",
		"urn:schemas-upnp-org:device:InternetGatewayDevice:2",
		"urn:schemas-upnp-org:service:WANIPConnection:1",
		"urn:schemas-upnp-org:service:WANIPConnection:2",
	}

	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return "", "", err
	}
	defer conn.Close()

	mcast := &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 1900}
	for _, st := range targets {
		req := fmt.Sprintf("M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMAN: \"ssdp:discover\"\r\nMX: 2\r\nST: %s\r\n\r\n", st)
		_, _ = conn.WriteToUDP([]byte(req), mcast)
	}

	_ = conn.SetReadDeadline(time.Now().Add(2500 * time.Millisecond))
	buf := make([]byte, 4096)
	seenLocs := make(map[string]bool)

	for {
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			break
		}
		resp := string(buf[:n])
		var loc string
		for _, line := range strings.Split(resp, "\r\n") {
			if strings.HasPrefix(strings.ToUpper(line), "LOCATION:") {
				loc = strings.TrimSpace(line[9:])
				break
			}
		}
		if loc == "" || seenLocs[loc] {
			continue
		}
		seenLocs[loc] = true
		if ctrlURL, svcType, err := parseUPnPDeviceXML(loc); err == nil {
			return ctrlURL, svcType, nil
		}
	}
	return "", "", fmt.Errorf("no UPnP IGD gateway found")
}

func parseUPnPDeviceXML(locURL string) (string, string, error) {
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(locURL)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return "", "", err
	}

	type upnpService struct {
		ServiceType string `xml:"serviceType"`
		ControlURL  string `xml:"controlURL"`
	}
	var services []upnpService
	dec := xml.NewDecoder(bytes.NewReader(body))
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		if se, ok := tok.(xml.StartElement); ok && se.Name.Local == "service" {
			var s upnpService
			if dec.DecodeElement(&s, &se) == nil {
				services = append(services, s)
			}
		}
	}

	base, err := url.Parse(locURL)
	if err != nil {
		return "", "", err
	}
	for _, s := range services {
		if strings.Contains(s.ServiceType, "WANIPConnection") || strings.Contains(s.ServiceType, "WANPPPConnection") {
			rel, err := url.Parse(strings.TrimSpace(s.ControlURL))
			if err != nil {
				continue
			}
			return base.ResolveReference(rel).String(), strings.TrimSpace(s.ServiceType), nil
		}
	}
	return "", "", fmt.Errorf("no WANIPConnection service in IGD XML")
}

func upnpAddPortMapping(ctrlURL, svcType string, port int, localIP, desc string) error {
	soap := fmt.Sprintf(`<?xml version="1.0"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
<s:Body>
<u:AddPortMapping xmlns:u="%s">
<NewRemoteHost></NewRemoteHost>
<NewExternalPort>%d</NewExternalPort>
<NewProtocol>UDP</NewProtocol>
<NewInternalPort>%d</NewInternalPort>
<NewInternalClient>%s</NewInternalClient>
<NewEnabled>1</NewEnabled>
<NewPortMappingDescription>%s</NewPortMappingDescription>
<NewLeaseDuration>3600</NewLeaseDuration>
</u:AddPortMapping>
</s:Body>
</s:Envelope>`, svcType, port, port, localIP, desc)

	req, err := http.NewRequest("POST", ctrlURL, strings.NewReader(soap))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPAction", fmt.Sprintf(`"%s#AddPortMapping"`, svcType))

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("UPnP AddPortMapping HTTP %d", resp.StatusCode)
	}
	return nil
}

func upnpGetExternalIP(ctrlURL, svcType string) (string, error) {
	soap := fmt.Sprintf(`<?xml version="1.0"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
<s:Body>
<u:GetExternalIPAddress xmlns:u="%s"></u:GetExternalIPAddress>
</s:Body>
</s:Envelope>`, svcType)

	req, err := http.NewRequest("POST", ctrlURL, strings.NewReader(soap))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPAction", fmt.Sprintf(`"%s#GetExternalIPAddress"`, svcType))

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if err != nil {
		return "", err
	}
	s := string(body)
	start := strings.Index(s, "<NewExternalIPAddress>")
	end := strings.Index(s, "</NewExternalIPAddress>")
	if start >= 0 && end > start {
		ip := strings.TrimSpace(s[start+len("<NewExternalIPAddress>") : end])
		if parsed := net.ParseIP(ip); parsed != nil && parsed.To4() != nil {
			return ip, nil
		}
	}
	return "", fmt.Errorf("external IP not found")
}
