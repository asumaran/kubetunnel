package tunnelops

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/asumaran/kubetunnel/internal/config"
	"gopkg.in/yaml.v3"
)

// groupFile is the shape of a tunnels.d file.
type groupFile struct {
	Tunnels []config.Tunnel `yaml:"tunnels"`
}

const fileHeader = "# Written by `tunnelctl open`; `tunnelctl close` edits or removes it.\n"

var groupRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// ValidGroup checks a --group name: it becomes <name>.yaml in tunnels.d.
func ValidGroup(g string) error {
	if !groupRe.MatchString(g) || strings.HasSuffix(g, ".yaml") || strings.Contains(g, "..") {
		return fmt.Errorf("invalid group %q: use lower case letters, digits, '.', '_' and '-' (e.g. pr-123)", g)
	}
	return nil
}

// Slug turns a hostname or path into a name fragment: a.example.test ->
// a-example-test, /api/v2 -> api-v2.
func Slug(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
			dash = false
			continue
		}
		if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.TrimRight(b.String(), "-")
}

// DefaultGroup is the group open uses when none is given: the hostname with
// dashes, shortened with a hash suffix when it would not pass ValidGroup.
func DefaultGroup(host string) string {
	g := Slug(host)
	if len(g) <= 63 {
		return g
	}
	sum := sha256.Sum256([]byte(host))
	return strings.TrimRight(g[:54], "-") + "-" + hex.EncodeToString(sum[:])[:8]
}

func groupPath(dir, group string) string { return filepath.Join(dir, group+".yaml") }

// readGroup returns the tunnels in a tunnels.d file and its raw bytes (nil
// when the file does not exist).
func readGroup(path string) ([]config.Tunnel, []byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	var g groupFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&g); err != nil {
		return nil, nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return g.Tunnels, data, nil
}

func encodeGroup(tunnels []config.Tunnel) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(fileHeader)
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(groupFile{Tunnels: tunnels}); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// writeAtomic replaces path through a temp file in the same directory. The
// temp name does not end in .yaml, so a concurrent config load ignores it.
func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(0o644); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// restore puts a file back as it was before an edit: prev nil means it did
// not exist.
func restore(path string, prev []byte) error {
	if prev == nil {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	return writeAtomic(path, prev)
}

// lockTimeout bounds the wait for another open or close to finish.
const lockTimeout = 90 * time.Second

// lockDir takes an exclusive lock on <dir>/.lock, creating dir if needed.
// open and close hold it while they pick ports, write and reload.
func lockDir(dir string) (func(), error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create %s: %w", dir, err)
	}
	f, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(lockTimeout)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(deadline) {
			f.Close()
			return nil, fmt.Errorf("lock %s: %w (another tunnelctl open/close is running?)", dir, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			f.Close()
		})
	}, nil
}
