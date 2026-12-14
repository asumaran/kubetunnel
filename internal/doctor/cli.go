package doctor

import (
	"strings"

	"github.com/asumaran/kubetunnel/internal/allowlist"
)

// DefaultSocket is the installed daemon's control socket.
const DefaultSocket = "/var/run/kubetunnel.sock"

// CLI builds the tunnelctl commands suggested in `next`, aimed at the
// daemon the caller talks to (an alternate socket is passed along).
type CLI struct {
	Socket string
}

func (c CLI) cmd(args ...string) string {
	parts := []string{"tunnelctl"}
	if c.Socket != "" && c.Socket != DefaultSocket {
		parts = append(parts, "--socket", c.Socket)
	}
	return join(append(parts, args...))
}

// join builds a shell command line, single-quoting every argument that is
// not made only of safe characters (URLs with & or ?, paths with spaces).
func join(args []string) string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = Quote(a)
	}
	return strings.Join(out, " ")
}

// Quote returns s as one shell word.
func Quote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./:=@,+%") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Open is `tunnelctl open <url>` plus any extra flags to repeat.
func (c CLI) Open(rawURL string, flags ...string) string {
	return c.cmd(append([]string{"open", rawURL}, flags...)...)
}
func (c CLI) Close(host string) string { return c.cmd("close", host) }
func (c CLI) Reload() string           { return c.cmd("reload") }
func (c CLI) Resume() string           { return c.cmd("resume") }
func (c CLI) Status() string           { return c.cmd("status", "--json") }
func (c CLI) Doctor(rawURL string) string {
	return c.cmd("doctor", rawURL, "--json")
}
func (c CLI) Logs(tunnel string) string {
	return c.cmd("logs", "--tail", "50", "--filter", "tunnel:"+tunnel)
}

// AllowSuffix is the one sudo step that lets the daemon map host.
func (c CLI) AllowSuffix(host, allowFile string) string {
	s := allowlist.SuggestSuffix(host)
	if s == "" {
		return ""
	}
	args := []string{"sudo", "tunnelctl", "allow-suffix", s}
	if allowFile != "" && allowFile != allowlist.DefaultPath {
		args = append(args, "--file", allowFile)
	}
	return join(args)
}

// Kickstart starts the installed daemon again; nothing is suggested for an
// alternate daemon, whose owner knows how it was started.
func (c CLI) Kickstart() []string {
	if c.Socket != "" && c.Socket != DefaultSocket {
		return nil
	}
	return []string{"sudo launchctl kickstart system/dev.kubetunnel"}
}

// FlushDNS drops the macOS resolver cache.
func (c CLI) FlushDNS() []string {
	return []string{"sudo dscacheutil -flushcache", "sudo killall -HUP mDNSResponder"}
}
