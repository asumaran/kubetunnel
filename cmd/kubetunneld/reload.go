package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"github.com/asumaran/kubetunnel/internal/allowlist"
	"github.com/asumaran/kubetunnel/internal/certs"
	"github.com/asumaran/kubetunnel/internal/config"
	"github.com/asumaran/kubetunnel/internal/control"
	"github.com/asumaran/kubetunnel/internal/hostsfile"
)

// Reload re-reads the config and applies it in a fixed order: certificates
// for new hostnames first, then tunnels and routes, then the hosts file
// (never for a hostname whose certificate failed), and last the removal of
// certificates no route uses anymore.
func (d *daemon) Reload() (control.ReloadResponse, error) {
	d.reloadMu.Lock()
	defer d.reloadMu.Unlock()

	cfg, err := config.Load(d.configPath)
	if err != nil {
		return control.ReloadResponse{}, err
	}
	resp := control.ReloadResponse{Status: "reloaded"}
	resp.Certs = d.syncCerts(cfg)

	d.mu.Lock()
	d.cfg = cfg
	d.mu.Unlock()
	d.sup.Reload(cfg)
	if err := d.prx.Update(cfg.Tunnels); err != nil {
		return resp, err
	}

	resp.Hosts = d.syncHosts(cfg, resp.Certs)
	d.dropStaleCerts(cfg)

	d.logger.Daemon("info", "", "reload", "config reloaded", map[string]any{
		"tunnels":       len(cfg.Tunnels),
		"hosts_added":   resp.Hosts.Added,
		"hosts_removed": resp.Hosts.Removed,
		"certs_issued":  resp.Certs.Issued,
		"certs_loaded":  resp.Certs.Loaded,
	})
	return resp, nil
}

// syncCerts issues (or loads from disk) the certificate of every config
// hostname that has none loaded yet. It always uses the cert dir the daemon
// started with.
func (d *daemon) syncCerts(cfg *config.Config) control.CertsResult {
	res := control.CertsResult{Issued: []string{}, Loaded: []string{}, Errors: []control.CertError{}}
	if cfg.TLS.CertDir != d.certDir {
		d.logger.Daemon("warn", "", "cert_dir_changed", "tls.cert_dir changed in the config; it applies after a daemon restart",
			map[string]any{"in_use": d.certDir, "configured": cfg.TLS.CertDir})
	}
	ownerRef := filepath.Dir(d.configPath)
	if err := certs.EnsureDir(d.certDir, ownerRef); err != nil {
		d.logger.Daemon("error", "", "cert_dir_error", err.Error(), nil)
	}
	for _, hostname := range cfg.HostnameList() {
		if d.loader.Has(hostname) {
			continue
		}
		c, issued, err := d.issueCert(d.certDir, ownerRef, hostname)
		if err != nil {
			d.logger.Daemon("error", hostname, "cert_error", err.Error(), nil)
			res.Errors = append(res.Errors, control.CertError{Hostname: hostname, Error: err.Error()})
			continue
		}
		d.loader.SetCert(hostname, c)
		if issued {
			res.Issued = append(res.Issued, hostname)
		} else {
			res.Loaded = append(res.Loaded, hostname)
		}
	}
	return res
}

// dropStaleCerts unloads the certificates of hostnames no longer configured.
// Files on disk are kept: re-adding the hostname reuses them.
func (d *daemon) dropStaleCerts(cfg *config.Config) {
	want := map[string]bool{}
	for _, h := range cfg.HostnameList() {
		want[h] = true
	}
	for _, h := range d.loader.Hostnames() {
		if !want[h] {
			d.loader.Remove(h)
		}
	}
}

// syncHosts reloads the allowlist and brings the managed block of the hosts
// file in line with the config. Without a valid allowlist it writes nothing
// and only reports the hostnames that are missing from the block. A write
// failure is reported in the result and logged, never returned.
func (d *daemon) syncHosts(cfg *config.Config, certsRes control.CertsResult) control.HostsResult {
	al := allowlist.Load(d.allowFile)
	d.mu.Lock()
	d.allow = al
	d.mu.Unlock()
	if !al.Valid && !os.IsNotExist(statErr(d.allowFile)) {
		d.logger.Daemon("error", "", "allowlist_ignored", al.Reason,
			map[string]any{"file": d.allowFile})
	}
	for _, line := range al.Invalid {
		d.logger.Daemon("warn", "", "allowlist_invalid_suffix", "skipping invalid suffix",
			map[string]any{"file": d.allowFile, "suffix": line})
	}

	res := control.HostsResult{
		File:    d.hostsFile,
		Managed: al.Valid,
		Added:   []string{},
		Removed: []string{},
		Skipped: []control.SkippedHost{},
		Stale:   []string{},
	}
	current, err := hostsfile.Block(d.hostsFile)
	if err != nil {
		res.Error = err.Error()
		d.logger.Daemon("error", "", "hosts_error", err.Error(), map[string]any{"file": d.hostsFile})
		return res
	}

	if !al.Valid {
		inBlock := map[string]bool{}
		for _, h := range current {
			inBlock[h] = true
		}
		for _, h := range cfg.HostnameList() {
			if !inBlock[h] {
				res.Skipped = append(res.Skipped, control.SkippedHost{
					Hostname: h,
					Reason:   fmt.Sprintf("no usable allowlist at %s (%s): the daemon does not edit %s", d.allowFile, al.Reason, d.hostsFile),
					Fix:      d.fixFor(h),
				})
			}
		}
		return res
	}

	noCert := map[string]bool{}
	for _, e := range certsRes.Errors {
		noCert[e.Hostname] = true
	}
	allowed := func(h string) bool { return al.Allows(h) && !noCert[h] }
	plan := hostsfile.Desired(cfg.HostnameList(), current, allowed)
	for _, h := range plan.Skipped {
		sk := control.SkippedHost{
			Hostname: h,
			Reason:   fmt.Sprintf("suffix not in the allowlist %s", d.allowFile),
			Fix:      d.fixFor(h),
		}
		if noCert[h] && al.Allows(h) {
			sk.Reason = "no certificate (see certs.errors)"
			sk.Fix = "tunnelctl cert-install && " + d.reloadCmd()
		}
		res.Skipped = append(res.Skipped, sk)
	}
	res.Stale = append(res.Stale, plan.Stale...)
	if len(plan.Added) == 0 && len(plan.Removed) == 0 {
		return res
	}
	if err := hostsfile.Install(d.hostsFile, plan.Block); err != nil {
		res.Error = err.Error()
		d.logger.Daemon("error", "", "hosts_error", err.Error(), map[string]any{"file": d.hostsFile})
		return res
	}
	res.Added = append(res.Added, plan.Added...)
	res.Removed = append(res.Removed, plan.Removed...)
	d.logger.Daemon("info", "", "hosts_updated", "hosts file updated", map[string]any{
		"file": d.hostsFile, "added": plan.Added, "removed": plan.Removed,
	})
	if d.flushDNS != nil {
		d.flushDNS()
	}
	return res
}

// fixFor is the exact command that lets the daemon map hostname.
func (d *daemon) fixFor(hostname string) string {
	suffix := allowlist.SuggestSuffix(hostname)
	if suffix == "" {
		if d.hostsFile != hostsfile.DefaultPath {
			return fmt.Sprintf("add %q to the %s block by hand, or allow a suffix", hostname, d.hostsFile)
		}
		return "sudo tunnelctl --config " + d.configPath + " install"
	}
	cmd := "sudo tunnelctl allow-suffix " + suffix
	if d.allowFile != allowlist.DefaultPath {
		cmd += " --file " + d.allowFile
	}
	return cmd + " && " + d.reloadCmd()
}

// reloadCmd is `tunnelctl reload` aimed at this daemon's socket.
func (d *daemon) reloadCmd() string {
	if d.socket == "" || d.socket == defaultSocket {
		return "tunnelctl reload"
	}
	return "tunnelctl --socket " + d.socket + " reload"
}

const defaultSocket = "/var/run/kubetunnel.sock"

// Info returns the daemon's effective paths and the allowlist as it is on
// disk right now (judged with the daemon's own euid).
func (d *daemon) Info() control.InfoResponse {
	d.mu.RLock()
	cfg := d.cfg
	d.mu.RUnlock()
	// Read the allowlist now, not as of the last reload: `tunnelctl open`
	// checks it right after `sudo tunnelctl allow-suffix` and reloads only
	// when the host is allowed.
	al := allowlist.Load(d.allowFile)
	info := control.InfoResponse{
		ConfigPath: d.configPath,
		HostsFile:  d.hostsFile,
		AllowFile:  d.allowFile,
		Allowlist:  control.AllowlistInfo{Suffixes: []string{}},
	}
	info.ListenAddr = d.listenAddr
	info.Socket = d.socket
	if cfg != nil {
		info.TunnelsDir = cfg.TunnelsDir()
	}
	if al != nil {
		info.Allowlist.Valid = al.Valid
		info.Allowlist.Reason = al.Reason
		info.Allowlist.Invalid = al.Invalid
		if al.Suffixes != nil {
			info.Allowlist.Suffixes = al.Suffixes
		}
	}
	return info
}

func statErr(path string) error {
	_, err := os.Lstat(path)
	return err
}

// flushDNSCache makes macOS drop cached lookups after a hosts file change.
// Best effort: only on darwin and as root.
func flushDNSCache() {
	if runtime.GOOS != "darwin" || os.Geteuid() != 0 {
		return
	}
	for _, args := range [][]string{{"dscacheutil", "-flushcache"}, {"killall", "-HUP", "mDNSResponder"}} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = exec.CommandContext(ctx, args[0], args[1:]...).Run()
		cancel()
	}
}
