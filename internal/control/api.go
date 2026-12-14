// Package control implements the HTTP API served over a Unix socket for
// communication between tunnelctl and the daemon.
package control

import (
	"github.com/asumaran/kubetunnel/internal/logging"
	"github.com/asumaran/kubetunnel/internal/supervisor"
)

// StatusResponse is what GET /status returns.
type StatusResponse struct {
	Tunnels []supervisor.Status `json:"tunnels"`
}

// LogResponse is what GET /logs returns.
type LogResponse struct {
	Entries []logging.Entry `json:"entries"`
}

// Event is what the /events SSE stream emits.
type Event struct {
	Type    string            `json:"type"`
	Tunnel  string            `json:"tunnel,omitempty"`
	Status  supervisor.Status `json:"status,omitempty"`
	Message string            `json:"message,omitempty"`
}

// Error is the JSON error format.
type Error struct {
	Error string `json:"error"`
}

// ReloadResponse is what POST /reload returns: what the reload did to the
// hosts file and the certificates.
type ReloadResponse struct {
	Status string      `json:"status"`
	Hosts  HostsResult `json:"hosts"`
	Certs  CertsResult `json:"certs"`
}

// HostsResult describes the reload's effect on the daemon's hosts file.
type HostsResult struct {
	// File is the hosts file the daemon manages (--hosts-file).
	File string `json:"file"`
	// Managed is false when the allowlist is missing or ignored: the daemon
	// then leaves the hosts file alone, as before the allowlist existed.
	Managed bool          `json:"managed"`
	Added   []string      `json:"added"`
	Removed []string      `json:"removed"`
	Skipped []SkippedHost `json:"skipped"`
	// Stale are entries no longer in the config that the daemon leaves in
	// place because they are outside the allowlist (`sudo tunnelctl install`
	// removes them).
	Stale []string `json:"stale"`
	// Error is set when writing the hosts file failed; the rest of the
	// reload still applied.
	Error string `json:"error,omitempty"`
}

// SkippedHost is a config hostname the daemon did not map, with why and the
// exact command that fixes it.
type SkippedHost struct {
	Hostname string `json:"hostname"`
	Reason   string `json:"reason"`
	Fix      string `json:"fix,omitempty"`
}

// CertsResult lists the certificates this reload started serving: Issued
// were generated with mkcert, Loaded already existed on disk. Errors are
// hostnames left without a certificate (and out of the hosts file).
type CertsResult struct {
	Issued []string    `json:"issued"`
	Loaded []string    `json:"loaded"`
	Errors []CertError `json:"errors"`
}

// CertError is a hostname whose certificate could not be issued or loaded.
type CertError struct {
	Hostname string `json:"hostname"`
	Error    string `json:"error"`
}

// InfoResponse is what GET /info returns: the daemon's effective paths and
// allowlist, so clients never assume them.
type InfoResponse struct {
	ConfigPath string        `json:"config_path"`
	TunnelsDir string        `json:"tunnels_dir"`
	HostsFile  string        `json:"hosts_file"`
	AllowFile  string        `json:"allow_file"`
	Allowlist  AllowlistInfo `json:"allowlist"`
	ListenAddr string        `json:"listen_addr"`
	Socket     string        `json:"socket"`
}

// AllowlistInfo is the state of the suffix allowlist file, read when /info
// is served.
type AllowlistInfo struct {
	Valid    bool     `json:"valid"`
	Suffixes []string `json:"suffixes"`
	Reason   string   `json:"reason,omitempty"`
	Invalid  []string `json:"invalid,omitempty"`
}
