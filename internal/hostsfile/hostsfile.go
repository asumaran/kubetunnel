// Package hostsfile manages a delimited block in /etc/hosts.
//
// Install and Uninstall are idempotent. They only touch lines between the
// BEGIN/END markers; anything outside is preserved byte-for-byte.
package hostsfile

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"strings"

	"github.com/asumaran/kubetunnel/internal/dnsname"
)

const (
	DefaultPath = "/etc/hosts"
	BeginMarker = "# BEGIN kubetunnel — managed block, do not edit"
	EndMarker   = "# END kubetunnel"
)

// Install ensures the given hostnames are mapped to 127.0.0.1 inside the
// managed block. If the block doesn't exist, it is appended. If it exists,
// it is rewritten in place.
func Install(path string, hostnames []string) error {
	if path == "" {
		path = DefaultPath
	}
	for _, h := range hostnames {
		if err := dnsname.Validate(h); err != nil {
			return err
		}
	}
	existing, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read hosts: %w", err)
	}
	backup := path + ".kubetunnel.bak"
	if _, err := os.Stat(backup); os.IsNotExist(err) {
		if err := os.WriteFile(backup, existing, 0o644); err != nil {
			return fmt.Errorf("write backup: %w", err)
		}
	}

	newBlock := buildBlock(hostnames)
	out, err := replaceOrAppendBlock(existing, newBlock)
	if err != nil {
		return err
	}
	if bytes.Equal(existing, out) {
		return nil
	}
	return atomicWrite(path, out, 0o644)
}

// Uninstall removes the managed block if present. Idempotent.
func Uninstall(path string) error {
	if path == "" {
		path = DefaultPath
	}
	existing, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read hosts: %w", err)
	}
	out, err := removeBlock(existing)
	if err != nil {
		return err
	}
	if bytes.Equal(existing, out) {
		return nil
	}
	return atomicWrite(path, out, 0o644)
}

// Contains returns true if the managed block is present.
func Contains(path string) (bool, error) {
	if path == "" {
		path = DefaultPath
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	return hasBlock(data), nil
}

// Block returns the hostnames currently mapped inside the managed block, in
// file order. A file without the block yields no hostnames.
func Block(path string) ([]string, error) {
	if path == "" {
		path = DefaultPath
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read hosts: %w", err)
	}
	var out []string
	seen := map[string]bool{}
	inBlock := false
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case line == BeginMarker:
			inBlock = true
			continue
		case line == EndMarker:
			inBlock = false
			continue
		}
		if !inBlock || line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		for _, h := range fields[1:] {
			if strings.HasPrefix(h, "#") {
				break
			}
			h = dnsname.Normalize(h)
			if !seen[h] {
				seen[h] = true
				out = append(out, h)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read hosts: %w", err)
	}
	return out, nil
}

// Plan is the managed block the daemon should write and how it differs from
// the current one.
type Plan struct {
	Block   []string // hostnames for the new block, in config order
	Added   []string // in Block, not in the current block
	Removed []string // in the current block, not in Block
	Skipped []string // in the config, not allowed and not already present
	// Stale are hostnames gone from the config but kept because they are
	// outside the allowlist: the daemon never touches an entry it could not
	// have added (`sudo tunnelctl install` removes them).
	Stale []string
}

// Desired computes the managed block for a reload: every config hostname the
// allowlist permits, plus those already in the block that are still in the
// config (a `sudo tunnelctl install` approved them). Allowed hostnames no
// longer in the config are dropped; others stay (Stale). A hostname outside
// the allowlist is never added nor removed.
func Desired(configHosts, current []string, allowed func(string) bool) Plan {
	inCurrent := map[string]bool{}
	for _, h := range current {
		inCurrent[dnsname.Normalize(h)] = true
	}
	var p Plan
	inBlock := map[string]bool{}
	for _, h := range configHosts {
		h = dnsname.Normalize(h)
		if inBlock[h] {
			continue
		}
		switch {
		case inCurrent[h]:
			p.Block = append(p.Block, h)
			inBlock[h] = true
		case allowed(h):
			p.Block = append(p.Block, h)
			p.Added = append(p.Added, h)
			inBlock[h] = true
		default:
			p.Skipped = append(p.Skipped, h)
		}
	}
	for _, h := range current {
		h = dnsname.Normalize(h)
		if inBlock[h] {
			continue
		}
		inBlock[h] = true // report each once
		if allowed(h) {
			p.Removed = append(p.Removed, h)
		} else {
			p.Block = append(p.Block, h)
			p.Stale = append(p.Stale, h)
		}
	}
	return p
}

func buildBlock(hostnames []string) []byte {
	var b bytes.Buffer
	b.WriteString(BeginMarker)
	b.WriteByte('\n')
	for _, h := range hostnames {
		fmt.Fprintf(&b, "127.0.0.1\t%s\n", h)
	}
	b.WriteString(EndMarker)
	b.WriteByte('\n')
	return b.Bytes()
}

func hasBlock(data []byte) bool {
	return bytes.Contains(data, []byte(BeginMarker)) && bytes.Contains(data, []byte(EndMarker))
}

// replaceOrAppendBlock fails rather than return a partial file when a line
// cannot be read (e.g. longer than 1 MiB): the result replaces the hosts file.
func replaceOrAppendBlock(data, block []byte) ([]byte, error) {
	if !hasBlock(data) {
		if len(data) > 0 && data[len(data)-1] != '\n' {
			data = append(data, '\n')
		}
		return append(data, block...), nil
	}
	var out bytes.Buffer
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	inBlock := false
	written := false
	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimSpace(line) == BeginMarker {
			inBlock = true
			out.Write(block)
			written = true
			continue
		}
		if inBlock {
			if strings.TrimSpace(line) == EndMarker {
				inBlock = false
			}
			continue
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read hosts: %w", err)
	}
	if !written {
		out.Write(block)
	}
	return out.Bytes(), nil
}

func removeBlock(data []byte) ([]byte, error) {
	if !hasBlock(data) {
		return data, nil
	}
	var out bytes.Buffer
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	inBlock := false
	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimSpace(line) == BeginMarker {
			inBlock = true
			continue
		}
		if inBlock {
			if strings.TrimSpace(line) == EndMarker {
				inBlock = false
			}
			continue
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read hosts: %w", err)
	}
	return bytes.TrimRight(out.Bytes(), "\n"), nil
}

func atomicWrite(path string, data []byte, mode os.FileMode) error {
	dir, base := dirAndBase(path)
	tmp, err := os.CreateTemp(dir, "."+base+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func dirAndBase(p string) (string, string) {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			return p[:i], p[i+1:]
		}
	}
	return ".", p
}
