package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/asumaran/kubetunnel/internal/dnsname"
	"gopkg.in/yaml.v3"
)

// TunnelsDirName is the directory, next to the main config, whose *.yaml
// files add tunnels. Tools (e.g. a future `tunnelctl open`) write there so the
// hand-edited main config is never rewritten by a program.
const TunnelsDirName = "tunnels.d"

type Config struct {
	TLS           TLSConfig           `yaml:"tls"`
	Control       ControlConfig       `yaml:"control"`
	Logging       LoggingConfig       `yaml:"logging"`
	AccessLog     AccessLogConfig     `yaml:"access_log"`
	Environment   EnvironmentConfig   `yaml:"environment"`
	Notifications NotificationsConfig `yaml:"notifications"`
	// Discovery maps hostname suffixes to the kube context `tunnelctl open`
	// and `tunnelctl doctor` use for them. Company details live here, in the
	// user's config, never in the code.
	Discovery []DiscoveryRule `yaml:"discovery,omitempty"`
	Tunnels   []Tunnel        `yaml:"tunnels"`

	// path is the main config file as loaded (expanded, symlinks kept).
	path string
}

// tunnelsFile is the only shape a tunnels.d file may have.
type tunnelsFile struct {
	Tunnels []Tunnel `yaml:"tunnels"`
}

// DiscoveryRule says which kube context serves the hostnames under Suffix
// (".staging.example.com" covers "a.staging.example.com"). When several
// rules match, the longest suffix wins.
type DiscoveryRule struct {
	Suffix      string `yaml:"suffix"`
	KubeContext string `yaml:"kube_context"`
}

// NotificationsConfig tunes the desktop notifications the daemon posts.
type NotificationsConfig struct {
	// OnAuthRequiredClick is a shell command run in the user's login shell
	// when they click the "login required" notification, e.g.
	// "gcloud auth login && tunnelctl resume". Needs terminal-notifier.
	OnAuthRequiredClick string `yaml:"on_auth_required_click"`
}

// EnvironmentConfig is applied to every subprocess the daemon spawns
// (currently just kubectl). Useful when the daemon runs under launchd with a
// minimal PATH that doesn't include the gcloud SDK or auth plugins.
type EnvironmentConfig struct {
	PathAdditions []string          `yaml:"path_additions"`
	Extra         map[string]string `yaml:"extra"`
}

type TLSConfig struct {
	CertDir    string `yaml:"cert_dir"`
	ListenAddr string `yaml:"listen_addr"`
}

type ControlConfig struct {
	Socket string `yaml:"socket"`
}

type LoggingConfig struct {
	Dir        string `yaml:"dir"`
	MaxSizeMB  int    `yaml:"max_size_mb"`
	MaxFiles   int    `yaml:"max_files"`
	MaxAgeDays int    `yaml:"max_age_days"`
	Compress   bool   `yaml:"compress"`
}

type AccessLogConfig struct {
	Enabled bool `yaml:"enabled"`
}

type Tunnel struct {
	Name        string `yaml:"name"`
	Hostname    string `yaml:"hostname"`
	KubeContext string `yaml:"kube_context"`
	Namespace   string `yaml:"namespace"`
	Target      string `yaml:"target"`
	RemotePort  int    `yaml:"remote_port"`
	LocalPort   int    `yaml:"local_port"`
	// StripPrefix is removed from the request path before forwarding. Use this
	// when an upstream proxy (e.g. Istio VirtualService) rewrites the URI
	// before requests reach the pod — kubetunnel replays the same rewrite so
	// clients can keep using the canonical public URL.
	StripPrefix string `yaml:"strip_prefix,omitempty"`
	// PathPrefix restricts this tunnel to requests whose path starts with the
	// prefix (matched on segment boundaries, so "/api" matches "/api" and
	// "/api/x" but not "/apix"). Several tunnels may share a hostname as long
	// as their prefixes differ; the longest matching prefix wins and a tunnel
	// without prefix acts as the catch-all for that hostname. Use it to
	// replay an ingress that fans one host out to many services by path.
	PathPrefix  string            `yaml:"path_prefix,omitempty"`
	HealthCheck *HealthCheck      `yaml:"health_check,omitempty"`
	Headers     map[string]string `yaml:"headers,omitempty"`
	// Source is the file the tunnel was read from: the main config or a file
	// in tunnels.d. Set by Load, never read from YAML.
	Source string `yaml:"-"`
}

type HealthCheck struct {
	Path          string        `yaml:"path"`
	Interval      time.Duration `yaml:"interval"`
	Timeout       time.Duration `yaml:"timeout"`
	FailThreshold int           `yaml:"fail_threshold"`
}

func Load(path string) (*Config, error) {
	expanded, err := expandPath(path)
	if err != nil {
		return nil, fmt.Errorf("expand config path: %w", err)
	}
	data, err := os.ReadFile(expanded)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	// An empty file is far more likely a truncated write than a wish to
	// close every tunnel; `tunnels: []` says the latter explicitly.
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("config %s is empty (write `tunnels: []` to run with no tunnels)", expanded)
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	cfg.path = expanded
	for i := range cfg.Tunnels {
		cfg.Tunnels[i].Source = expanded
	}
	extra, err := loadTunnelsDir(filepath.Join(filepath.Dir(expanded), TunnelsDirName))
	if err != nil {
		return nil, err
	}
	cfg.Tunnels = append(cfg.Tunnels, extra...)
	if err := cfg.applyDefaults(); err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// loadTunnelsDir reads every *.yaml file in dir, in alphabetical order. A
// missing dir adds nothing; any other error reading it fails the load, so an
// unreadable dir never looks like "no tunnels". Each file must be a single
// YAML document with a `tunnels:` key and nothing else.
func loadTunnelsDir(dir string) ([]Tunnel, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", dir, err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".yaml") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	var out []Tunnel
	for _, name := range names {
		f := filepath.Join(dir, name)
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", f, err)
		}
		var keys map[string]any
		if err := yaml.Unmarshal(data, &keys); err != nil {
			return nil, fmt.Errorf("parse %s: %w", f, err)
		}
		if _, ok := keys["tunnels"]; !ok {
			return nil, fmt.Errorf("parse %s: missing top-level `tunnels:` key", f)
		}
		var tf tunnelsFile
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		if err := dec.Decode(&tf); err != nil {
			return nil, fmt.Errorf("parse %s: %w", f, err)
		}
		var extra any
		if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("parse %s: only one YAML document is allowed", f)
		}
		for _, t := range tf.Tunnels {
			t.Source = f
			out = append(out, t)
		}
	}
	return out, nil
}

// Path returns the main config file as loaded.
func (c *Config) Path() string { return c.path }

// TunnelsDir returns the tunnels.d directory next to the main config.
func (c *Config) TunnelsDir() string {
	if c.path == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(c.path), TunnelsDirName)
}

func (c *Config) applyDefaults() error {
	if c.TLS.CertDir == "" {
		c.TLS.CertDir = "~/.local/share/kubetunnel/certs"
	}
	expanded, err := expandPath(c.TLS.CertDir)
	if err != nil {
		return err
	}
	c.TLS.CertDir = expanded

	if c.TLS.ListenAddr == "" {
		c.TLS.ListenAddr = "127.0.0.1:443"
	}
	if c.Control.Socket == "" {
		c.Control.Socket = "/var/run/kubetunnel.sock"
	}
	if c.Logging.Dir == "" {
		c.Logging.Dir = "~/Library/Logs/kubetunnel"
	}
	expandedLog, err := expandPath(c.Logging.Dir)
	if err != nil {
		return err
	}
	c.Logging.Dir = expandedLog

	if c.Logging.MaxSizeMB == 0 {
		c.Logging.MaxSizeMB = 10
	}
	if c.Logging.MaxFiles == 0 {
		c.Logging.MaxFiles = 5
	}
	if c.Logging.MaxAgeDays == 0 {
		c.Logging.MaxAgeDays = 30
	}

	for i := range c.Discovery {
		r := &c.Discovery[i]
		r.Suffix = dnsname.Normalize(strings.TrimSpace(r.Suffix))
		if r.Suffix != "" && !strings.HasPrefix(r.Suffix, ".") {
			r.Suffix = "." + r.Suffix
		}
		r.KubeContext = strings.TrimSpace(r.KubeContext)
	}

	for i := range c.Tunnels {
		t := &c.Tunnels[i]
		if t.RemotePort == 0 {
			t.RemotePort = 80
		}
		t.Hostname = dnsname.Normalize(strings.TrimSpace(t.Hostname))
		// "/" is the catch-all: trimming leaves it empty, which the proxy
		// treats as "every path" (a literal "/" would match only "/").
		if t.PathPrefix != "" {
			t.PathPrefix = strings.TrimRight(t.PathPrefix, "/")
		}
		if t.HealthCheck != nil {
			if t.HealthCheck.Interval == 0 {
				t.HealthCheck.Interval = 30 * time.Second
			}
			if t.HealthCheck.Timeout == 0 {
				t.HealthCheck.Timeout = 5 * time.Second
			}
			if t.HealthCheck.FailThreshold == 0 {
				t.HealthCheck.FailThreshold = 3
			}
		}
	}
	return nil
}

// Validate checks the full tunnel set (main config plus tunnels.d). Zero
// tunnels is valid: closing the last tunnel must still reload.
func (c *Config) Validate() error {
	names := map[string]bool{}
	routes := map[string]string{} // hostname + path_prefix -> tunnel name
	localPorts := map[int]string{}
	for i, t := range c.Tunnels {
		prefix := fmt.Sprintf("tunnels[%d] (%q)", i, t.Name)
		if t.Source != "" && t.Source != c.path {
			prefix += " in " + t.Source
		}
		if t.Name == "" {
			return fmt.Errorf("%s: name required", prefix)
		}
		if names[t.Name] {
			return fmt.Errorf("%s: duplicate tunnel name", prefix)
		}
		names[t.Name] = true

		if t.Hostname == "" {
			return fmt.Errorf("%s: hostname required", prefix)
		}
		if err := dnsname.Validate(t.Hostname); err != nil {
			return fmt.Errorf("%s: %w", prefix, err)
		}
		if t.PathPrefix != "" && !strings.HasPrefix(t.PathPrefix, "/") {
			return fmt.Errorf("%s: path_prefix must start with \"/\"", prefix)
		}
		routeKey := strings.ToLower(t.Hostname) + "\x00" + t.PathPrefix
		if existing, ok := routes[routeKey]; ok {
			if t.PathPrefix == "" {
				return fmt.Errorf("%s: duplicate hostname %q (already used by %q; add a path_prefix to share a hostname)", prefix, t.Hostname, existing)
			}
			return fmt.Errorf("%s: duplicate path_prefix %q for hostname %q (already used by %q)", prefix, t.PathPrefix, t.Hostname, existing)
		}
		routes[routeKey] = t.Name

		if t.KubeContext == "" {
			return fmt.Errorf("%s: kube_context required", prefix)
		}
		if t.Namespace == "" {
			return fmt.Errorf("%s: namespace required", prefix)
		}
		if t.Target == "" {
			return fmt.Errorf("%s: target required (e.g. svc/my-service)", prefix)
		}
		if !strings.Contains(t.Target, "/") {
			return fmt.Errorf("%s: target must be of form TYPE/NAME (e.g. svc/my-service)", prefix)
		}
		if t.LocalPort <= 0 || t.LocalPort > 65535 {
			return fmt.Errorf("%s: local_port must be in 1..65535", prefix)
		}
		if existing, ok := localPorts[t.LocalPort]; ok {
			return fmt.Errorf("%s: local_port %d already used by %q", prefix, t.LocalPort, existing)
		}
		localPorts[t.LocalPort] = t.Name
	}
	return nil
}

// HostnameList returns the distinct hostnames, in config order, for
// /etc/hosts and certificate management. Tunnels that share a hostname
// (path-based routing) contribute it once.
func (c *Config) HostnameList() []string {
	out := make([]string, 0, len(c.Tunnels))
	seen := map[string]bool{}
	for _, t := range c.Tunnels {
		if seen[t.Hostname] {
			continue
		}
		seen[t.Hostname] = true
		out = append(out, t.Hostname)
	}
	return out
}

// ValidateDiscovery checks the discovery: rules. Validate leaves them out
// on purpose: only `tunnelctl open` and `doctor` read them, so a mistake
// there must not stop the daemon from loading the tunnels.
func (c *Config) ValidateDiscovery() error {
	suffixes := map[string]bool{}
	for i, r := range c.Discovery {
		prefix := fmt.Sprintf("discovery[%d] (%q)", i, r.Suffix)
		if r.Suffix == "" || r.Suffix == "." {
			return fmt.Errorf("%s: suffix required (e.g. .staging.example.com)", prefix)
		}
		if err := dnsname.Validate(r.Suffix[1:]); err != nil {
			return fmt.Errorf("%s: %w", prefix, err)
		}
		if r.KubeContext == "" {
			return fmt.Errorf("%s: kube_context required", prefix)
		}
		if suffixes[r.Suffix] {
			return fmt.Errorf("%s: duplicate suffix", prefix)
		}
		suffixes[r.Suffix] = true
	}
	return nil
}

// DiscoveryFor returns the discovery rule for hostname: the one with the
// longest suffix that ends hostname on a label boundary, or nil.
func (c *Config) DiscoveryFor(hostname string) *DiscoveryRule {
	h := dnsname.Normalize(hostname)
	var best *DiscoveryRule
	for i := range c.Discovery {
		r := &c.Discovery[i]
		if r.KubeContext == "" || !strings.HasPrefix(r.Suffix, ".") || len(r.Suffix) < 2 {
			continue // invalid; ValidateDiscovery reports it
		}
		if len(h) > len(r.Suffix) && strings.HasSuffix(h, r.Suffix) {
			if best == nil || len(r.Suffix) > len(best.Suffix) {
				best = r
			}
		}
	}
	return best
}

// Route is the client-facing address a tunnel answers on: the hostname plus
// its path_prefix, e.g. "eshop.dev.example.com/contentful".
func (t Tunnel) Route() string {
	return t.Hostname + t.PathPrefix
}

// FindTunnel returns the tunnel with the given name, or nil.
func (c *Config) FindTunnel(name string) *Tunnel {
	for i := range c.Tunnels {
		if c.Tunnels[i].Name == name {
			return &c.Tunnels[i]
		}
	}
	return nil
}

func expandPath(p string) (string, error) {
	if p == "" {
		return p, nil
	}
	if strings.HasPrefix(p, "~") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = filepath.Join(home, strings.TrimPrefix(p, "~"))
	}
	return filepath.Clean(p), nil
}
