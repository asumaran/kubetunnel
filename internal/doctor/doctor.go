// Package doctor diagnoses whether a hostname reaches its service through
// kubetunnel. It gathers facts (resolution, hosts file, allowlist, tunnels,
// VPNs, two HTTPS probes) and closes with one verdict and the commands that
// come next. It knows nothing about any company's network: interpreting a
// probe that reached a public load balancer is left to whoever reads it.
package doctor

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/asumaran/kubetunnel/internal/allowlist"
	"github.com/asumaran/kubetunnel/internal/config"
	"github.com/asumaran/kubetunnel/internal/control"
	"github.com/asumaran/kubetunnel/internal/dnsname"
	"github.com/asumaran/kubetunnel/internal/hostsfile"
	"github.com/asumaran/kubetunnel/internal/supervisor"
)

// Verdicts, from the most to the least fundamental problem.
const (
	TunneledOK       = "tunneled_ok"
	TunnelNotReady   = "tunnel_not_ready"
	AuthRequired     = "auth_required"
	StaleHostsEntry  = "stale_hosts_entry"
	NotTunneled      = "not_tunneled"
	SuffixNotAllowed = "suffix_not_allowed"
	DaemonDown       = "daemon_down"
	TargetGone       = "target_gone"
)

// Daemon is the part of the control client doctor reads.
type Daemon interface {
	Info() (*control.InfoResponse, error)
	Status() (*control.StatusResponse, error)
}

// Deps are doctor's view of the world; tests replace every one.
type Deps struct {
	Daemon         Daemon
	LookupSystem   func(context.Context, string) ([]string, error)
	LookupPublic   func(context.Context, string) ([]string, error)
	PublicResolver string
	ReadFile       func(string) ([]byte, error)
	VPNs           func(context.Context) ([]VPN, error)
	Probe          func(ctx context.Context, rawURL, dialAddr string) Probe
	// LoadConfig reads the config at path (for its discovery: rules). Nil
	// skips that fact.
	LoadConfig func(path string) (*config.Config, error)
	// ConfigPath is used when the daemon is down and cannot say its own.
	ConfigPath string
	CLI        CLI
}

// Report is everything doctor found.
type Report struct {
	// loginCmd is notifications.on_auth_required_click from the config.
	loginCmd string

	Host string `json:"host"`
	URL  string `json:"url"`

	Daemon     DaemonFacts     `json:"daemon"`
	Resolution Resolution      `json:"resolution"`
	HostsEntry HostsEntry      `json:"hosts_entry"`
	Allowlist  AllowlistFacts  `json:"allowlist"`
	Discovery  *DiscoveryFacts `json:"discovery"`
	Tunnels    []TunnelFacts   `json:"tunnels"`
	VPNs       []VPN           `json:"vpns"`
	VPNError   string          `json:"vpn_error,omitempty"`
	// FrontProbe connects to the daemon's listen address with the host as
	// SNI and Host; SystemProbe resolves and connects as any program would.
	FrontProbe  *Probe `json:"front_probe"`
	SystemProbe *Probe `json:"system_probe"`

	Verdict string   `json:"verdict"`
	Reason  string   `json:"reason"`
	Next    []string `json:"next"`
}

type DaemonFacts struct {
	Reachable  bool   `json:"reachable"`
	Socket     string `json:"socket"`
	Error      string `json:"error,omitempty"`
	ConfigPath string `json:"config_path,omitempty"`
	TunnelsDir string `json:"tunnels_dir,omitempty"`
	HostsFile  string `json:"hosts_file,omitempty"`
	AllowFile  string `json:"allow_file,omitempty"`
	ListenAddr string `json:"listen_addr,omitempty"`
}

type Lookup struct {
	Resolver string   `json:"resolver,omitempty"`
	Addrs    []string `json:"addrs"`
	Error    string   `json:"error,omitempty"`
}

type Resolution struct {
	System Lookup `json:"system"`
	Public Lookup `json:"public"`
}

// HostsEntry is how the daemon's hosts file maps the host. State is
// "in_block" (inside the kubetunnel block), "outside_block" or "none";
// Addr is the address of the first line for the host, which is the one the
// system uses.
type HostsEntry struct {
	File    string      `json:"file"`
	State   string      `json:"state"`
	Addr    string      `json:"addr,omitempty"`
	Entries []HostsLine `json:"entries"`
	Error   string      `json:"error,omitempty"`
}

type HostsLine struct {
	Addr    string `json:"addr"`
	InBlock bool   `json:"in_block"`
	Line    int    `json:"line"`
}

type AllowlistFacts struct {
	File            string `json:"file"`
	Valid           bool   `json:"valid"`
	Reason          string `json:"reason,omitempty"`
	Allowed         bool   `json:"allowed"`
	MatchedSuffix   string `json:"matched_suffix,omitempty"`
	SuggestedSuffix string `json:"suggested_suffix,omitempty"`
	// Fix is the command that allows the host, when it is not allowed.
	Fix string `json:"fix,omitempty"`
}

type DiscoveryFacts struct {
	Suffix      string `json:"suffix"`
	KubeContext string `json:"kube_context"`
}

type TunnelFacts struct {
	Name        string `json:"name"`
	PathPrefix  string `json:"path_prefix,omitempty"`
	State       string `json:"state"`
	LastError   string `json:"last_error,omitempty"`
	HealthOK    bool   `json:"health_ok"`
	LocalPort   int    `json:"local_port"`
	KubeContext string `json:"kube_context,omitempty"`
	Namespace   string `json:"namespace,omitempty"`
	Target      string `json:"target,omitempty"`
	RemotePort  int    `json:"remote_port,omitempty"`
	Source      string `json:"source,omitempty"`
}

// ParseTarget accepts a URL or a bare hostname and returns the normalized
// host and the URL to probe (https, path kept, port dropped: the front
// listens on one address for every host).
func ParseTarget(arg string) (host, rawURL string, err error) {
	s := strings.TrimSpace(arg)
	if s == "" {
		return "", "", fmt.Errorf("give a URL or hostname")
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", "", fmt.Errorf("parse %q: %w", arg, err)
	}
	host = dnsname.Normalize(u.Hostname())
	if err := dnsname.Validate(host); err != nil {
		return "", "", err
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	if u.RawQuery != "" {
		path += "?" + u.RawQuery
	}
	return host, "https://" + host + path, nil
}

// Run diagnoses arg (a URL or hostname).
func Run(ctx context.Context, deps Deps, arg string) (*Report, error) {
	host, rawURL, err := ParseTarget(arg)
	if err != nil {
		return nil, err
	}
	r := &Report{Host: host, URL: rawURL, Tunnels: []TunnelFacts{}, VPNs: []VPN{}, Next: []string{}}
	r.Daemon.Socket = deps.CLI.Socket

	// Daemon: its own paths win over any default.
	hostsFile := hostsfile.DefaultPath
	allowFile := allowlist.DefaultPath
	configPath := deps.ConfigPath
	var info *control.InfoResponse
	var status *control.StatusResponse
	if deps.Daemon != nil {
		info, err = deps.Daemon.Info()
		if err == nil {
			status, err = deps.Daemon.Status()
		}
		if err != nil {
			r.Daemon.Error = err.Error()
		}
	}
	if info != nil && status != nil {
		r.Daemon.Reachable = true
		r.Daemon.ConfigPath = info.ConfigPath
		r.Daemon.TunnelsDir = info.TunnelsDir
		r.Daemon.HostsFile = info.HostsFile
		r.Daemon.AllowFile = info.AllowFile
		r.Daemon.ListenAddr = info.ListenAddr
		hostsFile, allowFile, configPath = info.HostsFile, info.AllowFile, info.ConfigPath
	}

	// Resolution.
	r.Resolution.System = lookup(ctx, deps.LookupSystem, host, "")
	r.Resolution.Public = lookup(ctx, deps.LookupPublic, host, deps.PublicResolver)

	// Hosts file.
	r.HostsEntry = ReadHostsEntry(deps.ReadFile, hostsFile, host)

	// Allowlist.
	r.Allowlist = allowFacts(info, allowFile, host, deps.CLI)

	// Discovery rule.
	if deps.LoadConfig != nil && configPath != "" {
		if cfg, err := deps.LoadConfig(configPath); err == nil {
			if cfg.ValidateDiscovery() == nil {
				if rule := cfg.DiscoveryFor(host); rule != nil {
					r.Discovery = &DiscoveryFacts{Suffix: rule.Suffix, KubeContext: rule.KubeContext}
				}
			}
			r.loginCmd = strings.TrimSpace(cfg.Notifications.OnAuthRequiredClick)
		}
	}

	// Tunnels.
	if status != nil {
		for _, t := range status.Tunnels {
			if dnsname.Normalize(t.Hostname) != host {
				continue
			}
			r.Tunnels = append(r.Tunnels, TunnelFacts{
				Name: t.Name, PathPrefix: t.PathPrefix, State: string(t.State), LastError: t.LastError,
				HealthOK: t.HealthOK, LocalPort: t.LocalPort, KubeContext: t.KubeContext,
				Namespace: t.Namespace, Target: t.Target, RemotePort: t.RemotePort, Source: t.Source,
			})
		}
	}

	// VPNs.
	if deps.VPNs != nil {
		vpns, err := deps.VPNs(ctx)
		if vpns != nil {
			r.VPNs = vpns
		}
		if err != nil {
			r.VPNError = err.Error()
		}
	}

	// Probes.
	if deps.Probe != nil {
		if r.Daemon.Reachable && len(r.Tunnels) > 0 {
			fp := deps.Probe(ctx, rawURL, dialable(r.Daemon.ListenAddr))
			r.FrontProbe = &fp
		}
		sp := deps.Probe(ctx, rawURL, "")
		r.SystemProbe = &sp
	}

	decide(r, deps.CLI)
	return r, nil
}

func lookup(ctx context.Context, fn func(context.Context, string) ([]string, error), host, resolver string) Lookup {
	l := Lookup{Resolver: resolver, Addrs: []string{}}
	if fn == nil {
		l.Error = "not checked"
		return l
	}
	addrs, err := fn(ctx, host)
	if err != nil {
		l.Error = err.Error()
	}
	if addrs != nil {
		sort.Strings(addrs)
		l.Addrs = addrs
	}
	return l
}

// dialable turns a listen address into one a client can dial.
func dialable(listen string) string {
	h, p, err := net.SplitHostPort(listen)
	if err != nil {
		return listen
	}
	if h == "" || h == "0.0.0.0" || h == "::" {
		h = "127.0.0.1"
	}
	return net.JoinHostPort(h, p)
}

// ReadHostsEntry reports how file maps host.
func ReadHostsEntry(read func(string) ([]byte, error), file, host string) HostsEntry {
	e := HostsEntry{File: file, State: "none", Entries: []HostsLine{}}
	if read == nil {
		e.Error = "not checked"
		return e
	}
	data, err := read(file)
	if err != nil {
		e.Error = err.Error()
		return e
	}
	inBlock := false
	n := 0
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		switch line {
		case hostsfile.BeginMarker:
			inBlock = true
			continue
		case hostsfile.EndMarker:
			inBlock = false
			continue
		}
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		for _, h := range f[1:] {
			if dnsname.Normalize(h) == host {
				e.Entries = append(e.Entries, HostsLine{Addr: f[0], InBlock: inBlock, Line: n})
				break
			}
		}
	}
	if len(e.Entries) > 0 {
		e.Addr = e.Entries[0].Addr
		e.State = "outside_block"
		for _, l := range e.Entries {
			if l.InBlock {
				e.State = "in_block"
			}
		}
	}
	return e
}

func allowFacts(info *control.InfoResponse, file, host string, cli CLI) AllowlistFacts {
	a := AllowlistFacts{File: file, SuggestedSuffix: allowlist.SuggestSuffix(host)}
	var l *allowlist.List
	if info != nil {
		l = &allowlist.List{Valid: info.Allowlist.Valid, Suffixes: info.Allowlist.Suffixes, Reason: info.Allowlist.Reason}
	} else {
		// Daemon down: judge the file as the installed (root) daemon would.
		l = allowlist.LoadAs(file, 0)
	}
	a.Valid, a.Reason = l.Valid, l.Reason
	a.Allowed = l.Allows(host)
	if a.Allowed {
		for _, s := range l.Suffixes {
			if strings.HasSuffix(host, s) && len(s) > len(a.MatchedSuffix) {
				a.MatchedSuffix = s
			}
		}
	} else {
		a.Fix = cli.AllowSuffix(host, file)
	}
	return a
}

var targetGoneRe = regexp.MustCompile(`(namespaces|services|pods|deployments|statefulsets|replicasets) "[^"]*" not found`)

func isLoopback(addr string) bool {
	ip := net.ParseIP(addr)
	return ip != nil && ip.IsLoopback()
}

// frontError says whether a probe answer was written by the kubetunnel
// front itself (no route, no tunnel for the path, tunnel down) rather than
// by the service behind it.
func frontError(p *Probe) string {
	switch {
	case p.Status == 404 && strings.HasPrefix(p.BodyPrefix, "unknown host"):
		return "the front has no route for the host (reload pending?)"
	case p.Status == 404 && strings.HasPrefix(p.BodyPrefix, "no tunnel for"):
		return "no tunnel covers this path"
	case p.Status == 502 && strings.Contains(p.BodyPrefix, "kubetunnel could not reach"):
		return "the front could not reach the tunnel (502)"
	case p.Status == 503 && strings.Contains(p.BodyPrefix, "is reconnecting"):
		return "the tunnel is reconnecting (503)"
	}
	return ""
}

func decide(r *Report, cli CLI) {
	set := func(v, reason string, next ...string) {
		r.Verdict, r.Reason = v, reason
		r.Next = []string{}
		for _, n := range next {
			if n != "" { // e.g. no safe suffix to suggest
				r.Next = append(r.Next, n)
			}
		}
	}
	if !r.Daemon.Reachable {
		set(DaemonDown, "the kubetunnel daemon does not answer on "+r.Daemon.Socket+": "+r.Daemon.Error,
			cli.Kickstart()...)
		return
	}
	entry := r.HostsEntry
	open := cli.Open(r.URL)

	if len(r.Tunnels) == 0 {
		switch {
		case entry.Addr != "" && isLoopback(entry.Addr):
			reason := fmt.Sprintf("%s maps %s to %s but no tunnel serves it (the front answers \"unknown host\")", entry.File, r.Host, entry.Addr)
			if entry.State == "outside_block" {
				reason += "; the line is outside the kubetunnel block, remove it by hand or open a tunnel"
			}
			set(StaleHostsEntry, reason, open)
		case !r.Allowlist.Allowed:
			set(SuffixNotAllowed, fmt.Sprintf("no tunnel for %s, and its suffix is not in the allowlist %s, so the daemon cannot map it", r.Host, r.Allowlist.File),
				r.Allowlist.Fix, open)
		default:
			set(NotTunneled, "no tunnel serves "+r.Host, open)
		}
		return
	}

	for _, t := range r.Tunnels {
		if t.State != string(supervisor.StateRunning) && targetGoneRe.MatchString(t.LastError) {
			set(TargetGone, fmt.Sprintf("tunnel %s points at something that no longer exists: %s", t.Name, t.LastError),
				cli.Close(r.Host), open)
			return
		}
	}
	for _, t := range r.Tunnels {
		if t.State == string(supervisor.StateAuthRequired) {
			reason := fmt.Sprintf("the credentials of kube context %s are rejected; tunnel %s is paused until you log in again", t.KubeContext, t.Name)
			// The login itself depends on the context's credential
			// helper; the config's notification command is the user's
			// own answer. Without it, only the resume can be suggested.
			next := []string{}
			if r.loginCmd != "" {
				next = append(next, r.loginCmd)
			} else {
				reason += " (log in with the credential helper of that context; set notifications.on_auth_required_click to have doctor suggest the command)"
			}
			// The login command resumes the default daemon only.
			if !strings.Contains(r.loginCmd, "tunnelctl resume") || (cli.Socket != "" && cli.Socket != DefaultSocket) {
				next = append(next, cli.Resume())
			}
			set(AuthRequired, reason, next...)
			return
		}
	}
	for _, t := range r.Tunnels {
		if t.State != string(supervisor.StateRunning) {
			reason := fmt.Sprintf("tunnel %s is %s", t.Name, t.State)
			if t.LastError != "" {
				reason += ": " + t.LastError
			}
			set(TunnelNotReady, reason, cli.Logs(t.Name))
			return
		}
	}
	switch {
	case entry.Addr != "" && !isLoopback(entry.Addr):
		set(StaleHostsEntry, fmt.Sprintf("%s maps %s to %s (line %d), not 127.0.0.1: that line wins over the kubetunnel block",
			entry.File, r.Host, entry.Addr, entry.Entries[0].Line))
		return
	case entry.Addr == "" && !r.Allowlist.Allowed:
		set(SuffixNotAllowed, fmt.Sprintf("the tunnel runs but %s has no entry for %s and its suffix is not in the allowlist %s",
			entry.File, r.Host, r.Allowlist.File), r.Allowlist.Fix)
		return
	case entry.Addr == "":
		reason := fmt.Sprintf("the tunnel runs but %s has no entry for %s yet", entry.File, r.Host)
		if entry.Error != "" {
			reason = fmt.Sprintf("could not read %s: %s", entry.File, entry.Error)
		}
		set(TunnelNotReady, reason, cli.Reload())
		return
	}
	if fp := r.FrontProbe; fp != nil {
		if fp.Error != "" && fp.Status == 0 {
			set(TunnelNotReady, "the front at "+fp.ConnectAddr+" did not answer: "+fp.Error, cli.Logs(r.Tunnels[0].Name))
			return
		}
		if why := frontError(fp); why != "" {
			if strings.HasPrefix(why, "no tunnel covers") {
				set(NotTunneled, fmt.Sprintf("%s has tunnels, but %s", r.Host, why), cli.Status())
				return
			}
			set(TunnelNotReady, why, cli.Reload())
			return
		}
	}
	if r.Daemon.HostsFile == hostsfile.DefaultPath {
		sp := r.SystemProbe
		switch {
		case sp == nil:
		case sp.RemoteIP != "" && !isLoopback(sp.RemoteIP):
			set(NotTunneled, fmt.Sprintf("%s maps %s to 127.0.0.1, but the system connected to %s (a DNS cache or a resolver that skips the hosts file)",
				entry.File, r.Host, sp.RemoteIP), cli.FlushDNS()...)
			return
		case sp.RemoteIP == "":
			set(TunnelNotReady, "the system probe did not connect: "+sp.Error, cli.Logs(r.Tunnels[0].Name))
			return
		}
	}
	reason := fmt.Sprintf("%s goes through kubetunnel", r.Host)
	if fp := r.FrontProbe; fp != nil {
		reason += fmt.Sprintf(" (front answered %d)", fp.Status)
	}
	set(TunneledOK, reason)
}
