package hostsfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sampleHosts = `##
# Host Database
#
127.0.0.1	localhost
255.255.255.255	broadcasthost
::1             localhost
`

func newTempHosts(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "hosts")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestInstallAppendsBlock(t *testing.T) {
	p := newTempHosts(t, sampleHosts)
	if err := Install(p, []string{"foo.test", "bar.test"}); err != nil {
		t.Fatal(err)
	}
	out := read(t, p)
	if !strings.Contains(out, "127.0.0.1\tfoo.test") {
		t.Errorf("missing foo.test in:\n%s", out)
	}
	if !strings.Contains(out, "127.0.0.1\tbar.test") {
		t.Errorf("missing bar.test in:\n%s", out)
	}
	if !strings.Contains(out, "127.0.0.1\tlocalhost") {
		t.Errorf("pre-existing localhost clobbered")
	}
	backup := p + ".kubetunnel.bak"
	if _, err := os.Stat(backup); err != nil {
		t.Errorf("expected backup to exist: %v", err)
	}
}

func TestInstallIsIdempotent(t *testing.T) {
	p := newTempHosts(t, sampleHosts)
	if err := Install(p, []string{"foo.test"}); err != nil {
		t.Fatal(err)
	}
	first := read(t, p)
	if err := Install(p, []string{"foo.test"}); err != nil {
		t.Fatal(err)
	}
	second := read(t, p)
	if first != second {
		t.Errorf("not idempotent:\nfirst:\n%s\nsecond:\n%s", first, second)
	}
}

func TestInstallReplacesBlock(t *testing.T) {
	p := newTempHosts(t, sampleHosts)
	if err := Install(p, []string{"foo.test"}); err != nil {
		t.Fatal(err)
	}
	if err := Install(p, []string{"bar.test", "baz.test"}); err != nil {
		t.Fatal(err)
	}
	out := read(t, p)
	if strings.Contains(out, "foo.test") {
		t.Error("foo.test should be gone")
	}
	if !strings.Contains(out, "bar.test") || !strings.Contains(out, "baz.test") {
		t.Errorf("missing new entries:\n%s", out)
	}
	// Only one begin marker.
	if strings.Count(out, BeginMarker) != 1 {
		t.Errorf("expected 1 BEGIN marker, got %d", strings.Count(out, BeginMarker))
	}
}

func TestUninstallRemovesBlockOnly(t *testing.T) {
	p := newTempHosts(t, sampleHosts)
	if err := Install(p, []string{"foo.test"}); err != nil {
		t.Fatal(err)
	}
	if err := Uninstall(p); err != nil {
		t.Fatal(err)
	}
	out := read(t, p)
	if strings.Contains(out, BeginMarker) || strings.Contains(out, "foo.test") {
		t.Errorf("block not removed:\n%s", out)
	}
	if !strings.Contains(out, "127.0.0.1\tlocalhost") {
		t.Errorf("original content lost:\n%s", out)
	}
}

func TestUninstallNoOp(t *testing.T) {
	p := newTempHosts(t, sampleHosts)
	if err := Uninstall(p); err != nil {
		t.Fatal(err)
	}
	if read(t, p) != sampleHosts {
		t.Error("file modified unexpectedly")
	}
}

func TestContains(t *testing.T) {
	p := newTempHosts(t, sampleHosts)
	ok, _ := Contains(p)
	if ok {
		t.Error("should not contain block initially")
	}
	_ = Install(p, []string{"foo.test"})
	ok, _ = Contains(p)
	if !ok {
		t.Error("should contain block after install")
	}
}

func TestInstallRejectsInvalidHostname(t *testing.T) {
	p := newTempHosts(t, sampleHosts)
	for _, h := range []string{"a b.test", "a.test\n1.2.3.4 evil.com", "a/b.test", ""} {
		if err := Install(p, []string{"ok.test", h}); err == nil {
			t.Fatalf("Install accepted %q", h)
		}
	}
	if read(t, p) != sampleHosts {
		t.Fatal("hosts file changed after a rejected Install")
	}
}

func TestBlockReadsManagedHostnames(t *testing.T) {
	p := newTempHosts(t, sampleHosts+"127.0.0.1 outside.test\n")
	got, err := Block(p)
	if err != nil || len(got) != 0 {
		t.Fatalf("no block: got %v, %v", got, err)
	}
	if err := Install(p, []string{"foo.test", "Bar.Test"}); err != nil {
		t.Fatal(err)
	}
	got, err = Block(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "foo.test,bar.test" {
		t.Fatalf("got %v", got)
	}
	if _, err := Block(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("expected error for a missing file")
	}
}

func TestDesired(t *testing.T) {
	allowed := func(h string) bool { return strings.HasSuffix(h, ".example.test") }
	cases := []struct {
		name                                  string
		config, current                       []string
		block, added, removed, skipped, stale string
	}{
		{
			name:   "allowed hostname is added",
			config: []string{"a.example.test"},
			block:  "a.example.test", added: "a.example.test",
		},
		{
			name:   "outside the allowlist is skipped",
			config: []string{"a.example.test", "b.other.test"},
			block:  "a.example.test", added: "a.example.test", skipped: "b.other.test",
		},
		{
			name:    "inherited hostname outside the allowlist is kept",
			config:  []string{"legacy.other.test", "a.example.test"},
			current: []string{"legacy.other.test"},
			block:   "legacy.other.test,a.example.test", added: "a.example.test",
		},
		{
			name:    "allowed hostname gone from config is removed, others are kept as stale",
			config:  []string{"a.example.test"},
			current: []string{"a.example.test", "gone.example.test", "gone.other.test"},
			block:   "a.example.test,gone.other.test", removed: "gone.example.test", stale: "gone.other.test",
		},
		{
			name:    "no change",
			config:  []string{"a.example.test", "A.example.test"},
			current: []string{"a.example.test"},
			block:   "a.example.test",
		},
		{
			name:    "empty config empties the block",
			current: []string{"a.example.test"},
			removed: "a.example.test",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := Desired(c.config, c.current, allowed)
			check := func(what string, got []string, want string) {
				if strings.Join(got, ",") != want {
					t.Errorf("%s = %v, want %q", what, got, want)
				}
			}
			check("block", p.Block, c.block)
			check("added", p.Added, c.added)
			check("removed", p.Removed, c.removed)
			check("skipped", p.Skipped, c.skipped)
			check("stale", p.Stale, c.stale)
		})
	}
}

func TestInstallRefusesPartialRead(t *testing.T) {
	long := strings.Repeat("x", 2*1024*1024)
	body := sampleHosts + BeginMarker + "\n127.0.0.1\told.test\n" + EndMarker + "\n# " + long + "\n127.0.0.1\tkeep.test\n"
	p := newTempHosts(t, body)
	if err := Install(p, []string{"new.test"}); err == nil {
		t.Fatal("Install rewrote a file it could not read completely")
	}
	if read(t, p) != body {
		t.Fatal("hosts file changed after a failed read")
	}
	if _, err := Block(p); err == nil {
		t.Fatal("Block ignored a read error")
	}
}
