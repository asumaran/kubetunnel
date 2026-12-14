package certs

import (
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
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// writeSelfSigned writes a self-signed cert+key for hostname into dir and
// returns their paths, so the Loader can be tested without mkcert.
func writeSelfSigned(t *testing.T, dir, hostname string) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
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
		t.Fatal(err)
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPath := filepath.Join(dir, hostname+".pem")
	keyPath := filepath.Join(dir, hostname+"-key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

func leafName(t *testing.T, c *tls.Certificate) string {
	t.Helper()
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	return leaf.DNSNames[0]
}

func TestLoaderServesBySNI(t *testing.T) {
	dir := t.TempDir()
	l := NewLoader()
	for _, h := range []string{"a.example.test", "b.example.test"} {
		c, k := writeSelfSigned(t, dir, h)
		if err := l.Set(h, c, k); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		sni, want string
		wantErr   bool
	}{
		{sni: "a.example.test", want: "a.example.test"},
		{sni: "B.Example.Test", want: "b.example.test"},
		{sni: "b.example.test.", want: "b.example.test"},
		{sni: "c.example.test", wantErr: true},
	}
	for _, c := range cases {
		got, err := l.GetCertificate(&tls.ClientHelloInfo{ServerName: c.sni})
		if c.wantErr {
			if err == nil {
				t.Errorf("SNI %q: expected an error, got a cert for %s", c.sni, leafName(t, got))
			}
			continue
		}
		if err != nil {
			t.Fatalf("SNI %q: %v", c.sni, err)
		}
		if n := leafName(t, got); n != c.want {
			t.Errorf("SNI %q: got cert for %s, want %s", c.sni, n, c.want)
		}
	}
	// No SNI: any cert.
	if _, err := l.GetCertificate(&tls.ClientHelloInfo{}); err != nil {
		t.Fatalf("empty SNI: %v", err)
	}
	l.Remove("A.example.test")
	if l.Has("a.example.test") {
		t.Fatal("Remove did not drop the cert")
	}
	if got := l.Hostnames(); len(got) != 1 || got[0] != "b.example.test" {
		t.Fatalf("Hostnames = %v", got)
	}
}

func TestLoaderConcurrent(t *testing.T) {
	dir := t.TempDir()
	l := NewLoader()
	c, k := writeSelfSigned(t, dir, "a.example.test")
	if err := l.Set("a.example.test", c, k); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, _ = l.GetCertificate(&tls.ClientHelloInfo{ServerName: "a.example.test"})
				_, _ = l.GetCertificate(&tls.ClientHelloInfo{})
				_ = l.Hostnames()
			}
		}()
	}
	for i := 0; i < 200; i++ {
		h := fmt.Sprintf("h%d.example.test", i%5)
		if i%2 == 0 {
			_ = l.Set(h, c, k)
		} else {
			l.Remove(h)
		}
	}
	close(stop)
	wg.Wait()
}

func TestEnsureCertRejectsInvalidHostname(t *testing.T) {
	dir := t.TempDir()
	for _, h := range []string{"../evil", "a b.test", "a.test\nx", "a/b.test"} {
		if _, _, err := EnsureCert(dir, h); err == nil {
			t.Errorf("EnsureCert accepted %q", h)
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("EnsureCert wrote files for invalid hostnames: %v", entries)
	}
}

func TestEnsureCertKeepsExisting(t *testing.T) {
	dir := t.TempDir()
	c, k := writeSelfSigned(t, dir, "a.example.test")
	gc, gk, err := EnsureCert(dir, "A.Example.Test")
	if err != nil {
		t.Fatal(err)
	}
	if gc != c || gk != k {
		t.Fatalf("got %s %s, want %s %s", gc, gk, c, k)
	}
}

func TestEnsureDirCreatesNested(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "x", "y", "certs")
	if err := EnsureDir(dir, filepath.Dir(dir)); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		t.Fatalf("dir not created: %v", err)
	}
}

func needMkcert(t *testing.T) {
	t.Helper()
	if err := Ensure(); err != nil {
		t.Skip("mkcert not installed")
	}
	// A throwaway CA: never touch the user's real mkcert CA.
	t.Setenv("CAROOT", t.TempDir())
}

func TestIssueReusesUsablePair(t *testing.T) {
	dir := t.TempDir()
	writeSelfSigned(t, dir, "a.example.test")
	c, issued, err := Issue(dir, dir, "A.example.test")
	if err != nil {
		t.Fatal(err)
	}
	if issued || leafName(t, c) != "a.example.test" {
		t.Fatalf("issued=%v name=%s", issued, leafName(t, c))
	}
}

func TestIssueRegeneratesWrongPairAndIgnoresSymlinks(t *testing.T) {
	needMkcert(t)
	dir := t.TempDir()
	// A pair for another hostname under this hostname's file names.
	c, k := writeSelfSigned(t, dir, "other.example.test")
	if err := os.Rename(c, filepath.Join(dir, "a.example.test.pem")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(k, filepath.Join(dir, "a.example.test-key.pem")); err != nil {
		t.Fatal(err)
	}
	// A symlink planted at the second hostname's cert path, pointing outside.
	outside := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(outside, []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "b.example.test.pem")); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"a.example.test", "b.example.test"} {
		got, issued, err := Issue(dir, dir, h)
		if err != nil {
			t.Fatalf("%s: %v", h, err)
		}
		if !issued || leafName(t, got) != h {
			t.Fatalf("%s: issued=%v name=%s", h, issued, leafName(t, got))
		}
	}
	if b, _ := os.ReadFile(outside); string(b) != "keep me" {
		t.Fatal("Issue wrote through a symlink")
	}
	if fi, err := os.Lstat(filepath.Join(dir, "b.example.test.pem")); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("symlink not replaced by a regular file: %v", err)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "b.example.test-key.pem")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("key mode %v", fi.Mode().Perm())
	}
}
