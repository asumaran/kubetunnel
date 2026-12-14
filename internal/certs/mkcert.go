// Package certs wraps the `mkcert` CLI to generate locally-trusted TLS certs
// for the hostnames configured in kubetunnel.
package certs

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"time"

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
	if os.Geteuid() != 0 || len(created) == 0 {
		if err := os.MkdirAll(certDir, 0o755); err != nil {
			return fmt.Errorf("mkdir cert dir: %w", err)
		}
		return nil
	}
	// As root, only create the directory inside one the config's owner
	// already owns: otherwise a user-written cert_dir could make root create
	// (and hand over) directories anywhere, e.g. under /etc.
	uid, gid, ok := ownerOf(ownerRef)
	if !ok {
		return fmt.Errorf("cert dir %s is missing and the owner of %s is unknown", certDir, ownerRef)
	}
	parent := filepath.Dir(created[len(created)-1])
	if puid, _, ok := lownerOf(parent); !ok || puid != uid {
		return fmt.Errorf("refusing to create cert dir %s: %s is not owned by uid %d (the config owner)", certDir, parent, uid)
	}
	if err := os.MkdirAll(certDir, 0o755); err != nil {
		return fmt.Errorf("mkdir cert dir: %w", err)
	}
	for _, p := range created {
		if err := os.Lchown(p, uid, gid); err != nil {
			return fmt.Errorf("chown %s: %w", p, err)
		}
	}
	return nil
}

// mkcertTimeout bounds one mkcert run: the daemon holds its reload lock
// while issuing.
const mkcertTimeout = 60 * time.Second

// Issue returns the certificate for hostname from certDir, generating it with
// mkcert when there is no usable pair (missing, expired or not covering the
// hostname). It is what the root daemon uses, so it never trusts a path in
// certDir: files are read and written through an os.Root (no escaping via
// symlinks), mkcert writes into a private temp dir, and as root certDir must
// be owned by the owner of ownerRef (the config directory). It reports
// whether a new pair was generated.
func Issue(certDir, ownerRef, hostname string) (*tls.Certificate, bool, error) {
	hostname = dnsname.Normalize(hostname)
	if err := dnsname.Validate(hostname); err != nil {
		return nil, false, err
	}
	root, err := os.OpenRoot(certDir)
	if err != nil {
		return nil, false, fmt.Errorf("open cert dir: %w", err)
	}
	defer root.Close()
	uid, gid := -1, -1
	if os.Geteuid() == 0 {
		want, wgid, ok := ownerOf(ownerRef)
		if !ok {
			return nil, false, fmt.Errorf("owner of %s is unknown", ownerRef)
		}
		fi, err := root.Stat(".")
		if err != nil {
			return nil, false, err
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || int(st.Uid) != want {
			return nil, false, fmt.Errorf("cert dir %s is not owned by uid %d (the config owner)", certDir, want)
		}
		uid, gid = want, wgid
	}
	certName, keyName := hostname+".pem", hostname+"-key.pem"
	if c, err := loadFromRoot(root, certName, keyName); err == nil && usable(c, hostname) {
		return c, false, nil
	}

	if err := Ensure(); err != nil {
		return nil, false, err
	}
	tmp, err := os.MkdirTemp("", "kubetunnel-mkcert-")
	if err != nil {
		return nil, false, err
	}
	defer os.RemoveAll(tmp)
	ctx, cancel := context.WithTimeout(context.Background(), mkcertTimeout)
	defer cancel()
	tmpCert, tmpKey := filepath.Join(tmp, certName), filepath.Join(tmp, keyName)
	out, err := exec.CommandContext(ctx, "mkcert", "-cert-file", tmpCert, "-key-file", tmpKey, hostname).CombinedOutput()
	if err != nil {
		return nil, false, fmt.Errorf("mkcert for %s: %w — output: %s", hostname, err, out)
	}
	certPEM, err := os.ReadFile(tmpCert)
	if err != nil {
		return nil, false, err
	}
	keyPEM, err := os.ReadFile(tmpKey)
	if err != nil {
		return nil, false, err
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, false, fmt.Errorf("load %s: %w", hostname, err)
	}
	if err := writeInRoot(root, certName, certPEM, 0o644, uid, gid); err != nil {
		return nil, false, err
	}
	if err := writeInRoot(root, keyName, keyPEM, 0o600, uid, gid); err != nil {
		return nil, false, err
	}
	return &pair, true, nil
}

func loadFromRoot(root *os.Root, certName, keyName string) (*tls.Certificate, error) {
	certPEM, err := root.ReadFile(certName)
	if err != nil {
		return nil, err
	}
	keyPEM, err := root.ReadFile(keyName)
	if err != nil {
		return nil, err
	}
	c, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// usable reports whether c covers hostname and is valid now.
func usable(c *tls.Certificate, hostname string) bool {
	if c == nil || len(c.Certificate) == 0 {
		return false
	}
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		return false
	}
	now := time.Now()
	return leaf.VerifyHostname(hostname) == nil && now.After(leaf.NotBefore) && now.Before(leaf.NotAfter)
}

// writeInRoot replaces name inside root atomically: a fresh temp file (never
// an existing path), chowned when uid >= 0, then renamed over name. Rename
// replaces a symlink at name instead of following it.
func writeInRoot(root *os.Root, name string, data []byte, mode os.FileMode, uid, gid int) error {
	tmpName := fmt.Sprintf(".%s.tmp-%d", name, time.Now().UnixNano())
	f, err := root.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	_, werr := f.Write(data)
	if werr == nil && uid >= 0 {
		werr = f.Chown(uid, gid)
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = root.Rename(tmpName, name)
	}
	if werr != nil {
		_ = root.Remove(tmpName)
		return fmt.Errorf("write %s: %w", name, werr)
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
	ctx, cancel := context.WithTimeout(context.Background(), mkcertTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "mkcert",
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

// lownerOf is ownerOf without following a symlink at path.
func lownerOf(path string) (uid, gid int, ok bool) {
	fi, err := os.Lstat(path)
	if err != nil {
		return 0, 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return int(st.Uid), int(st.Gid), true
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

// SetCert stores an already loaded cert for hostname.
func (l *Loader) SetCert(hostname string, c *tls.Certificate) {
	l.mu.Lock()
	l.certs[dnsname.Normalize(hostname)] = c
	l.mu.Unlock()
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
