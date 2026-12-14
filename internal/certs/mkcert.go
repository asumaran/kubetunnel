// Package certs wraps the `mkcert` CLI to generate locally-trusted TLS certs
// for the hostnames configured in kubetunnel.
package certs

import (
	"crypto/tls"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"sync"
	"syscall"

	"github.com/asumaran/kubetunnel/internal/dnsname"
)

// Ensure verifies mkcert is available on PATH. Returns a helpful error
// otherwise.
func Ensure() error {
	if _, err := exec.LookPath("mkcert"); err != nil {
		return fmt.Errorf("mkcert not found on PATH — install with `brew install mkcert`")
	}
	return nil
}

// Install runs `mkcert -install`, which installs the local CA in the system
// trust store (and Firefox if present).
func Install() error {
	if err := Ensure(); err != nil {
		return err
	}
	cmd := exec.Command("mkcert", "-install")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// EnsureDir creates certDir if it is missing. When the process is root, the
// directories it creates are handed to the owner of ownerRef (the config
// directory), so a root daemon does not leave root-owned dirs in the user's
// home.
func EnsureDir(certDir, ownerRef string) error {
	var created []string
	for p := filepath.Clean(certDir); ; p = filepath.Dir(p) {
		if _, err := os.Stat(p); err == nil {
			break
		}
		created = append(created, p)
		if filepath.Dir(p) == p {
			break
		}
	}
	if err := os.MkdirAll(certDir, 0o755); err != nil {
		return fmt.Errorf("mkdir cert dir: %w", err)
	}
	if os.Geteuid() != 0 || ownerRef == "" || len(created) == 0 {
		return nil
	}
	uid, gid, ok := ownerOf(ownerRef)
	if !ok {
		return nil
	}
	for _, p := range created {
		if err := os.Lchown(p, uid, gid); err != nil {
			return fmt.Errorf("chown %s: %w", p, err)
		}
	}
	return nil
}

// EnsureCert makes sure a cert+key pair exists for the given hostname in
// certDir. If missing, it invokes mkcert to generate one. When the process is
// root, the generated files are handed to the owner of certDir.
// Returns (certPath, keyPath).
func EnsureCert(certDir, hostname string) (string, string, error) {
	hostname = dnsname.Normalize(hostname)
	if err := dnsname.Validate(hostname); err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(certDir, 0o755); err != nil {
		return "", "", fmt.Errorf("mkdir cert dir: %w", err)
	}
	certPath := filepath.Join(certDir, hostname+".pem")
	keyPath := filepath.Join(certDir, hostname+"-key.pem")
	if _, err := os.Stat(certPath); err == nil {
		if _, err := os.Stat(keyPath); err == nil {
			return certPath, keyPath, nil
		}
	}
	if err := Ensure(); err != nil {
		return "", "", err
	}
	cmd := exec.Command("mkcert",
		"-cert-file", certPath,
		"-key-file", keyPath,
		hostname,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", "", fmt.Errorf("mkcert for %s: %w — output: %s", hostname, err, out)
	}
	if os.Geteuid() == 0 {
		if uid, gid, ok := ownerOf(certDir); ok {
			_ = os.Lchown(certPath, uid, gid)
			_ = os.Lchown(keyPath, uid, gid)
		}
	}
	return certPath, keyPath, nil
}

func ownerOf(path string) (uid, gid int, ok bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return int(st.Uid), int(st.Gid), true
}

// Loader is a GetCertificate callback for tls.Config that serves a cert per
// SNI hostname. It is safe for concurrent use: the daemon adds and removes
// certs on reload while handshakes are in flight.
type Loader struct {
	mu    sync.RWMutex
	certs map[string]*tls.Certificate
}

func NewLoader() *Loader {
	return &Loader{certs: make(map[string]*tls.Certificate)}
}

// Set loads the cert for hostname, replacing any previous one.
func (l *Loader) Set(hostname, certPath, keyPath string) error {
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return fmt.Errorf("load %s: %w", hostname, err)
	}
	l.mu.Lock()
	l.certs[dnsname.Normalize(hostname)] = &cert
	l.mu.Unlock()
	return nil
}

// Remove drops the cert for hostname, if any.
func (l *Loader) Remove(hostname string) {
	l.mu.Lock()
	delete(l.certs, dnsname.Normalize(hostname))
	l.mu.Unlock()
}

// Has reports whether a cert is loaded for hostname.
func (l *Loader) Has(hostname string) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	_, ok := l.certs[dnsname.Normalize(hostname)]
	return ok
}

// Hostnames returns the hostnames with a loaded cert, sorted.
func (l *Loader) Hostnames() []string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make([]string, 0, len(l.certs))
	for h := range l.certs {
		out = append(out, h)
	}
	sort.Strings(out)
	return out
}

// GetCertificate implements the tls.Config.GetCertificate signature. An
// unknown SNI fails the handshake instead of serving another hostname's
// cert; only a request without SNI (health probes) gets any cert.
func (l *Loader) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	name := dnsname.Normalize(hello.ServerName)
	l.mu.RLock()
	defer l.mu.RUnlock()
	if name == "" {
		for _, c := range l.certs {
			return c, nil
		}
		return nil, fmt.Errorf("no certificate available")
	}
	if c, ok := l.certs[name]; ok {
		return c, nil
	}
	return nil, fmt.Errorf("no certificate for %q", hello.ServerName)
}
