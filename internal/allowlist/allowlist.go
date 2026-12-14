// Package allowlist reads the root-owned list of hostname suffixes the daemon
// may write to the hosts file on its own (on reload, without sudo).
//
// The file holds one suffix per line, "#" starts a comment. A suffix starts
// with "." and has at least two labels (".example.com", never ".com"). The
// file is trusted only when it is owned by root or by the daemon's own euid
// and is not writable by group or others: the config and the control socket
// are user-writable, so the allowlist is what keeps any local process from
// pointing arbitrary domains at 127.0.0.1.
package allowlist

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/asumaran/kubetunnel/internal/dnsname"
)

// DefaultPath is where `sudo tunnelctl allow-suffix` writes the list.
const DefaultPath = "/etc/kubetunnel/allowed-suffixes"

// maxSize bounds the allowlist file; a larger one is ignored, never read in
// part.
const maxSize = 1 << 20

// List is the result of loading the allowlist file. A List that is not Valid
// allows nothing, and the daemon then leaves the hosts file alone.
type List struct {
	Path     string   `json:"path"`
	Valid    bool     `json:"valid"`
	Suffixes []string `json:"suffixes"`
	// Reason says why the file was ignored (Valid false).
	Reason string `json:"reason,omitempty"`
	// Invalid lists lines that were skipped because they are not a valid
	// suffix; the rest of the file still applies.
	Invalid []string `json:"invalid,omitempty"`
}

// Load reads the allowlist at path, trusting files owned by root or by the
// current euid.
func Load(path string) *List {
	return LoadAs(path, os.Geteuid())
}

// LoadAs is Load with the trusted non-root owner injected (tests use it to
// exercise the ownership check without running as root).
func LoadAs(path string, euid int) *List {
	l := &List{Path: path}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if os.IsNotExist(err) {
			l.Reason = "file does not exist"
		} else {
			l.Reason = err.Error()
		}
		return l
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		l.Reason = err.Error()
		return l
	}
	if !fi.Mode().IsRegular() {
		l.Reason = "not a regular file"
		return l
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		l.Reason = "cannot read file owner"
		return l
	}
	if int(st.Uid) != 0 && int(st.Uid) != euid {
		l.Reason = fmt.Sprintf("owned by uid %d, must be owned by root", st.Uid)
		return l
	}
	if fi.Mode().Perm()&0o022 != 0 {
		l.Reason = fmt.Sprintf("mode %v is writable by group or others", fi.Mode().Perm())
		return l
	}
	if fi.Size() > maxSize {
		l.Reason = fmt.Sprintf("larger than %d bytes", maxSize)
		return l
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		l.Reason = err.Error()
		return l
	}
	if len(data) > maxSize {
		l.Reason = fmt.Sprintf("larger than %d bytes", maxSize)
		return l
	}
	l.Suffixes, l.Invalid = Parse(data)
	l.Valid = true
	return l
}

// Parse returns the valid, normalized, de-duplicated suffixes in data, in
// file order, plus the lines it skipped.
func Parse(data []byte) (suffixes, invalid []string) {
	seen := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 4096), maxSize+1)
	for sc.Scan() {
		line := sc.Text()
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		s, err := NormalizeSuffix(line)
		if err != nil {
			invalid = append(invalid, line)
			continue
		}
		if !seen[s] {
			seen[s] = true
			suffixes = append(suffixes, s)
		}
	}
	return suffixes, invalid
}

// NormalizeSuffix lowercases s and checks it is a valid suffix: a leading
// dot followed by a hostname of at least two labels.
func NormalizeSuffix(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimSuffix(s, ".")
	if !strings.HasPrefix(s, ".") {
		return "", fmt.Errorf("suffix %q must start with \".\" (e.g. .example.com)", s)
	}
	rest := s[1:]
	if err := dnsname.Validate(rest); err != nil {
		return "", fmt.Errorf("suffix %q: %w", s, err)
	}
	if !strings.Contains(rest, ".") {
		return "", fmt.Errorf("suffix %q is too broad: it needs at least two labels (e.g. .example.com)", s)
	}
	return s, nil
}

// Allows reports whether hostname ends with one of the suffixes on a label
// boundary, case-insensitively. An invalid list allows nothing. The suffix
// itself (without a leading label) is not allowed.
func (l *List) Allows(hostname string) bool {
	if l == nil || !l.Valid {
		return false
	}
	h := dnsname.Normalize(hostname)
	if dnsname.Validate(h) != nil {
		return false
	}
	for _, s := range l.Suffixes {
		if len(h) > len(s) && strings.HasSuffix(h, s) {
			return true
		}
	}
	return false
}

// SuggestSuffix returns the suffix that would allow hostname: the hostname
// minus its first label (a.b.example.com -> .b.example.com). It returns ""
// when that would be too broad (a single label).
func SuggestSuffix(hostname string) string {
	h := dnsname.Normalize(hostname)
	i := strings.IndexByte(h, '.')
	if i < 0 {
		return ""
	}
	s, err := NormalizeSuffix(h[i:])
	if err != nil {
		return ""
	}
	return s
}

// ReadForEdit returns the suffixes currently in the file at path, without
// the ownership checks (the caller is about to replace the file). A missing
// file is an empty list.
func ReadForEdit(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	s, _ := Parse(data)
	return s, nil
}

// Write replaces the file at path with suffixes (sorted), creating its
// directory with mode 0755. The file is written atomically with mode 0644.
func Write(path string, suffixes []string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	sorted := append([]string(nil), suffixes...)
	sort.Strings(sorted)
	var b bytes.Buffer
	b.WriteString("# kubetunnel: hostname suffixes the daemon may map to 127.0.0.1 on reload.\n")
	b.WriteString("# Managed by `sudo tunnelctl allow-suffix`. One suffix per line.\n")
	for _, s := range sorted {
		b.WriteString(s)
		b.WriteByte('\n')
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(b.Bytes()); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
