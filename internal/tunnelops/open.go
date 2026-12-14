// Package tunnelops implements `tunnelctl open` and `tunnelctl close`: they
// add or remove the tunnels of one hostname in a tunnels.d file, reload the
// daemon and check the result. The main config is never edited.
package tunnelops

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"time"

	"github.com/asumaran/kubetunnel/internal/allowlist"
	"github.com/asumaran/kubetunnel/internal/config"
	"github.com/asumaran/kubetunnel/internal/control"
	"github.com/asumaran/kubetunnel/internal/discover"
	"github.com/asumaran/kubetunnel/internal/doctor"
	"github.com/asumaran/kubetunnel/internal/supervisor"
)

// Exit codes shared by open and close.
const (
	ExitOK = 0
	// ExitError: bad input, daemon unreachable, kubectl or reload failure,
	// no route found.
	ExitError = 1
	// ExitNotReady: open wrote and reloaded but the host is not verified
	// (tunnel not Running in time, or doctor's verdict is not tunneled_ok);
	// close left something behind (a main-config tunnel, a hosts line).
	ExitNotReady = 2
	// ExitManual: discovery found routing it cannot translate; nothing was
	// written.
	ExitManual = 3
	// ExitSuffixNotAllowed: the host's suffix is not in the allowlist;
	// nothing was written.
	ExitSuffixNotAllowed = 4
)

// Actions reported by open.
const (
	ActionOpened           = "opened"
	ActionAlreadyOpen      = "already_open"
	ActionDryRun           = "dry_run"
	ActionManual           = "manual"
	ActionSuffixNotAllowed = "suffix_not_allowed"
	ActionError            = "error"
)

// Daemon is the part of the control client open and close use.
type Daemon interface {
	Info() (*control.InfoResponse, error)
	Status() (*control.StatusResponse, error)
	Reload() (*control.ReloadResponse, error)
}

// DefaultWait is open's --wait default.
const DefaultWait = 60 * time.Second

// PortRange is where open picks local ports.
var PortRange = [2]int{41000, 41999}

// TunnelSpec is a tunnel as open builds or finds it.
type TunnelSpec struct {
	Name        string `json:"name"`
	Hostname    string `json:"hostname"`
	PathPrefix  string `json:"path_prefix,omitempty"`
	StripPrefix string `json:"strip_prefix,omitempty"`
	KubeContext string `json:"kube_context"`
	Namespace   string `json:"namespace"`
	Target      string `json:"target"`
	RemotePort  int    `json:"remote_port"`
	LocalPort   int    `json:"local_port"`
	Source      string `json:"source,omitempty"`
}

func specOf(t config.Tunnel) TunnelSpec {
	return TunnelSpec{
		Name: t.Name, Hostname: t.Hostname, PathPrefix: t.PathPrefix, StripPrefix: t.StripPrefix,
		KubeContext: t.KubeContext, Namespace: t.Namespace, Target: t.Target,
		RemotePort: t.RemotePort, LocalPort: t.LocalPort, Source: t.Source,
	}
}

// TunnelState is a tunnel's state after the wait.
type TunnelState struct {
	Name      string `json:"name"`
	State     string `json:"state"`
	LastError string `json:"last_error,omitempty"`
}

// OpenOptions are open's flags.
type OpenOptions struct {
	URL       string
	Group     string
	Context   string
	Namespace string
	Service   string
	Port      int
	DryRun    bool
	// Wait bounds how long open waits for the new tunnels to be Running.
	Wait time.Duration
	// JSON only travels into the suggested retry command (output is the
	// caller's business).
	JSON bool
	// ConfigPath is read when the daemon is down (only --dry-run works
	// then); otherwise the daemon's own config path is used.
	ConfigPath string
}

// Flags returns the options to repeat on a retry of the same open.
func (o OpenOptions) Flags() []string {
	var f []string
	add := func(name, v string) {
		if v != "" {
			f = append(f, "--"+name, v)
		}
	}
	add("group", o.Group)
	add("context", o.Context)
	add("namespace", o.Namespace)
	add("service", o.Service)
	if o.Port != 0 {
		f = append(f, "--port", fmt.Sprint(o.Port))
	}
	if o.Wait != 0 && o.Wait != DefaultWait {
		f = append(f, "--wait", o.Wait.String())
	}
	if o.JSON {
		f = append(f, "--json")
	}
	return f
}

// Deps are open's and close's view of the world.
type Deps struct {
	Daemon Daemon
	// Kubectl runs discovery; nil uses the real kubectl with the config's
	// environment.
	Kubectl discover.Kubectl
	// PortFree reports whether nothing listens on 127.0.0.1:port.
	PortFree func(port int) bool
	// Doctor verifies the host after open (and is skipped when nil).
	Doctor func(ctx context.Context, rawURL string) (*doctor.Report, error)
	// ReadFile reads the hosts file after close.
	ReadFile func(string) ([]byte, error)
	CLI      doctor.CLI
	// Poll is the interval between status checks while waiting.
	Poll time.Duration
}

// OpenResult is what open reports.
type OpenResult struct {
	Host   string `json:"host"`
	URL    string `json:"url"`
	Action string `json:"action"`
	Group  string `json:"group,omitempty"`
	File   string `json:"file,omitempty"`

	KubeContext   string `json:"kube_context,omitempty"`
	ContextSource string `json:"context_source,omitempty"`

	SuffixAllowed bool   `json:"suffix_allowed"`
	Fix           string `json:"fix,omitempty"`

	Routes   []discover.Route   `json:"routes"`
	Backends []discover.Backend `json:"backends"`
	Manual   []discover.Manual  `json:"manual"`
	Notes    []string           `json:"notes"`
	Tunnels  []TunnelSpec       `json:"tunnels"`

	Reload  *control.ReloadResponse `json:"reload,omitempty"`
	States  []TunnelState           `json:"states,omitempty"`
	Doctor  *doctor.Report          `json:"doctor,omitempty"`
	Verdict string                  `json:"verdict,omitempty"`
	Next    []string                `json:"next"`
	Error   string                  `json:"error,omitempty"`

	ExitCode int `json:"exit_code"`
}

func (r *OpenResult) fail(code int, format string, args ...any) *OpenResult {
	r.Error = fmt.Sprintf(format, args...)
	if r.Action == "" {
		r.Action = ActionError
	}
	r.ExitCode = code
	return r
}

// Open opens the tunnels for opts.URL's host.
func Open(ctx context.Context, deps Deps, opts OpenOptions) *OpenResult {
	r := &OpenResult{
		Routes: []discover.Route{}, Backends: []discover.Backend{}, Manual: []discover.Manual{},
		Notes: []string{}, Tunnels: []TunnelSpec{}, Next: []string{},
	}
	host, rawURL, err := doctor.ParseTarget(opts.URL)
	if err != nil {
		return r.fail(ExitError, "%v", err)
	}
	r.Host, r.URL = host, rawURL
	if opts.Group != "" {
		if err := ValidGroup(opts.Group); err != nil {
			return r.fail(ExitError, "%v", err)
		}
	}
	if opts.Service != "" && (opts.Namespace == "" || opts.Port == 0) {
		return r.fail(ExitError, "--service needs --namespace and --port")
	}
	if opts.Port != 0 && opts.Service == "" {
		return r.fail(ExitError, "--port only applies with --service")
	}
	if opts.Port < 0 || opts.Port > 65535 {
		return r.fail(ExitError, "--port must be in 1..65535")
	}

	// Where the daemon keeps things; only a dry run works without it.
	configPath := opts.ConfigPath
	var al *allowlist.List
	allowFile := allowlist.DefaultPath
	info, err := deps.Daemon.Info()
	if err != nil {
		if !opts.DryRun {
			r.Verdict = doctor.DaemonDown
			r.Next = append(r.Next, deps.CLI.Kickstart()...)
			return r.fail(ExitError, "daemon unreachable: %v", err)
		}
		r.Notes = append(r.Notes, "daemon unreachable ("+err.Error()+"); dry run reads "+configPath)
		al = allowlist.LoadAs(allowlist.DefaultPath, 0)
	} else {
		configPath, allowFile = info.ConfigPath, info.AllowFile
		al = &allowlist.List{Valid: info.Allowlist.Valid, Suffixes: info.Allowlist.Suffixes}
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return r.fail(ExitError, "%v", err)
	}
	tunnelsDir := filepath.Join(filepath.Dir(cfg.Path()), config.TunnelsDirName)
	if info != nil && info.TunnelsDir != "" {
		tunnelsDir = info.TunnelsDir
	}

	r.SuffixAllowed = al.Allows(host)
	if !r.SuffixAllowed {
		r.Fix = deps.CLI.AllowSuffix(host, allowFile)
	}

	// Already open: report it as it is.
	if existing := tunnelsFor(cfg, host); len(existing) > 0 {
		r.Action = ActionAlreadyOpen
		for _, t := range existing {
			r.Tunnels = append(r.Tunnels, specOf(t))
		}
		r.Group, r.File = groupOf(existing, tunnelsDir)
		if opts.DryRun {
			return r
		}
		return verify(ctx, deps, opts, r, names(existing))
	}

	if !r.SuffixAllowed && !opts.DryRun {
		r.Action = ActionSuffixNotAllowed
		r.Verdict = doctor.SuffixNotAllowed
		if r.Fix != "" {
			r.Next = append(r.Next, r.Fix+" && "+deps.CLI.Open(rawURL, opts.Flags()...))
		}
		return r.fail(ExitSuffixNotAllowed, "%s is not under a suffix in the allowlist %s: the daemon could not map it in the hosts file", host, allowFile)
	}

	// Kube context.
	if opts.Context == "" {
		if err := cfg.ValidateDiscovery(); err != nil {
			return r.fail(ExitError, "fix the discovery: rules in %s (or pass --context): %v", configPath, err)
		}
	}
	switch {
	case opts.Context != "":
		r.KubeContext, r.ContextSource = opts.Context, "flag"
	case cfg.DiscoveryFor(host) != nil:
		r.KubeContext, r.ContextSource = cfg.DiscoveryFor(host).KubeContext, "discovery"
	default:
		return r.fail(ExitError, "no kube context for %s: pass --context or add a `discovery:` rule (suffix, kube_context) to %s", host, configPath)
	}

	// Backends.
	if opts.Service != "" {
		r.Backends = append(r.Backends, discover.Backend{Namespace: opts.Namespace, Service: opts.Service, Port: opts.Port})
		r.Notes = append(r.Notes, "--service given: discovery skipped")
	} else {
		k := deps.Kubectl
		if k == nil {
			k = discover.ExecKubectl{Env: cfg.Environment}
		}
		res, err := discover.Find(ctx, k, discover.Options{Context: r.KubeContext, Namespace: opts.Namespace}, host)
		if res != nil {
			r.Routes, r.Backends, r.Manual = res.Routes, res.Backends, res.Manual
			r.Notes = append(r.Notes, res.Notes...)
		}
		if err != nil {
			if errors.Is(err, discover.ErrNoRoute) {
				return r.fail(ExitError, "%v in context %s: pass --namespace, or --service and --port to skip discovery", err, r.KubeContext)
			}
			return r.fail(ExitError, "discovery failed: %v", err)
		}
		if len(r.Manual) > 0 {
			r.Action = ActionManual
			r.Next = append(r.Next, deps.CLI.Open(rawURL)+" --namespace <ns> --service <svc> --port <port>")
			return r.fail(ExitManual, "the route for %s needs a decision (see manual); nothing was written", host)
		}
		if len(r.Backends) == 0 {
			return r.fail(ExitError, "the route for %s has no backend", host)
		}
	}

	r.Group = opts.Group
	if r.Group == "" {
		r.Group = DefaultGroup(host)
	}
	r.File = groupPath(tunnelsDir, r.Group)

	if opts.DryRun {
		r.Action = ActionDryRun
		built, err := build(cfg, deps, r, nil)
		if err != nil {
			return r.fail(ExitError, "%v", err)
		}
		r.Tunnels = specs(built)
		return r
	}

	unlock, err := lockDir(tunnelsDir)
	if err != nil {
		return r.fail(ExitError, "%v", err)
	}
	defer unlock()
	// Re-read under the lock: another open may have just written.
	cfg, err = config.Load(configPath)
	if err != nil {
		return r.fail(ExitError, "%v", err)
	}
	if existing := tunnelsFor(cfg, host); len(existing) > 0 {
		r.Action = ActionAlreadyOpen
		r.Tunnels = specs(existing)
		r.Group, r.File = groupOf(existing, tunnelsDir)
		unlock()
		return verify(ctx, deps, opts, r, names(existing))
	}
	prevTunnels, prevBytes, err := readGroup(r.File)
	if err != nil {
		return r.fail(ExitError, "%v", err)
	}
	built, err := build(cfg, deps, r, statusPorts(deps.Daemon))
	if err != nil {
		return r.fail(ExitError, "%v", err)
	}
	r.Tunnels = specs(built)
	data, err := encodeGroup(append(prevTunnels, built...))
	if err != nil {
		return r.fail(ExitError, "%v", err)
	}
	if err := writeAtomic(r.File, data); err != nil {
		return r.fail(ExitError, "write %s: %v", r.File, err)
	}
	if _, err := config.Load(configPath); err != nil {
		return r.fail(ExitError, "the new tunnels do not validate (%s): %v", restoreNote(r.File, prevBytes), err)
	}
	reload, err := deps.Daemon.Reload()
	if err != nil {
		note := restoreNote(r.File, prevBytes)
		// The daemon may have applied the file before failing (or before a
		// timeout): reload again so it follows the restored state.
		if _, rerr := deps.Daemon.Reload(); rerr != nil {
			note += "; the compensating reload failed too: " + rerr.Error()
			r.Next = append(r.Next, deps.CLI.Status(), deps.CLI.Reload())
		}
		return r.fail(ExitError, "reload failed (%s): %v", note, err)
	}
	r.Reload = reload
	r.Action = ActionOpened
	unlock()
	return verify(ctx, deps, opts, r, names(built))
}

func tunnelsFor(cfg *config.Config, host string) []config.Tunnel {
	var out []config.Tunnel
	for _, t := range cfg.Tunnels {
		if t.Hostname == host {
			out = append(out, t)
		}
	}
	return out
}

func names(ts []config.Tunnel) []string {
	out := make([]string, 0, len(ts))
	for _, t := range ts {
		out = append(out, t.Name)
	}
	return out
}

func specs(ts []config.Tunnel) []TunnelSpec {
	out := make([]TunnelSpec, 0, len(ts))
	for _, t := range ts {
		out = append(out, specOf(t))
	}
	return out
}

// groupOf names the tunnels.d group the tunnels come from, if any.
func groupOf(ts []config.Tunnel, dir string) (group, file string) {
	for _, t := range ts {
		if filepath.Dir(t.Source) == dir {
			return strings.TrimSuffix(filepath.Base(t.Source), ".yaml"), t.Source
		}
	}
	return "", ""
}

func statusPorts(d Daemon) map[int]bool {
	used := map[int]bool{}
	if st, err := d.Status(); err == nil {
		for _, t := range st.Tunnels {
			used[t.LocalPort] = true
		}
	}
	return used
}

// build turns the backends into tunnels with unique names and free ports.
func build(cfg *config.Config, deps Deps, r *OpenResult, used map[int]bool) ([]config.Tunnel, error) {
	if used == nil {
		used = map[int]bool{}
	}
	taken := map[string]bool{}
	for _, t := range cfg.Tunnels {
		taken[t.Name] = true
		used[t.LocalPort] = true
	}
	free := deps.PortFree
	if free == nil {
		free = PortFree
	}
	base := Slug(r.Host)
	port := PortRange[0]
	var out []config.Tunnel
	for _, b := range r.Backends {
		name := base
		if len(r.Backends) > 1 {
			if b.PathPrefix == "" {
				name += "-root"
			} else {
				name += "-" + Slug(b.PathPrefix)
			}
		}
		unique := name
		for i := 2; taken[unique]; i++ {
			unique = fmt.Sprintf("%s-%d", name, i)
		}
		taken[unique] = true
		for ; port <= PortRange[1] && (used[port] || !free(port)); port++ {
		}
		if port > PortRange[1] {
			return nil, fmt.Errorf("no free local port in %d..%d", PortRange[0], PortRange[1])
		}
		used[port] = true
		out = append(out, config.Tunnel{
			Name: unique, Hostname: r.Host, KubeContext: r.KubeContext, Namespace: b.Namespace,
			Target: "svc/" + b.Service, RemotePort: b.Port, LocalPort: port,
			PathPrefix: b.PathPrefix, StripPrefix: b.StripPrefix, Source: r.File,
		})
	}
	return out, nil
}

// PortFree reports whether 127.0.0.1:port can be bound right now.
func PortFree(port int) bool {
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	l.Close()
	return true
}

// restoreNote puts path back and says how that went.
func restoreNote(path string, prev []byte) string {
	if err := restore(path, prev); err != nil {
		return "restoring " + path + " FAILED, fix it by hand: " + err.Error()
	}
	return "file restored"
}

// verify waits for the tunnels to run, then asks doctor.
func verify(ctx context.Context, deps Deps, opts OpenOptions, r *OpenResult, want []string) *OpenResult {
	r.States = waitRunning(ctx, deps, opts.Wait, want)
	if deps.Doctor == nil {
		return r
	}
	rep, err := deps.Doctor(ctx, r.URL)
	if err != nil {
		return r.fail(ExitError, "verify: %v", err)
	}
	r.Doctor = rep
	r.Verdict = rep.Verdict
	r.Next = append(r.Next, rep.Next...)
	if rep.Verdict != doctor.TunneledOK {
		r.ExitCode = ExitNotReady
	}
	// Every tunnel of the host must run, not only the one doctor's probe hit.
	for _, s := range r.States {
		if s.State != string(supervisor.StateRunning) {
			r.ExitCode = ExitNotReady
			if r.Verdict == doctor.TunneledOK {
				r.Verdict = doctor.TunnelNotReady
			}
		}
	}
	return r
}

// waitRunning polls the daemon until every wanted tunnel is Running, one
// needs a login, one points at something gone, or the wait runs out.
func waitRunning(ctx context.Context, deps Deps, wait time.Duration, want []string) []TunnelState {
	poll := deps.Poll
	if poll == 0 {
		poll = 500 * time.Millisecond
	}
	deadline := time.Now().Add(wait)
	for {
		states, done := snapshot(deps.Daemon, want)
		if done || time.Now().After(deadline) {
			return states
		}
		select {
		case <-ctx.Done():
			return states
		case <-time.After(poll):
		}
	}
}

func snapshot(d Daemon, want []string) ([]TunnelState, bool) {
	st, err := d.Status()
	if err != nil {
		return nil, false
	}
	byName := map[string]supervisor.Status{}
	for _, t := range st.Tunnels {
		byName[t.Name] = t
	}
	out := make([]TunnelState, 0, len(want))
	allRunning, stuck := true, false
	for _, n := range want {
		t, ok := byName[n]
		s := TunnelState{Name: n, State: "missing"}
		if ok {
			s.State, s.LastError = string(t.State), t.LastError
		}
		out = append(out, s)
		if s.State != string(supervisor.StateRunning) {
			allRunning = false
		}
		if s.State == string(supervisor.StateAuthRequired) || strings.Contains(s.LastError, "not found") {
			stuck = true
		}
	}
	return out, allRunning || stuck
}
