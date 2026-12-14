package doctor

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Probe is one HTTPS request and what came back. Redirects are not
// followed; Location says where one points.
type Probe struct {
	URL string `json:"url"`
	// ConnectAddr is the address the probe dialed instead of resolving the
	// hostname (the daemon's front); empty means normal system resolution.
	ConnectAddr string `json:"connect_addr,omitempty"`
	RemoteIP    string `json:"remote_ip,omitempty"`
	Status      int    `json:"status,omitempty"`
	// Size is the number of body bytes read (capped at 1 MiB, see
	// SizeTruncated).
	Size          int64  `json:"size"`
	SizeTruncated bool   `json:"size_truncated,omitempty"`
	Server        string `json:"server,omitempty"`
	Via           string `json:"via,omitempty"`
	Location      string `json:"location,omitempty"`
	BodyPrefix    string `json:"body_prefix,omitempty"`
	// TLSVerified says whether the certificate chains to a trusted root for
	// the hostname; the request is made either way.
	TLSVerified bool   `json:"tls_verified"`
	TLSError    string `json:"tls_error,omitempty"`
	Error       string `json:"error,omitempty"`
	DurationMS  int64  `json:"duration_ms"`
}

const (
	probeTimeout   = 5 * time.Second
	maxProbeBody   = 1 << 20
	bodyPrefixSize = 256
	lookupTimeout  = 3 * time.Second
)

// HTTPProbe GETs rawURL. With dialAddr set every connection goes there (SNI
// and Host stay the URL's hostname); otherwise the system resolves it.
func HTTPProbe(ctx context.Context, rawURL, dialAddr string) (p Probe) {
	p = Probe{URL: rawURL, ConnectAddr: dialAddr}
	start := time.Now()
	defer func() { p.DurationMS = time.Since(start).Milliseconds() }()
	u, err := url.Parse(rawURL)
	if err != nil {
		p.Error = err.Error()
		return p
	}
	host := u.Hostname()
	verifyErr := "not checked"
	dialer := &net.Dialer{Timeout: probeTimeout}
	tr := &http.Transport{
		Proxy: nil, // probe the route itself, never an HTTP proxy
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if dialAddr != "" {
				addr = dialAddr
			}
			return dialer.DialContext(ctx, network, addr)
		},
		TLSClientConfig: &tls.Config{
			ServerName:         host,
			InsecureSkipVerify: true, // verified below, reported, never fatal
			VerifyConnection: func(cs tls.ConnectionState) error {
				verifyErr = verifyChain(cs, host)
				return nil
			},
		},
		TLSHandshakeTimeout:   probeTimeout,
		ResponseHeaderTimeout: probeTimeout,
		DisableKeepAlives:     true,
	}
	client := &http.Client{
		Transport: tr,
		Timeout:   probeTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	trace := &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			if a, ok := info.Conn.RemoteAddr().(*net.TCPAddr); ok {
				p.RemoteIP = a.IP.String()
			}
		},
	}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodGet, rawURL, nil)
	if err != nil {
		p.Error = err.Error()
		return p
	}
	req.Header.Set("User-Agent", "tunnelctl-doctor")
	resp, err := client.Do(req)
	if verifyErr == "" {
		p.TLSVerified = true
	} else if verifyErr != "not checked" {
		p.TLSError = verifyErr
	}
	if err != nil {
		p.Error = err.Error()
		return p
	}
	defer resp.Body.Close()
	p.Status = resp.StatusCode
	p.Server = resp.Header.Get("Server")
	p.Via = resp.Header.Get("Via")
	p.Location = resp.Header.Get("Location")
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProbeBody+1))
	if len(body) > maxProbeBody {
		body = body[:maxProbeBody]
		p.SizeTruncated = true
	}
	p.Size = int64(len(body))
	p.BodyPrefix = printablePrefix(body, bodyPrefixSize)
	if err != nil && p.Error == "" {
		p.Error = "read body: " + err.Error()
	}
	return p
}

func verifyChain(cs tls.ConnectionState, host string) string {
	if len(cs.PeerCertificates) == 0 {
		return "no certificate"
	}
	inter := x509.NewCertPool()
	for _, c := range cs.PeerCertificates[1:] {
		inter.AddCert(c)
	}
	_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{DNSName: host, Intermediates: inter})
	if err != nil {
		return err.Error()
	}
	return ""
}

// printablePrefix returns the first n bytes of b as valid UTF-8.
func printablePrefix(b []byte, n int) string {
	if len(b) > n {
		b = b[:n]
	}
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b)
}

// LookupSystem resolves host the way the system does (hosts file included).
func LookupSystem(ctx context.Context, host string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	return net.DefaultResolver.LookupHost(ctx, host)
}

// PublicLookup returns a lookup through the DNS server at addr (host:port),
// skipping the hosts file and the system's resolvers.
func PublicLookup(addr string) func(context.Context, string) ([]string, error) {
	r := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			d := net.Dialer{Timeout: lookupTimeout}
			return d.DialContext(ctx, "udp", addr)
		},
	}
	return func(ctx context.Context, host string) ([]string, error) {
		ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
		defer cancel()
		addrs, err := r.LookupHost(ctx, host)
		var de *net.DNSError
		if errors.As(err, &de) {
			de.Server = addr // the dialer overrides the system's server
		}
		return addrs, err
	}
}

// VPN is a network service from `scutil --nc list`.
type VPN struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Type   string `json:"type,omitempty"`
}

var scutilLine = regexp.MustCompile(`^\*?\s*\(([^)]+)\)\s+\S+\s+(.*?)\s*"([^"]+)"`)

// ParseScutil reads the output of `scutil --nc list`.
func ParseScutil(out string) []VPN {
	vpns := []VPN{}
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		m := scutilLine.FindStringSubmatch(strings.TrimSpace(sc.Text()))
		if m == nil {
			continue
		}
		vpns = append(vpns, VPN{Status: m[1], Type: strings.TrimSpace(m[2]), Name: m[3]})
	}
	return vpns
}

// ListVPNs runs `scutil --nc list` (macOS only).
func ListVPNs(ctx context.Context) ([]VPN, error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "scutil", "--nc", "list").Output()
	if err != nil {
		return []VPN{}, err
	}
	return ParseScutil(string(out)), nil
}
