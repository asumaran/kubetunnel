package doctor

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/asumaran/kubetunnel/internal/config"
	"github.com/asumaran/kubetunnel/internal/control"
	"github.com/asumaran/kubetunnel/internal/hostsfile"
	"github.com/asumaran/kubetunnel/internal/supervisor"
)

type fakeDaemon struct {
	info    control.InfoResponse
	tunnels []supervisor.Status
	err     error
}

func (f *fakeDaemon) Info() (*control.InfoResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &f.info, nil
}

func (f *fakeDaemon) Status() (*control.StatusResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &control.StatusResponse{Tunnels: f.tunnels}, nil
}

const altHosts = "/tmp/alt/hosts"

func block(lines ...string) string {
	return "127.0.0.1\tlocalhost\n" + hostsfile.BeginMarker + "\n" + strings.Join(lines, "\n") + "\n" + hostsfile.EndMarker + "\n"
}

type world struct {
	daemon      *fakeDaemon
	hosts       string
	front       Probe
	system      Probe
	systemAddrs []string
	frontCalled bool
}

func newWorld() *world {
	return &world{
		daemon: &fakeDaemon{info: control.InfoResponse{
			ConfigPath: "/tmp/alt/config.yaml", TunnelsDir: "/tmp/alt/tunnels.d",
			HostsFile: altHosts, AllowFile: "/tmp/alt/allow", ListenAddr: "127.0.0.1:18444",
			Allowlist: control.AllowlistInfo{Valid: true, Suffixes: []string{".example.test"}},
		}},
		hosts:  block(),
		front:  Probe{Status: 200, RemoteIP: "127.0.0.1", BodyPrefix: "<html>ok"},
		system: Probe{Error: "dial tcp: lookup a.example.test: no such host"},
	}
}

func (w *world) running(name string) {
	w.daemon.tunnels = append(w.daemon.tunnels, supervisor.Status{
		Name: name, Hostname: "a.example.test", State: supervisor.StateRunning, LocalPort: 41000,
		KubeContext: "ctx", Namespace: "ns", Target: "svc/a", RemotePort: 80,
	})
}

func (w *world) run(t *testing.T, arg string) *Report {
	t.Helper()
	deps := Deps{
		Daemon:       w.daemon,
		LookupSystem: func(context.Context, string) ([]string, error) { return w.systemAddrs, nil },
		LookupPublic: func(context.Context, string) ([]string, error) { return []string{"203.0.113.7"}, nil },
		ReadFile: func(p string) ([]byte, error) {
			if p != w.daemon.info.HostsFile && w.daemon.err == nil {
				t.Fatalf("read %s, not the daemon's hosts file", p)
			}
			return []byte(w.hosts), nil
		},
		VPNs: func(context.Context) ([]VPN, error) {
			return []VPN{{Name: "Corp", Status: "Disconnected"}}, nil
		},
		Probe: func(_ context.Context, rawURL, dial string) Probe {
			if dial != "" {
				w.frontCalled = true
				if dial != "127.0.0.1:18444" {
					t.Fatalf("front probe dialed %s", dial)
				}
				p := w.front
				p.URL, p.ConnectAddr = rawURL, dial
				return p
			}
			p := w.system
			p.URL = rawURL
			return p
		},
		LoadConfig: func(string) (*config.Config, error) {
			return &config.Config{Discovery: []config.DiscoveryRule{{Suffix: ".example.test", KubeContext: "ctx"}}}, nil
		},
		CLI: CLI{Socket: "/tmp/alt/kt.sock"},
	}
	r, err := Run(context.Background(), deps, arg)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func expect(t *testing.T, r *Report, verdict string, nextHas ...string) {
	t.Helper()
	if r.Verdict != verdict {
		t.Fatalf("verdict = %s (%s), want %s", r.Verdict, r.Reason, verdict)
	}
	next := strings.Join(r.Next, "\n")
	for _, n := range nextHas {
		if !strings.Contains(next, n) {
			t.Fatalf("next %q lacks %q", r.Next, n)
		}
	}
}

func TestNotTunneled(t *testing.T) {
	w := newWorld()
	r := w.run(t, "https://A.example.test/x?y=1")
	expect(t, r, NotTunneled, "tunnelctl --socket /tmp/alt/kt.sock open 'https://a.example.test/x?y=1'")
	if r.Host != "a.example.test" || r.Discovery == nil || r.Discovery.KubeContext != "ctx" {
		t.Fatalf("report = %+v", r)
	}
	if r.FrontProbe != nil || w.frontCalled {
		t.Fatal("front probe ran without a tunnel")
	}
	if r.Resolution.Public.Addrs[0] != "203.0.113.7" || r.VPNs[0].Name != "Corp" {
		t.Fatalf("facts = %+v %+v", r.Resolution, r.VPNs)
	}
}

func TestSuffixNotAllowed(t *testing.T) {
	w := newWorld()
	w.daemon.info.Allowlist.Suffixes = []string{".other.test"}
	r := w.run(t, "a.example.test")
	expect(t, r, SuffixNotAllowed, "sudo tunnelctl allow-suffix .example.test --file /tmp/alt/allow", "open https://a.example.test/")

	// A running tunnel whose host cannot be mapped is the same problem.
	w.running("a")
	expect(t, w.run(t, "a.example.test"), SuffixNotAllowed, "allow-suffix .example.test")
}

func TestDaemonDown(t *testing.T) {
	w := newWorld()
	w.daemon.err = errors.New("dial unix /tmp/alt/kt.sock: connect: no such file")
	r := w.run(t, "a.example.test")
	expect(t, r, DaemonDown)
	if len(r.Next) != 0 {
		t.Fatalf("alternate daemon got kickstart advice: %v", r.Next)
	}
	if r.HostsEntry.File != hostsfile.DefaultPath {
		t.Fatalf("with the daemon down the default hosts file is read, got %s", r.HostsEntry.File)
	}
}

func TestStaleHostsEntry(t *testing.T) {
	w := newWorld()
	w.hosts = block("127.0.0.1\ta.example.test")
	expect(t, w.run(t, "a.example.test"), StaleHostsEntry, "open https://a.example.test/")

	// A line outside the block pointing elsewhere beats a running tunnel.
	w = newWorld()
	w.running("a")
	w.hosts = "10.1.2.3 a.example.test\n" + block("127.0.0.1\ta.example.test")
	r := w.run(t, "a.example.test")
	expect(t, r, StaleHostsEntry)
	if r.HostsEntry.State != "in_block" || r.HostsEntry.Addr != "10.1.2.3" || len(r.HostsEntry.Entries) != 2 {
		t.Fatalf("hosts entry = %+v", r.HostsEntry)
	}
}

func TestTunnelStates(t *testing.T) {
	w := newWorld()
	w.hosts = block("127.0.0.1\ta.example.test")
	w.running("a")
	w.daemon.tunnels[0].State = supervisor.StateBackoff
	w.daemon.tunnels[0].LastError = "connection refused"
	expect(t, w.run(t, "a.example.test"), TunnelNotReady, "logs --tail 50 --filter tunnel:a")

	w.daemon.tunnels[0].State = supervisor.StateAuthRequired
	expect(t, w.run(t, "a.example.test"), AuthRequired, "tunnelctl --socket /tmp/alt/kt.sock resume")

	w.daemon.tunnels[0].State = supervisor.StateFailing
	w.daemon.tunnels[0].LastError = `error from server (NotFound): namespaces "pr-1" not found`
	expect(t, w.run(t, "a.example.test"), TargetGone, "close a.example.test", "open https://a.example.test/")
}

func TestHostsEntryMissing(t *testing.T) {
	w := newWorld()
	w.running("a")
	expect(t, w.run(t, "a.example.test"), TunnelNotReady, "reload")
}

func TestFrontErrors(t *testing.T) {
	for body, want := range map[string]string{
		"unknown host \"a.example.test\"": TunnelNotReady,
		"no tunnel for a.example.test/x":  NotTunneled,
	} {
		w := newWorld()
		w.running("a")
		w.hosts = block("127.0.0.1\ta.example.test")
		w.front = Probe{Status: 404, RemoteIP: "127.0.0.1", BodyPrefix: body}
		expect(t, w.run(t, "a.example.test"), want)
	}
	w := newWorld()
	w.running("a")
	w.hosts = block("127.0.0.1\ta.example.test")
	w.front = Probe{Error: "dial tcp 127.0.0.1:18444: connect: connection refused"}
	expect(t, w.run(t, "a.example.test"), TunnelNotReady)
}

func TestTunneledOKAlternateHostsFile(t *testing.T) {
	w := newWorld()
	w.running("a")
	w.hosts = block("127.0.0.1\ta.example.test")
	// The system probe goes to the public address: irrelevant with an
	// alternate hosts file, which the system does not read.
	w.system = Probe{Status: 404, RemoteIP: "203.0.113.7", Via: "1.1 lb"}
	r := w.run(t, "a.example.test")
	expect(t, r, TunneledOK)
	if r.FrontProbe == nil || r.FrontProbe.ConnectAddr != "127.0.0.1:18444" || r.SystemProbe.RemoteIP != "203.0.113.7" {
		t.Fatalf("probes = %+v %+v", r.FrontProbe, r.SystemProbe)
	}
}

func TestEtcHostsNeedsSystemProbe(t *testing.T) {
	w := newWorld()
	w.daemon.info.HostsFile = hostsfile.DefaultPath
	w.running("a")
	w.hosts = block("127.0.0.1\ta.example.test")
	w.system = Probe{Status: 404, RemoteIP: "203.0.113.7"}
	expect(t, w.run(t, "a.example.test"), NotTunneled, "dscacheutil -flushcache")

	w.system = Probe{Status: 200, RemoteIP: "127.0.0.1"}
	expect(t, w.run(t, "a.example.test"), TunneledOK)
}

func TestParseTarget(t *testing.T) {
	for in, want := range map[string]string{
		"a.example.test":                   "https://a.example.test/",
		"http://A.Example.Test:8080/p?q=1": "https://a.example.test/p?q=1",
		"https://a.example.test./x":        "https://a.example.test/x",
		"https://a.example.test/a%20b":     "https://a.example.test/a%20b",
	} {
		_, got, err := ParseTarget(in)
		if err != nil || got != want {
			t.Errorf("ParseTarget(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "https://", "a b.example.test", "https://-x.example.test"} {
		if _, _, err := ParseTarget(bad); err == nil {
			t.Errorf("ParseTarget(%q) accepted", bad)
		}
	}
}

func TestParseScutil(t *testing.T) {
	out := `Available network connection services in the current set (*=enabled):
* (Disconnected)   0A1B2C3D-0000-0000-0000-000000000001 VPN (com.example.vpn) "Corp VPN"          [VPN/com.example.vpn]
* (Connected)      0A1B2C3D-0000-0000-0000-000000000002 VPN (io.tailscale.ipn.macsys) "Tailscale"  [VPN/io.tailscale.ipn.macsys]
`
	v := ParseScutil(out)
	if len(v) != 2 || v[0].Name != "Corp VPN" || v[0].Status != "Disconnected" || v[1].Status != "Connected" ||
		v[1].Type != "VPN (io.tailscale.ipn.macsys)" {
		t.Fatalf("vpns = %+v", v)
	}
}

func TestNextCommandsAreQuoted(t *testing.T) {
	c := CLI{Socket: "/tmp/alt dir/kt.sock"}
	got := c.Open("https://a.example.test/p?x=1&y=it's", "--group", "pr-1")
	want := `tunnelctl --socket '/tmp/alt dir/kt.sock' open 'https://a.example.test/p?x=1&y=it'\''s' --group pr-1`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if c.AllowSuffix("example.test", "") != "" {
		t.Fatal("a two-label host must not suggest a one-label suffix")
	}
	if got := (CLI{}).AllowSuffix("a.example.test", "/tmp/my allow"); got != "sudo tunnelctl allow-suffix .example.test --file '/tmp/my allow'" {
		t.Fatalf("allow = %s", got)
	}
}

// A tunnel that recovered keeps no stale "not found": Running wins.
func TestRunningTunnelIsNotTargetGone(t *testing.T) {
	w := newWorld()
	w.hosts = block("127.0.0.1\ta.example.test")
	w.running("a")
	w.daemon.tunnels[0].LastError = `kubectl exited: exit status 1: Error from server (NotFound): services "a" not found`
	expect(t, w.run(t, "a.example.test"), TunneledOK)
}

func TestAuthRequiredSuggestsLogin(t *testing.T) {
	w := newWorld()
	w.hosts = block("127.0.0.1\ta.example.test")
	w.running("a")
	w.daemon.tunnels[0].State = supervisor.StateAuthRequired
	login := "cloud-cli auth login && tunnelctl resume"
	deps := func(sock string) Deps {
		return Deps{
			Daemon:       w.daemon,
			LookupSystem: func(context.Context, string) ([]string, error) { return nil, nil },
			ReadFile:     func(string) ([]byte, error) { return []byte(w.hosts), nil },
			LoadConfig: func(string) (*config.Config, error) {
				return &config.Config{Notifications: config.NotificationsConfig{OnAuthRequiredClick: login}}, nil
			},
			CLI: CLI{Socket: sock},
		}
	}
	r, err := Run(context.Background(), deps(DefaultSocket), "a.example.test")
	if err != nil {
		t.Fatal(err)
	}
	if r.Verdict != AuthRequired || len(r.Next) != 1 || r.Next[0] != login {
		t.Fatalf("default socket: verdict %s next %q", r.Verdict, r.Next)
	}
	// An alternate daemon needs its own resume after the login.
	r, _ = Run(context.Background(), deps("/tmp/alt/kt.sock"), "a.example.test")
	if len(r.Next) != 2 || r.Next[0] != login || r.Next[1] != "tunnelctl --socket /tmp/alt/kt.sock resume" {
		t.Fatalf("alt socket: next %q", r.Next)
	}
	// Without a configured command: the reason says how, next resumes.
	login = ""
	r, _ = Run(context.Background(), deps(DefaultSocket), "a.example.test")
	if len(r.Next) != 1 || r.Next[0] != "tunnelctl resume" || !strings.Contains(r.Reason, "on_auth_required_click") {
		t.Fatalf("no login: next %q reason %q", r.Next, r.Reason)
	}
}
