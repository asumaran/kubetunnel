package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/asumaran/kubetunnel/internal/control"
	"github.com/asumaran/kubetunnel/internal/doctor"
	"github.com/asumaran/kubetunnel/internal/tunnelops"
)

// fakeKubectl answers discovery for shop.example.test: a VirtualService
// that sends /api (rewritten to /) to one Service and the rest to another.
type fakeKubectl struct{}

func (fakeKubectl) Run(_ context.Context, args ...string) ([]byte, error) {
	joined := strings.Join(args, " ")
	switch {
	case strings.Contains(joined, "get virtualservices"):
		return []byte(`{"items":[{"metadata":{"name":"shop","namespace":"web"},"spec":{
			"hosts":["shop.example.test","plain.example.test"],"gateways":["istio-system/public"],
			"http":[
				{"match":[{"uri":{"prefix":"/api/"}}],"rewrite":{"uri":"/"},"route":[{"destination":{"host":"api","port":{"number":8080}}}]},
				{"route":[{"destination":{"host":"frontend"}}]}
			]}}]}`), nil
	case strings.Contains(joined, "get service api "):
		return []byte(`{"spec":{"selector":{"app":"api"},"ports":[{"port":8080}]}}`), nil
	case strings.Contains(joined, "get service frontend "):
		return []byte(`{"spec":{"selector":{"app":"web"},"ports":[{"name":"http","port":80}]}}`), nil
	}
	return []byte(`{"items":[]}`), nil
}

// agentEnv is the in-process daemon of reload_test.go behind a real control
// socket, with deps for open, close and doctor aimed at it.
type agentEnv struct {
	*env
	sock string
	deps tunnelops.Deps
}

func newAgentEnv(t *testing.T) *agentEnv {
	t.Helper()
	e := newEnv(t, tunnelYAML("base", "base.example.test", 39001), ".example.test\n")
	// Unix socket paths are short on macOS; t.TempDir may be too long.
	sockDir, err := os.MkdirTemp("/tmp", "kt-agent-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "kt.sock")
	e.d.socket = sock
	e.d.listenAddr = "127.0.0.1:18444"
	srv := control.NewServer(e.d, sock)
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Stop)
	cli := control.NewClient(sock)
	a := &agentEnv{env: e, sock: sock}
	ddeps := doctor.Deps{
		Daemon:   cli,
		ReadFile: os.ReadFile,
		// The proxy is not listening in this harness: stand in for the
		// front, and check doctor aims at the daemon's listen address.
		Probe: func(_ context.Context, rawURL, dial string) doctor.Probe {
			if dial == "" {
				return doctor.Probe{URL: rawURL, Error: "no such host"}
			}
			if dial != "127.0.0.1:18444" {
				t.Errorf("front probe dialed %s", dial)
			}
			return doctor.Probe{URL: rawURL, ConnectAddr: dial, Status: 200, RemoteIP: "127.0.0.1"}
		},
		CLI: doctor.CLI{Socket: sock},
	}
	a.deps = tunnelops.Deps{
		Daemon:   cli,
		Kubectl:  fakeKubectl{},
		PortFree: func(int) bool { return true },
		ReadFile: os.ReadFile,
		CLI:      doctor.CLI{Socket: sock},
		Poll:     50 * time.Millisecond,
		Doctor: func(ctx context.Context, rawURL string) (*doctor.Report, error) {
			return doctor.Run(ctx, ddeps, rawURL)
		},
	}
	return a
}

func (a *agentEnv) open(t *testing.T, opts tunnelops.OpenOptions) *tunnelops.OpenResult {
	t.Helper()
	if opts.Wait == 0 {
		opts.Wait = 5 * time.Second
	}
	if opts.Context == "" {
		opts.Context = "ctx"
	}
	return tunnelops.Open(context.Background(), a.deps, opts)
}

func TestOpenAndCloseEndToEnd(t *testing.T) {
	a := newAgentEnv(t)
	tdir := filepath.Join(a.dir, "tunnels.d")

	// Dry run: discovery and the tunnels, nothing written.
	r := a.open(t, tunnelops.OpenOptions{URL: "https://shop.example.test/api/x", DryRun: true})
	if r.ExitCode != 0 || r.Action != tunnelops.ActionDryRun || len(r.Tunnels) != 2 {
		t.Fatalf("dry run = %+v", r)
	}
	if _, err := os.Stat(tdir); !os.IsNotExist(err) {
		t.Fatalf("dry run created %s", tdir)
	}

	// Open for real.
	r = a.open(t, tunnelops.OpenOptions{URL: "https://shop.example.test/api/x"})
	if r.ExitCode != 0 || r.Action != tunnelops.ActionOpened || r.Verdict != doctor.TunneledOK {
		t.Fatalf("open = %+v (error %q, doctor %+v)", r, r.Error, r.Doctor)
	}
	file := filepath.Join(tdir, "shop-example-test.yaml")
	if r.File != file {
		t.Fatalf("file = %s", r.File)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"name: shop-example-test-api", "path_prefix: /api", "strip_prefix: /api",
		"target: svc/api", "remote_port: 8080", "name: shop-example-test-root", "target: svc/frontend",
		"remote_port: 80", "kube_context: ctx", "local_port: 41000", "local_port: 41001"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("%s lacks %q:\n%s", file, want, data)
		}
	}
	if !strings.Contains(a.hosts(t), "127.0.0.1\tshop.example.test\n") {
		t.Fatalf("hosts file:\n%s", a.hosts(t))
	}
	if strings.Join(r.Reload.Hosts.Added, ",") != "shop.example.test" {
		t.Fatalf("reload = %+v", r.Reload.Hosts)
	}
	for _, s := range r.States {
		if s.State != "Running" {
			t.Fatalf("states = %+v", r.States)
		}
	}

	// Idempotent.
	r = a.open(t, tunnelops.OpenOptions{URL: "shop.example.test"})
	if r.ExitCode != 0 || r.Action != tunnelops.ActionAlreadyOpen || r.Group != "shop-example-test" || len(r.Tunnels) != 2 {
		t.Fatalf("second open = %+v", r)
	}

	// A second host joins the same group file.
	r = a.open(t, tunnelops.OpenOptions{URL: "plain.example.test", Group: "shop-example-test"})
	if r.ExitCode != 0 || r.File != file {
		t.Fatalf("grouped open = %+v (%s)", r, r.Error)
	}

	// Close one host: the file keeps the other.
	c := tunnelops.Close(context.Background(), a.deps, tunnelops.CloseOptions{Host: "shop.example.test"})
	if c.ExitCode != 0 || c.Action != tunnelops.ActionClosed || len(c.Removed) != 2 || len(c.EditedFiles) != 1 {
		t.Fatalf("close = %+v", c)
	}
	if len(c.Hosts) != 1 || c.Hosts[0].Present {
		t.Fatalf("close hosts = %+v", c.Hosts)
	}
	if strings.Contains(a.hosts(t), "shop.example.test") || !strings.Contains(a.hosts(t), "plain.example.test") {
		t.Fatalf("hosts after close:\n%s", a.hosts(t))
	}
	rep, err := a.deps.Doctor(context.Background(), "https://shop.example.test")
	if err != nil || rep.Verdict != doctor.NotTunneled {
		t.Fatalf("doctor after close = %+v %v", rep, err)
	}

	// Close the group: the file goes.
	c = tunnelops.Close(context.Background(), a.deps, tunnelops.CloseOptions{Group: "shop-example-test"})
	if c.ExitCode != 0 || len(c.DeletedFiles) != 1 {
		t.Fatalf("close group = %+v", c)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("group file still there")
	}
	if strings.Contains(a.hosts(t), "plain.example.test") {
		t.Fatalf("hosts after group close:\n%s", a.hosts(t))
	}

	// Closing again is a no-op; the main config is never touched.
	c = tunnelops.Close(context.Background(), a.deps, tunnelops.CloseOptions{Host: "shop.example.test"})
	if c.ExitCode != 0 || c.Action != tunnelops.ActionNotOpen {
		t.Fatalf("close again = %+v", c)
	}
	c = tunnelops.Close(context.Background(), a.deps, tunnelops.CloseOptions{Host: "base.example.test"})
	if c.ExitCode != tunnelops.ExitNotReady || c.Action != tunnelops.ActionPartial || len(c.Kept) != 1 {
		t.Fatalf("close of a main-config host = %+v", c)
	}
}

func TestOpenSuffixNotAllowed(t *testing.T) {
	a := newAgentEnv(t)
	opts := tunnelops.OpenOptions{URL: "https://x.other.test/", Namespace: "web", Service: "frontend", Port: 80, Group: "g"}
	r := a.open(t, opts)
	if r.ExitCode != tunnelops.ExitSuffixNotAllowed || r.Verdict != doctor.SuffixNotAllowed {
		t.Fatalf("open = %+v", r)
	}
	wantFix := "sudo tunnelctl allow-suffix .other.test --file " + a.allowFile
	wantNext := wantFix + " && tunnelctl --socket " + a.sock +
		" open https://x.other.test/ --group g --context ctx --namespace web --service frontend --port 80 --wait 5s"
	if r.Fix != wantFix || len(r.Next) != 1 || r.Next[0] != wantNext {
		t.Fatalf("fix = %q\nnext = %q\nwant %q", r.Fix, r.Next, wantNext)
	}
	if _, err := os.Stat(filepath.Join(a.dir, "tunnels.d")); !os.IsNotExist(err) {
		t.Fatal("tunnels.d written for a disallowed host")
	}

	// Follow the advice: allow the suffix (what the sudo command writes),
	// then the same open succeeds with no reload in between.
	if err := os.WriteFile(a.allowFile, []byte(".example.test\n.other.test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r = a.open(t, opts)
	if r.ExitCode != 0 || r.Action != tunnelops.ActionOpened || r.Verdict != doctor.TunneledOK {
		t.Fatalf("open after allow-suffix = %+v (%s)", r, r.Error)
	}
	if !strings.Contains(a.hosts(t), "127.0.0.1\tx.other.test\n") {
		t.Fatalf("hosts:\n%s", a.hosts(t))
	}
}

func TestOpenManualWritesNothing(t *testing.T) {
	a := newAgentEnv(t)
	a.deps.Kubectl = manualKubectl{}
	r := a.open(t, tunnelops.OpenOptions{URL: "shop.example.test"})
	if r.ExitCode != tunnelops.ExitManual || r.Action != tunnelops.ActionManual || len(r.Manual) != 1 ||
		!strings.Contains(r.Manual[0].Reason, "weights") {
		t.Fatalf("open = %+v", r)
	}
	if _, err := os.Stat(filepath.Join(a.dir, "tunnels.d", "shop-example-test.yaml")); !os.IsNotExist(err) {
		t.Fatal("manual open wrote a file")
	}
}

type manualKubectl struct{}

func (manualKubectl) Run(_ context.Context, args ...string) ([]byte, error) {
	if strings.Contains(strings.Join(args, " "), "get virtualservices") {
		return []byte(`{"items":[{"metadata":{"name":"shop","namespace":"web"},"spec":{"hosts":["shop.example.test"],"gateways":["gw"],
			"http":[{"route":[{"destination":{"host":"a"},"weight":50},{"destination":{"host":"b"},"weight":50}]}]}}]}`), nil
	}
	return []byte(`{"items":[]}`), nil
}

// failingReload makes the daemon refuse the reload.
type failingReload struct{ tunnelops.Daemon }

func (failingReload) Reload() (*control.ReloadResponse, error) {
	return nil, errors.New("daemon returned 500: boom")
}

func TestOpenRestoresFileWhenReloadFails(t *testing.T) {
	a := newAgentEnv(t)
	// One host already in the group file, then a failed reload while
	// adding a second: the file must come back byte for byte.
	if r := a.open(t, tunnelops.OpenOptions{URL: "plain.example.test", Group: "g"}); r.ExitCode != 0 {
		t.Fatalf("open = %+v", r)
	}
	file := filepath.Join(a.dir, "tunnels.d", "g.yaml")
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	a.deps.Daemon = failingReload{a.deps.Daemon}
	r := a.open(t, tunnelops.OpenOptions{URL: "shop.example.test", Group: "g"})
	if r.ExitCode != tunnelops.ExitError || !strings.Contains(r.Error, "file restored") {
		t.Fatalf("open = %+v", r)
	}
	after, _ := os.ReadFile(file)
	if string(after) != string(before) {
		t.Fatalf("file not restored:\n%s\nwas\n%s", after, before)
	}

	// A new group file is removed again.
	r = a.open(t, tunnelops.OpenOptions{URL: "shop.example.test"})
	if r.ExitCode != tunnelops.ExitError {
		t.Fatalf("open = %+v", r)
	}
	if _, err := os.Stat(filepath.Join(a.dir, "tunnels.d", "shop-example-test.yaml")); !os.IsNotExist(err) {
		t.Fatal("new group file left behind after a failed reload")
	}
}

func TestOpenNeedsDaemonUnlessDryRun(t *testing.T) {
	a := newAgentEnv(t)
	a.deps.Daemon = control.NewClient(filepath.Join(a.dir, "missing.sock"))
	r := a.open(t, tunnelops.OpenOptions{URL: "shop.example.test"})
	if r.ExitCode != tunnelops.ExitError || r.Verdict != doctor.DaemonDown {
		t.Fatalf("open = %+v", r)
	}
	r = a.open(t, tunnelops.OpenOptions{URL: "shop.example.test", DryRun: true, ConfigPath: a.cfgPath})
	if r.ExitCode != 0 || len(r.Tunnels) != 2 {
		t.Fatalf("dry run without daemon = %+v (%s)", r, r.Error)
	}
}
