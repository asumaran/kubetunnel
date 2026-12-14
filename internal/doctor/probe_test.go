package doctor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHTTPProbeAgainstFront(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "https://elsewhere.example.test/", http.StatusFound)
			return
		}
		w.Header().Set("Server", "test-front")
		w.Header().Set("Via", "1.1 test")
		w.Write([]byte("hello " + r.Host + strings.Repeat("x", 500)))
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "https://")

	p := HTTPProbe(context.Background(), "https://a.example.test/", addr)
	if p.Error != "" || p.Status != 200 || p.RemoteIP != "127.0.0.1" || p.Server != "test-front" || p.Via != "1.1 test" {
		t.Fatalf("probe = %+v", p)
	}
	if !strings.HasPrefix(p.BodyPrefix, "hello a.example.test") || len(p.BodyPrefix) != bodyPrefixSize || p.Size != int64(len("hello a.example.test")+500) {
		t.Fatalf("body prefix %q size %d", p.BodyPrefix, p.Size)
	}
	if p.TLSVerified || p.TLSError == "" {
		t.Fatalf("self-signed cert reported verified: %+v", p)
	}

	p = HTTPProbe(context.Background(), "https://a.example.test/redirect", addr)
	if p.Status != http.StatusFound || p.Location != "https://elsewhere.example.test/" {
		t.Fatalf("redirect was followed or lost: %+v", p)
	}

	p = HTTPProbe(context.Background(), "https://a.example.test/", "127.0.0.1:1")
	if p.Error == "" || p.Status != 0 {
		t.Fatalf("closed port probe = %+v", p)
	}
}
