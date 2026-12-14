package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const validYAML = `
tls:
  listen_addr: "127.0.0.1:443"
control:
  socket: /tmp/kubetunnel.sock
tunnels:
  - name: api
    hostname: api.example.com
    kube_context: gke_foo
    namespace: staging
    target: svc/api-gateway
    remote_port: 80
    local_port: 9001
    health_check:
      path: /health
  - name: web
    hostname: web.example.com
    kube_context: gke_foo
    namespace: staging
    target: svc/web-frontend
    remote_port: 80
    local_port: 9002
`

func writeTempConfig(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadValid(t *testing.T) {
	p := writeTempConfig(t, validYAML)
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cfg.Tunnels) != 2 {
		t.Fatalf("expected 2 tunnels, got %d", len(cfg.Tunnels))
	}
	if cfg.Tunnels[0].HealthCheck.Interval != 30*time.Second {
		t.Errorf("expected default interval 30s, got %v", cfg.Tunnels[0].HealthCheck.Interval)
	}
	if cfg.Tunnels[0].HealthCheck.FailThreshold != 3 {
		t.Errorf("expected default fail_threshold 3, got %d", cfg.Tunnels[0].HealthCheck.FailThreshold)
	}
	hosts := cfg.HostnameList()
	if len(hosts) != 2 || hosts[0] != "api.example.com" {
		t.Errorf("unexpected hostnames: %v", hosts)
	}
	if cfg.FindTunnel("web") == nil {
		t.Error("FindTunnel failed")
	}
	if cfg.FindTunnel("missing") != nil {
		t.Error("FindTunnel returned non-nil for missing")
	}
}

func TestValidateDuplicateName(t *testing.T) {
	y := strings.ReplaceAll(validYAML, "name: web", "name: api")
	p := writeTempConfig(t, y)
	_, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "duplicate tunnel name") {
		t.Fatalf("expected duplicate name error, got: %v", err)
	}
}

func TestValidateDuplicateHostname(t *testing.T) {
	y := strings.ReplaceAll(validYAML, "web.example.com", "api.example.com")
	p := writeTempConfig(t, y)
	_, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "duplicate hostname") {
		t.Fatalf("expected duplicate hostname error, got: %v", err)
	}
}

func TestValidateDuplicateLocalPort(t *testing.T) {
	y := strings.ReplaceAll(validYAML, "local_port: 9002", "local_port: 9001")
	p := writeTempConfig(t, y)
	_, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "local_port 9001 already used") {
		t.Fatalf("expected duplicate port error, got: %v", err)
	}
}

func TestValidateMissingTarget(t *testing.T) {
	y := strings.ReplaceAll(validYAML, "target: svc/api-gateway", "target: \"\"")
	p := writeTempConfig(t, y)
	_, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "target required") {
		t.Fatalf("expected target required error, got: %v", err)
	}
}

func TestValidateTargetWithoutSlash(t *testing.T) {
	y := strings.ReplaceAll(validYAML, "svc/api-gateway", "api-gateway")
	p := writeTempConfig(t, y)
	_, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "TYPE/NAME") {
		t.Fatalf("expected target format error, got: %v", err)
	}
}

func TestValidateNoTunnels(t *testing.T) {
	// Zero tunnels is valid: closing the last tunnel must still reload.
	p := writeTempConfig(t, "tunnels: []")
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("expected zero tunnels to load, got: %v", err)
	}
	if len(cfg.Tunnels) != 0 {
		t.Fatalf("got %d tunnels", len(cfg.Tunnels))
	}
}

func TestExpandPath(t *testing.T) {
	home, _ := os.UserHomeDir()
	got, err := expandPath("~/foo")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(home, "foo")
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

const sharedHostYAML = `
tunnels:
  - name: contentful
    hostname: eshop.example.com
    kube_context: gke_foo
    namespace: eshop
    target: svc/contentful-api
    local_port: 9101
    path_prefix: /contentful/
    strip_prefix: /contentful
  - name: stores
    hostname: eshop.example.com
    kube_context: gke_foo
    namespace: eshop
    target: svc/stores
    local_port: 9102
    path_prefix: /stores
    strip_prefix: /stores
  - name: fallback
    hostname: eshop.example.com
    kube_context: gke_foo
    namespace: eshop
    target: svc/gateway
    local_port: 9103
  - name: other
    hostname: other.example.com
    kube_context: gke_foo
    namespace: eshop
    target: svc/other
    local_port: 9104
`

func TestSharedHostnameWithPathPrefixes(t *testing.T) {
	p := writeTempConfig(t, sharedHostYAML)
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := cfg.Tunnels[0].PathPrefix; got != "/contentful" {
		t.Errorf("expected trailing slash trimmed, got %q", got)
	}
	if got := cfg.Tunnels[0].Route(); got != "eshop.example.com/contentful" {
		t.Errorf("unexpected route %q", got)
	}
	if got := cfg.Tunnels[2].Route(); got != "eshop.example.com" {
		t.Errorf("unexpected catch-all route %q", got)
	}
	hosts := cfg.HostnameList()
	if len(hosts) != 2 || hosts[0] != "eshop.example.com" || hosts[1] != "other.example.com" {
		t.Errorf("expected distinct hostnames in config order, got %v", hosts)
	}
}

func TestValidateDuplicatePathPrefix(t *testing.T) {
	y := strings.ReplaceAll(sharedHostYAML, "path_prefix: /stores", "path_prefix: /contentful")
	p := writeTempConfig(t, y)
	_, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), `duplicate path_prefix "/contentful"`) {
		t.Fatalf("expected duplicate path_prefix error, got: %v", err)
	}
}

func TestValidateDuplicateCatchAll(t *testing.T) {
	y := strings.ReplaceAll(sharedHostYAML, "    path_prefix: /stores\n", "")
	p := writeTempConfig(t, y)
	_, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "duplicate hostname") {
		t.Fatalf("expected duplicate hostname error, got: %v", err)
	}
}

func TestValidatePathPrefixMustStartWithSlash(t *testing.T) {
	y := strings.ReplaceAll(sharedHostYAML, "path_prefix: /stores", "path_prefix: stores")
	p := writeTempConfig(t, y)
	_, err := Load(p)
	if err == nil || !strings.Contains(err.Error(), "path_prefix must start with") {
		t.Fatalf("expected path_prefix format error, got: %v", err)
	}
}

const tunnelA = `
tunnels:
  - name: a
    hostname: a.example.test
    kube_context: ctx
    namespace: ns
    target: svc/a
    local_port: 9101
`

func writeTunnelsD(t *testing.T, cfgPath, name, body string) string {
	t.Helper()
	dir := filepath.Join(filepath.Dir(cfgPath), TunnelsDirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTunnelsDirMerge(t *testing.T) {
	p := writeTempConfig(t, validYAML)
	b := writeTunnelsD(t, p, "b.yaml", strings.NewReplacer("- name: a", "- name: b", "a.example.test", "b.example.test", "9101", "9102").Replace(tunnelA))
	a := writeTunnelsD(t, p, "a.yaml", tunnelA)
	writeTunnelsD(t, p, "ignored.txt", "not yaml at all: [")
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	var names, sources []string
	for _, tn := range cfg.Tunnels {
		names = append(names, tn.Name)
		sources = append(sources, tn.Source)
	}
	if strings.Join(names, ",") != "api,web,a,b" {
		t.Fatalf("names = %v (alphabetical file order after the main config)", names)
	}
	if sources[0] != p || sources[1] != p || sources[2] != a || sources[3] != b {
		t.Fatalf("sources = %v", sources)
	}
	if cfg.TunnelsDir() != filepath.Join(filepath.Dir(p), "tunnels.d") {
		t.Fatalf("TunnelsDir = %s", cfg.TunnelsDir())
	}
}

func TestTunnelsDirOnlyConfig(t *testing.T) {
	// The main config may hold no tunnels when tunnels.d provides them.
	p := writeTempConfig(t, "tls:\n  listen_addr: 127.0.0.1:18443\n")
	writeTunnelsD(t, p, "a.yaml", tunnelA)
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Tunnels) != 1 || cfg.Tunnels[0].Name != "a" {
		t.Fatalf("tunnels = %+v", cfg.Tunnels)
	}
}

func TestTunnelsDirDuplicates(t *testing.T) {
	cases := []struct {
		name, body, want string
	}{
		{"duplicate name across files", tunnelA, "duplicate tunnel name"},
		{"duplicate hostname across files", strings.ReplaceAll(strings.ReplaceAll(tunnelA, "- name: a", "- name: z"), "9101", "9109"), "duplicate hostname"},
		{"duplicate port across files", strings.ReplaceAll(strings.ReplaceAll(tunnelA, "- name: a", "- name: z"), "a.example.test", "z.example.test"), "already used"},
		{"unknown key", "tls:\n  listen_addr: 0.0.0.0:443\n", "parse"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := writeTempConfig(t, "tunnels: []")
			writeTunnelsD(t, p, "1.yaml", tunnelA)
			second := writeTunnelsD(t, p, "2.yaml", c.body)
			_, err := Load(p)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("expected %q error, got: %v", c.want, err)
			}
			if c.want != "parse" && !strings.Contains(err.Error(), second) {
				t.Fatalf("error should name the file %s: %v", second, err)
			}
		})
	}
}

func TestTunnelsDirFollowsGivenPathNotSymlinkTarget(t *testing.T) {
	real := writeTempConfig(t, "tunnels: []")
	linkDir := t.TempDir()
	link := filepath.Join(linkDir, "config.yaml")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	writeTunnelsD(t, link, "a.yaml", tunnelA)
	cfg, err := Load(link)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Tunnels) != 1 {
		t.Fatalf("tunnels.d next to the symlink was not read: %+v", cfg.Tunnels)
	}
}

func TestHostnameNormalizedAndValidated(t *testing.T) {
	p := writeTempConfig(t, strings.Replace(tunnelA, "a.example.test", "A.Example.TEST.", 1))
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Tunnels[0].Hostname != "a.example.test" {
		t.Fatalf("hostname = %q", cfg.Tunnels[0].Hostname)
	}
	for _, bad := range []string{`"a b.example.test"`, `"a.example.test/x"`, `"-a.example.test"`, `"a..example.test"`, `"a_b.example.test"`} {
		p := writeTempConfig(t, strings.Replace(tunnelA, "a.example.test", bad, 1))
		if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "invalid hostname") {
			t.Errorf("hostname %s: expected invalid hostname error, got %v", bad, err)
		}
	}
}

func TestPathPrefixSlashIsCatchAll(t *testing.T) {
	p := writeTempConfig(t, strings.Replace(tunnelA, "local_port: 9101", "local_port: 9101\n    path_prefix: /", 1))
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Tunnels[0].PathPrefix != "" {
		t.Fatalf("path_prefix = %q, want empty (catch-all)", cfg.Tunnels[0].PathPrefix)
	}
}

func TestEmptyMainConfigRejected(t *testing.T) {
	for _, body := range []string{"", "  \n\n"} {
		p := writeTempConfig(t, body)
		if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "is empty") {
			t.Fatalf("body %q: expected empty config error, got %v", body, err)
		}
	}
}

func TestTunnelsDirFileShape(t *testing.T) {
	cases := map[string]string{
		"empty file":     "",
		"no tunnels key": "foo: 1\n",
		"two documents":  "tunnels: []\n---\ntunnels: []\n",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			p := writeTempConfig(t, "tunnels: []")
			writeTunnelsD(t, p, "x.yaml", body)
			if _, err := Load(p); err == nil {
				t.Fatalf("accepted %q", body)
			}
		})
	}
}

func TestTunnelsDirUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any dir")
	}
	p := writeTempConfig(t, "tunnels: []")
	dir := filepath.Join(filepath.Dir(p), TunnelsDirName)
	writeTunnelsD(t, p, "a.yaml", tunnelA)
	if err := os.Chmod(dir, 0o000); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o755)
	if _, err := Load(p); err == nil {
		t.Fatal("an unreadable tunnels.d loaded as empty")
	}
}

func TestDiscoveryRules(t *testing.T) {
	p := writeTempConfig(t, `
discovery:
  - suffix: .example.com
    kube_context: ctx-wide
  - suffix: Staging.Example.com.
    kube_context: ctx-staging
tunnels: []
`)
	cfg, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Discovery[1].Suffix != ".staging.example.com" {
		t.Fatalf("suffix not normalized: %q", cfg.Discovery[1].Suffix)
	}
	cases := map[string]string{
		"a.staging.example.com": "ctx-staging",
		"A.STAGING.example.com": "ctx-staging",
		"b.example.com":         "ctx-wide",
		"staging.example.com":   "ctx-wide",
		"example.com":           "",
		"a.notexample.com":      "",
	}
	for host, want := range cases {
		got := ""
		if r := cfg.DiscoveryFor(host); r != nil {
			got = r.KubeContext
		}
		if got != want {
			t.Errorf("DiscoveryFor(%q) = %q, want %q", host, got, want)
		}
	}
}

func TestDiscoveryValidation(t *testing.T) {
	for name, body := range map[string]string{
		"no context": "discovery:\n  - suffix: .example.com\ntunnels: []\n",
		"no suffix":  "discovery:\n  - kube_context: c\ntunnels: []\n",
		"bad suffix": "discovery:\n  - suffix: .exa mple.com\n    kube_context: c\ntunnels: []\n",
		"duplicate":  "discovery:\n  - suffix: .example.com\n    kube_context: c\n  - suffix: example.com\n    kube_context: d\ntunnels: []\n",
	} {
		cfg, err := Load(writeTempConfig(t, body))
		if err != nil {
			t.Errorf("%s: a bad discovery rule must not fail the load: %v", name, err)
			continue
		}
		if cfg.ValidateDiscovery() == nil {
			t.Errorf("%s: expected a discovery error", name)
		}
	}
}
