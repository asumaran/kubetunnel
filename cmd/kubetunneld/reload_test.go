package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/asumaran/kubetunnel/internal/certs"
	"github.com/asumaran/kubetunnel/internal/config"
	"github.com/asumaran/kubetunnel/internal/logging"
	"github.com/asumaran/kubetunnel/internal/proxy"
	"github.com/asumaran/kubetunnel/internal/supervisor"
)

type fakeExecer struct{}

func (fakeExecer) Command(ctx context.Context, t config.Tunnel) *exec.Cmd {
	return exec.CommandContext(ctx, "bash", "-c",
		fmt.Sprintf("printf 'Forwarding from 127.0.0.1:%d\\n'; sleep 60", t.LocalPort))
}

// fakeIssue stands in for certs.Issue: it serves a self-signed pair from
// certDir, generating it when missing, without mkcert.
func fakeIssue(certDir, ownerRef, hostname string) (*tls.Certificate, bool, error) {
	c := filepath.Join(certDir, hostname+".pem")
	k := filepath.Join(certDir, hostname+"-key.pem")
	issued := false
	if _, err := os.Stat(c); err != nil {
		if _, _, err := selfSigned(certDir, hostname); err != nil {
			return nil, false, err
		}
		issued = true
	}
	pair, err := tls.LoadX509KeyPair(c, k)
	if err != nil {
		return nil, false, err
	}
	return &pair, issued, nil
}

func selfSigned(certDir, hostname string) (string, string, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: hostname},
		DNSNames:     []string{hostname},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return "", "", err
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return "", "", err
	}
	c := filepath.Join(certDir, hostname+".pem")
	k := filepath.Join(certDir, hostname+"-key.pem")
	if err := os.WriteFile(c, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return "", "", err
	}
	if err := os.WriteFile(k, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		return "", "", err
	}
	return c, k, nil
}

type env struct {
	dir, cfgPath, hostsFile, allowFile string
	d                                  *daemon
	flushes                            atomic.Int32
}

const baseHosts = "127.0.0.1\tlocalhost\n"

func tunnelYAML(name, host string, port int) string {
	return fmt.Sprintf(`  - name: %s
    hostname: %s
    kube_context: ctx
    namespace: ns
    target: svc/%s
    local_port: %d
`, name, host, name, port)
}

// newEnv starts a daemon (no TLS listener, fake kubectl) over temp files. A
// non-empty allow writes an allowlist owned by the test user, which the
// daemon trusts because it runs with the same euid.
func newEnv(t *testing.T, tunnels string, allow string) *env {
	t.Helper()
	e := &env{dir: t.TempDir()}
	e.cfgPath = filepath.Join(e.dir, "config.yaml")
	e.hostsFile = filepath.Join(e.dir, "hosts")
	e.allowFile = filepath.Join(e.dir, "allowed-suffixes")
	e.writeConfig(t, tunnels)
	if err := os.WriteFile(e.hostsFile, []byte(baseHosts), 0o644); err != nil {
		t.Fatal(err)
	}
	if allow != "" {
		if err := os.WriteFile(e.allowFile, []byte(allow), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Load(e.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	logger, err := logging.New(logging.Options{Dir: filepath.Join(e.dir, "logs"), BufferCap: 100})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	d := &daemon{
		configPath: e.cfgPath,
		hostsFile:  e.hostsFile,
		allowFile:  e.allowFile,
		certDir:    cfg.TLS.CertDir,
		listenAddr: cfg.TLS.ListenAddr,
		socket:     cfg.Control.Socket,
		cfg:        cfg,
		logger:     logger,
		loader:     certs.NewLoader(),
		shutdown:   cancel,
		issueCert:  fakeIssue,
		flushDNS:   func() { e.flushes.Add(1) },
	}
	certsRes := d.syncCerts(cfg)
	d.sup = supervisor.New(logger, fakeExecer{})
	d.prx = proxy.New("127.0.0.1:0", logger, d.sup, d.loader)
	if err := d.prx.Update(cfg.Tunnels); err != nil {
		t.Fatal(err)
	}
	d.syncHosts(cfg, certsRes)
	if err := d.sup.Start(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); d.sup.Stop() })
	e.d = d
	return e
}

func (e *env) writeConfig(t *testing.T, tunnels string) {
	t.Helper()
	head := fmt.Sprintf("tls:\n  cert_dir: %s\n  listen_addr: 127.0.0.1:0\ncontrol:\n  socket: %s\n",
		filepath.Join(e.dir, "certs"), filepath.Join(e.dir, "kt.sock"))
	body := head + "tunnels:\n" + tunnels
	if tunnels == "" {
		body = head + "tunnels: []\n"
	}
	if err := os.WriteFile(e.cfgPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (e *env) writeTunnelsD(t *testing.T, name, tunnels string) string {
	t.Helper()
	dir := filepath.Join(e.dir, "tunnels.d")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("tunnels:\n"+tunnels), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func (e *env) hosts(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(e.hostsFile)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (e *env) servedCertFor(t *testing.T, sni string) string {
	t.Helper()
	c, err := e.d.loader.GetCertificate(&tls.ClientHelloInfo{ServerName: sni})
	if err != nil {
		return ""
	}
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	return leaf.DNSNames[0]
}

func TestReloadEndToEnd(t *testing.T) {
	e := newEnv(t, tunnelYAML("base", "base.example.test", 39001), ".example.test\n")

	// Startup already mapped the configured, allowed hostname.
	if !strings.Contains(e.hosts(t), "127.0.0.1\tbase.example.test\n") {
		t.Fatalf("startup did not write the hosts block:\n%s", e.hosts(t))
	}
	if !strings.HasPrefix(e.hosts(t), baseHosts) {
		t.Fatalf("lines outside the block changed:\n%s", e.hosts(t))
	}

	// Add an allowed and a disallowed hostname through tunnels.d.
	x := e.writeTunnelsD(t, "x.yaml",
		tunnelYAML("a", "a.example.test", 39002)+tunnelYAML("b", "b.other.test", 39003))
	resp, err := e.d.Reload()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(resp.Hosts.Added, ",") != "a.example.test" {
		t.Fatalf("added = %v", resp.Hosts.Added)
	}
	if len(resp.Hosts.Skipped) != 1 || resp.Hosts.Skipped[0].Hostname != "b.other.test" {
		t.Fatalf("skipped = %+v", resp.Hosts.Skipped)
	}
	wantFix := "sudo tunnelctl allow-suffix .other.test --file " + e.allowFile +
		" && tunnelctl --socket " + filepath.Join(e.dir, "kt.sock") + " reload"
	if resp.Hosts.Skipped[0].Fix != wantFix {
		t.Fatalf("fix = %q, want %q", resp.Hosts.Skipped[0].Fix, wantFix)
	}
	if strings.Join(resp.Certs.Issued, ",") != "a.example.test,b.other.test" || len(resp.Certs.Loaded) != 0 {
		t.Fatalf("certs issued = %v", resp.Certs.Issued)
	}
	h := e.hosts(t)
	if !strings.Contains(h, "127.0.0.1\ta.example.test\n") || strings.Contains(h, "b.other.test") {
		t.Fatalf("hosts after add:\n%s", h)
	}
	if got := e.servedCertFor(t, "a.example.test"); got != "a.example.test" {
		t.Fatalf("SNI a.example.test served %q", got)
	}
	if e.flushes.Load() == 0 {
		t.Fatal("DNS cache not flushed after a hosts change")
	}
	st, ok := e.d.sup.StatusFor("a")
	if !ok || st.Source != x {
		t.Fatalf("status of a: %+v", st)
	}

	// Wait for base to run, to check a later reload does not restart it.
	var before supervisor.Status
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if before, _ = e.d.sup.StatusFor("base"); before.State == supervisor.StateRunning {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if before.State != supervisor.StateRunning || before.PID == 0 {
		t.Fatalf("base never reached Running: %+v", before)
	}

	// Remove the tunnels.d file: its hostnames leave the hosts file and the
	// front, the other tunnel keeps running.
	if err := os.Remove(x); err != nil {
		t.Fatal(err)
	}
	flushes := e.flushes.Load()
	resp, err = e.d.Reload()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(resp.Hosts.Removed, ",") != "a.example.test" {
		t.Fatalf("removed = %v", resp.Hosts.Removed)
	}
	if strings.Contains(e.hosts(t), "a.example.test") {
		t.Fatalf("hosts still has a.example.test:\n%s", e.hosts(t))
	}
	if e.d.loader.Has("a.example.test") || e.d.loader.Has("b.other.test") {
		t.Fatal("certs of removed hostnames still loaded")
	}
	if e.servedCertFor(t, "a.example.test") != "" {
		t.Fatal("front still serves a cert for a removed hostname")
	}
	if e.flushes.Load() != flushes+1 {
		t.Fatal("expected one DNS flush for the removal")
	}
	after, _ := e.d.sup.StatusFor("base")
	if after.PID != before.PID || !after.StartedAt.Equal(before.StartedAt) {
		t.Fatalf("base restarted: before %+v after %+v", before, after)
	}

	// A reload with nothing to change writes nothing and flushes nothing.
	resp, err = e.d.Reload()
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Hosts.Added)+len(resp.Hosts.Removed) != 0 || e.flushes.Load() != flushes+1 {
		t.Fatalf("no-op reload changed something: %+v", resp.Hosts)
	}

	// Closing the last tunnel still reloads and empties the block.
	e.writeConfig(t, "")
	resp, err = e.d.Reload()
	if err != nil {
		t.Fatalf("reload with zero tunnels: %v", err)
	}
	if strings.Join(resp.Hosts.Removed, ",") != "base.example.test" || strings.Contains(e.hosts(t), "base.example.test") {
		t.Fatalf("zero tunnels: %+v\n%s", resp.Hosts, e.hosts(t))
	}
}

func TestReloadKeepsInheritedHostname(t *testing.T) {
	// A hostname approved earlier by `sudo tunnelctl install` stays in the
	// block while it is in the config, even outside the allowlist, and is
	// not reported as skipped.
	e := newEnv(t, tunnelYAML("legacy", "legacy.other.test", 39001), ".example.test\n")
	block := "# BEGIN kubetunnel — managed block, do not edit\n127.0.0.1\tlegacy.other.test\n# END kubetunnel\n"
	if err := os.WriteFile(e.hostsFile, []byte(baseHosts+block), 0o644); err != nil {
		t.Fatal(err)
	}
	e.writeConfig(t, tunnelYAML("legacy", "legacy.other.test", 39001)+tunnelYAML("a", "a.example.test", 39002))
	resp, err := e.d.Reload()
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Hosts.Skipped) != 0 || strings.Join(resp.Hosts.Added, ",") != "a.example.test" {
		t.Fatalf("hosts = %+v", resp.Hosts)
	}
	if h := e.hosts(t); !strings.Contains(h, "legacy.other.test") || !strings.Contains(h, "a.example.test") {
		t.Fatalf("hosts:\n%s", h)
	}
}

func TestReloadWithoutAllowlistLeavesHostsAlone(t *testing.T) {
	e := newEnv(t, tunnelYAML("a", "a.example.test", 39001), "")
	resp, err := e.d.Reload()
	if err != nil {
		t.Fatal(err)
	}
	if resp.Hosts.Managed {
		t.Fatal("managed without an allowlist")
	}
	if e.hosts(t) != baseHosts {
		t.Fatalf("hosts file changed:\n%s", e.hosts(t))
	}
	if len(resp.Hosts.Skipped) != 1 || !strings.Contains(resp.Hosts.Skipped[0].Reason, "no usable allowlist") {
		t.Fatalf("skipped = %+v", resp.Hosts.Skipped)
	}
	if e.flushes.Load() != 0 {
		t.Fatal("flushed DNS without a change")
	}
	info := e.d.Info()
	if info.Socket != filepath.Join(e.dir, "kt.sock") {
		t.Fatalf("info socket = %q", info.Socket)
	}
	if info.Allowlist.Valid || info.HostsFile != e.hostsFile || info.AllowFile != e.allowFile ||
		info.TunnelsDir != filepath.Join(e.dir, "tunnels.d") || info.ListenAddr != "127.0.0.1:0" {
		t.Fatalf("info = %+v", info)
	}
}

func TestReloadIgnoresUntrustedAllowlist(t *testing.T) {
	e := newEnv(t, tunnelYAML("a", "a.example.test", 39001), ".example.test\n")
	if err := os.Chmod(e.allowFile, 0o666); err != nil {
		t.Fatal(err)
	}
	e.writeConfig(t, tunnelYAML("a", "a.example.test", 39001)+tunnelYAML("b", "b.example.test", 39002))
	resp, err := e.d.Reload()
	if err != nil {
		t.Fatal(err)
	}
	if resp.Hosts.Managed || strings.Contains(e.hosts(t), "b.example.test") {
		t.Fatalf("a world-writable allowlist was trusted: %+v", resp.Hosts)
	}
	if !strings.Contains(e.d.Info().Allowlist.Reason, "writable") {
		t.Fatalf("info reason = %q", e.d.Info().Allowlist.Reason)
	}
}

func TestReloadHostsWriteFailureIsNotFatal(t *testing.T) {
	e := newEnv(t, tunnelYAML("a", "a.example.test", 39001), ".example.test\n")
	e.d.hostsFile = filepath.Join(e.dir, "missing-dir", "hosts")
	e.writeConfig(t, tunnelYAML("a", "a.example.test", 39001)+tunnelYAML("b", "b.example.test", 39002))
	resp, err := e.d.Reload()
	if err != nil {
		t.Fatalf("a hosts file error failed the reload: %v", err)
	}
	if resp.Hosts.Error == "" {
		t.Fatal("expected hosts.error")
	}
	if !e.d.loader.Has("b.example.test") {
		t.Fatal("the rest of the reload did not apply")
	}
}

func TestReloadBadConfigKeepsState(t *testing.T) {
	e := newEnv(t, tunnelYAML("a", "a.example.test", 39001), ".example.test\n")
	e.writeConfig(t, tunnelYAML("a", "bad host.example.test", 39001))
	if _, err := e.d.Reload(); err == nil || !strings.Contains(err.Error(), "invalid hostname") {
		t.Fatalf("expected invalid hostname error, got %v", err)
	}
	if !strings.Contains(e.hosts(t), "a.example.test") || e.d.Config().Tunnels[0].Hostname != "a.example.test" {
		t.Fatal("a failed reload changed state")
	}
}

func TestReloadConcurrent(t *testing.T) {
	e := newEnv(t, tunnelYAML("a", "a.example.test", 39001), ".example.test\n")
	e.writeTunnelsD(t, "x.yaml", tunnelYAML("x", "x.example.test", 39010))
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := e.d.Reload(); err != nil {
				t.Error(err)
			}
			_ = e.d.Info()
			_, _ = e.d.loader.GetCertificate(&tls.ClientHelloInfo{ServerName: "x.example.test"})
		}()
	}
	wg.Wait()
	if c := strings.Count(e.hosts(t), "# BEGIN kubetunnel"); c != 1 {
		t.Fatalf("%d managed blocks after concurrent reloads:\n%s", c, e.hosts(t))
	}
}

func TestReloadDoesNotPublishHostnameWithoutCert(t *testing.T) {
	e := newEnv(t, tunnelYAML("a", "a.example.test", 39001), ".example.test\n")
	e.d.issueCert = func(certDir, ownerRef, hostname string) (*tls.Certificate, bool, error) {
		if hostname == "b.example.test" {
			return nil, false, fmt.Errorf("mkcert failed")
		}
		return fakeIssue(certDir, ownerRef, hostname)
	}
	e.writeConfig(t, tunnelYAML("a", "a.example.test", 39001)+tunnelYAML("b", "b.example.test", 39002))
	resp, err := e.d.Reload()
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Certs.Errors) != 1 || strings.Contains(e.hosts(t), "b.example.test") {
		t.Fatalf("hostname without cert published: %+v\n%s", resp, e.hosts(t))
	}
	if len(resp.Hosts.Skipped) != 1 || !strings.Contains(resp.Hosts.Skipped[0].Reason, "no certificate") {
		t.Fatalf("skipped = %+v", resp.Hosts.Skipped)
	}
}

func TestReloadKeepsStaleEntryOutsideAllowlist(t *testing.T) {
	e := newEnv(t, tunnelYAML("a", "a.example.test", 39001), ".example.test\n")
	block := "# BEGIN kubetunnel — managed block, do not edit\n127.0.0.1\ta.example.test\n127.0.0.1\tlegacy.other.test\n# END kubetunnel\n"
	if err := os.WriteFile(e.hostsFile, []byte(baseHosts+block), 0o644); err != nil {
		t.Fatal(err)
	}
	e.writeConfig(t, "")
	resp, err := e.d.Reload()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(resp.Hosts.Removed, ",") != "a.example.test" || strings.Join(resp.Hosts.Stale, ",") != "legacy.other.test" {
		t.Fatalf("hosts = %+v", resp.Hosts)
	}
	if !strings.Contains(e.hosts(t), "legacy.other.test") {
		t.Fatalf("entry outside the allowlist was removed:\n%s", e.hosts(t))
	}
}

func TestReloadPinsCertDir(t *testing.T) {
	e := newEnv(t, tunnelYAML("a", "a.example.test", 39001), ".example.test\n")
	other := filepath.Join(e.dir, "elsewhere")
	body := fmt.Sprintf("tls:\n  cert_dir: %s\ntunnels:\n%s", other, tunnelYAML("b", "b.example.test", 39002))
	if err := os.WriteFile(e.cfgPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.d.Reload(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(other); !os.IsNotExist(err) {
		t.Fatal("reload created the newly configured cert_dir")
	}
	if _, err := os.Stat(filepath.Join(e.dir, "certs", "b.example.test.pem")); err != nil {
		t.Fatalf("cert not issued in the startup cert dir: %v", err)
	}
}
