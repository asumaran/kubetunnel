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
	return strings.Join(append(parts, args...), " ")
}

func (c CLI) Open(rawURL string) string { return c.cmd("open", rawURL) }
func (c CLI) Close(host string) string  { return c.cmd("close", host) }
func (c CLI) Reload() string            { return c.cmd("reload") }
func (c CLI) Resume() string            { return c.cmd("resume") }
func (c CLI) Status() string            { return c.cmd("status", "--json") }
func (c CLI) Doctor(rawURL string) string {
	return c.cmd("doctor", rawURL, "--json")
}
func (c CLI) Logs(tunnel string) string {
	return c.cmd("logs", "--tail", "50", "--filter", "'tunnel:"+tunnel+"'")
}

// AllowSuffix is the one sudo step that lets the daemon map host.
func (c CLI) AllowSuffix(host, allowFile string) string {
	s := allowlist.SuggestSuffix(host)
	if s == "" {
		return ""
	}
	cmd := "sudo tunnelctl allow-suffix " + s
	if allowFile != "" && allowFile != allowlist.DefaultPath {
		cmd += " --file " + allowFile
	}
	return cmd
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
