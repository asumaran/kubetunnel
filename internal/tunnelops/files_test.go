package tunnelops

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/asumaran/kubetunnel/internal/config"
)

func TestSlugAndGroup(t *testing.T) {
	for in, want := range map[string]string{
		"a.example.test": "a-example-test",
		"/api/v2/":       "api-v2",
		"/":              "",
		"A_B..c":         "a-b-c",
	} {
		if got := Slug(in); got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
	}
	for _, ok := range []string{"pr-123", "a-example-test", "x.y_z"} {
		if err := ValidGroup(ok); err != nil {
			t.Errorf("ValidGroup(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{"", "../x", "a/b", "x.yaml", "-x", "UPPER", "a..b"} {
		if ValidGroup(bad) == nil {
			t.Errorf("ValidGroup(%q) accepted", bad)
		}
	}
}

func TestGroupFileRoundTrip(t *testing.T) {
	dir := t.TempDir()
	p := groupPath(dir, "g")
	in := []config.Tunnel{{Name: "a", Hostname: "a.example.test", KubeContext: "c", Namespace: "n",
		Target: "svc/a", RemotePort: 80, LocalPort: 41000, PathPrefix: "/api", StripPrefix: "/api"}}
	data, err := encodeGroup(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(p, data); err != nil {
		t.Fatal(err)
	}
	out, raw, err := readGroup(p)
	if err != nil || !reflect.DeepEqual(out, in) || string(raw) != string(data) {
		t.Fatalf("round trip: %+v %v", out, err)
	}
	// The config loader accepts what open writes.
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("tunnels: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	td := filepath.Join(dir, config.TunnelsDirName)
	if err := os.MkdirAll(td, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(filepath.Join(td, "g.yaml"), data); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(filepath.Join(dir, "config.yaml"))
	if err != nil || len(cfg.Tunnels) != 1 || cfg.Tunnels[0].StripPrefix != "/api" {
		t.Fatalf("config load: %+v %v", cfg, err)
	}
	// No temp files left behind.
	entries, _ := os.ReadDir(td)
	if len(entries) != 1 {
		t.Fatalf("tunnels.d = %v", entries)
	}
	// restore(nil) deletes, restore(bytes) rewrites.
	if err := restore(p, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("restore(nil) kept the file")
	}
}

func TestLockDirSerializes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tunnels.d")
	unlock, err := lockDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan time.Time, 1)
	go func() {
		u2, err := lockDir(dir)
		if err != nil {
			t.Error(err)
			got <- time.Time{}
			return
		}
		got <- time.Now()
		u2()
	}()
	time.Sleep(300 * time.Millisecond)
	released := time.Now()
	unlock()
	unlock() // idempotent
	if at := <-got; at.Before(released) {
		t.Fatal("second lock acquired while the first was held")
	}
}

func TestDefaultGroupFitsValidGroup(t *testing.T) {
	short := "a.example.test"
	if DefaultGroup(short) != "a-example-test" {
		t.Fatal(DefaultGroup(short))
	}
	long := "feature-some-really-long-branch-name-for-testing.shop.private.branches.k8s.example.test"
	g := DefaultGroup(long)
	if err := ValidGroup(g); err != nil || len(g) > 63 || DefaultGroup(long) != g {
		t.Fatalf("DefaultGroup(long) = %q (%d): %v", g, len(g), err)
	}
	if g == DefaultGroup(long+"x") {
		t.Fatal("different hosts share a shortened group")
	}
}
