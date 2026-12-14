package allowlist

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeFile(t *testing.T, body string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "allowed-suffixes")
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadPermissions(t *testing.T) {
	me := os.Geteuid()
	cases := []struct {
		name       string
		mode       os.FileMode
		euid       int
		symlink    bool
		missing    bool
		wantValid  bool
		wantReason string
	}{
		{name: "owned by euid, 0644", mode: 0o644, euid: me, wantValid: true},
		{name: "owned by euid, 0600", mode: 0o600, euid: me, wantValid: true},
		{name: "group writable", mode: 0o664, euid: me, wantReason: "writable by group or others"},
		{name: "world writable", mode: 0o646, euid: me, wantReason: "writable by group or others"},
		{name: "owned by someone else", mode: 0o644, euid: me + 1, wantReason: "must be owned by root"},
		{name: "symlink", mode: 0o644, euid: me, symlink: true},
		{name: "missing", missing: true, euid: me, wantReason: "does not exist"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var p string
			switch {
			case c.missing:
				p = filepath.Join(t.TempDir(), "nope")
			default:
				p = writeFile(t, ".example.test\n", c.mode)
			}
			if c.symlink {
				link := filepath.Join(t.TempDir(), "link")
				if err := os.Symlink(p, link); err != nil {
					t.Fatal(err)
				}
				p = link
			}
			l := LoadAs(p, c.euid)
			if l.Valid != c.wantValid {
				t.Fatalf("Valid = %v (reason %q), want %v", l.Valid, l.Reason, c.wantValid)
			}
			if c.wantReason != "" && !strings.Contains(l.Reason, c.wantReason) {
				t.Fatalf("reason %q, want it to contain %q", l.Reason, c.wantReason)
			}
			if !l.Valid && l.Allows("a.example.test") {
				t.Fatal("an invalid list must allow nothing")
			}
		})
	}
}

func TestParseSuffixes(t *testing.T) {
	data := []byte(`
# comment
.Example.TEST
.example.test   # duplicate, inline comment
.com
example.org
.a..b.com
.b.example.com.
.bad_label.com
`)
	got, invalid := Parse(data)
	want := []string{".example.test", ".b.example.com"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("suffixes = %v, want %v", got, want)
	}
	wantInvalid := []string{".com", "example.org", ".a..b.com", ".bad_label.com"}
	if !reflect.DeepEqual(invalid, wantInvalid) {
		t.Fatalf("invalid = %v, want %v", invalid, wantInvalid)
	}
}

func TestAllows(t *testing.T) {
	l := &List{Valid: true, Suffixes: []string{".example.test", ".svc.example.com"}}
	cases := map[string]bool{
		"a.example.test":            true,
		"A.EXAMPLE.TEST":            true,
		"a.example.test.":           true,
		"deep.a.example.test":       true,
		"example.test":              false, // the suffix itself
		"aexample.test":             false, // not a label boundary
		"a.example.test.evil.com":   false,
		"x.svc.example.com":         true,
		"x.example.com":             false,
		"a b.example.test":          false,
		"a.example.test\n127.0.0.1": false,
	}
	for h, want := range cases {
		if got := l.Allows(h); got != want {
			t.Errorf("Allows(%q) = %v, want %v", h, got, want)
		}
	}
}

func TestSuggestSuffix(t *testing.T) {
	cases := map[string]string{
		"a.example.test":  ".example.test",
		"a.b.example.com": ".b.example.com",
		"example.com":     "",
		"localhost":       "",
		"A.Example.Test.": ".example.test",
	}
	for h, want := range cases {
		if got := SuggestSuffix(h); got != want {
			t.Errorf("SuggestSuffix(%q) = %q, want %q", h, got, want)
		}
	}
}

func TestWriteAndReload(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "allowed-suffixes")
	if err := Write(p, []string{".z.example.com", ".example.test"}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o644 {
		t.Fatalf("mode %v, want 0644", fi.Mode().Perm())
	}
	l := Load(p)
	if !l.Valid {
		t.Fatalf("reload invalid: %s", l.Reason)
	}
	if !reflect.DeepEqual(l.Suffixes, []string{".example.test", ".z.example.com"}) {
		t.Fatalf("suffixes %v", l.Suffixes)
	}
	got, err := ReadForEdit(p)
	if err != nil || len(got) != 2 {
		t.Fatalf("ReadForEdit = %v, %v", got, err)
	}
	if got, err := ReadForEdit(filepath.Join(t.TempDir(), "none")); err != nil || got != nil {
		t.Fatalf("missing file: %v, %v", got, err)
	}
}
