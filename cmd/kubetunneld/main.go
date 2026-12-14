package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/asumaran/kubetunnel/internal/allowlist"
	"github.com/asumaran/kubetunnel/internal/certs"
	"github.com/asumaran/kubetunnel/internal/config"
	"github.com/asumaran/kubetunnel/internal/control"
	"github.com/asumaran/kubetunnel/internal/hostsfile"
	"github.com/asumaran/kubetunnel/internal/logging"
	"github.com/asumaran/kubetunnel/internal/notify"
	"github.com/asumaran/kubetunnel/internal/proxy"
	"github.com/asumaran/kubetunnel/internal/supervisor"
)

type daemon struct {
	mu         sync.RWMutex
	configPath string
	hostsFile  string
	allowFile  string
	// certDir, listenAddr and socket are fixed at startup: the listeners
	// are bound once, and a cert_dir edited in the user-writable config must
	// not steer where root writes before a restart.
	certDir    string
	listenAddr string
	socket     string
	cfg        *config.Config
	allow      *allowlist.List
	logger     *logging.Logger
	sup        *supervisor.Supervisor
	prx        *proxy.Server
	ctrl       *control.Server
	loader     *certs.Loader
	shutdown   context.CancelFunc

	// reloadMu serializes Reload: /reload and SIGHUP can arrive together.
	reloadMu sync.Mutex
	// issueCert and flushDNS are swapped in tests.
	issueCert func(certDir, ownerRef, hostname string) (*tls.Certificate, bool, error)
	flushDNS  func()
}

func (d *daemon) Config() *config.Config             { d.mu.RLock(); defer d.mu.RUnlock(); return d.cfg }
func (d *daemon) Supervisor() *supervisor.Supervisor { return d.sup }
func (d *daemon) Logger() *logging.Logger            { return d.logger }

func (d *daemon) Notify(n notify.Notification) error {
	err := notify.Send(n)
	if err != nil {
		d.logger.Daemon("warn", "", "notify_failed", err.Error(), nil)
	}
	return err
}

// notice turns a supervisor notice into a desktop notification, attaching
// the click action the config defines for it.
func (d *daemon) notice(n supervisor.Notice) {
	out := notify.Notification{Title: n.Title, Message: n.Message}
	if n.Kind == supervisor.NoticeAuthRequired {
		out.OnClick = d.Config().Notifications.OnAuthRequiredClick
		if out.OnClick != "" && notify.TerminalNotifier() != "" {
			out.Message += " Click to log in."
		}
	}
	_ = d.Notify(out)
}

func (d *daemon) NotifyTest() error {
	n := notify.Notification{
		Title:   "kubetunnel: test notification",
		Message: "This is how you will be told when tunnels pause for a login.",
	}
	if tn := notify.TerminalNotifier(); tn != "" {
		n.Message += " Click to test the click action."
		n.OnClick = tn + ` -title "kubetunnel" -message "The click action works." -group kubetunnel-click`
	}
	return d.Notify(n)
}

func (d *daemon) ResumeAuth() int {
	n := d.sup.ResumeAuth()
	d.logger.Daemon("info", "", "auth_resume", "resuming tunnels paused for credentials",
		map[string]any{"contexts": n})
	return n
}

func (d *daemon) Shutdown() {
	if d.shutdown != nil {
		d.shutdown()
	}
}

func main() {
	var (
		configPath = flag.String("config", "", "path to config.yaml (required)")
		hostsFile  = flag.String("hosts-file", hostsfile.DefaultPath, "hosts file whose kubetunnel block the daemon keeps in sync on reload")
		allowFile  = flag.String("allow-file", allowlist.DefaultPath, "root-owned list of hostname suffixes the daemon may add to the hosts file")
	)
	flag.Parse()
	if *configPath == "" {
		fmt.Fprintln(os.Stderr, "--config is required")
		os.Exit(2)
	}
	// /info advertises these paths to tunnelctl, which runs elsewhere.
	for _, p := range []*string{configPath, hostsFile, allowFile} {
		if abs, err := filepath.Abs(*p); err == nil {
			*p = abs
		}
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	logger, err := logging.New(logging.Options{
		Dir:        cfg.Logging.Dir,
		MaxSizeMB:  cfg.Logging.MaxSizeMB,
		MaxFiles:   cfg.Logging.MaxFiles,
		MaxAgeDays: cfg.Logging.MaxAgeDays,
		Compress:   cfg.Logging.Compress,
	})
	if err != nil {
		log.Fatalf("logger: %v", err)
	}
	logger.Daemon("info", "", "startup", "kubetunneld starting",
		map[string]any{"config": *configPath, "tunnels": len(cfg.Tunnels),
			"hosts_file": *hostsFile, "allow_file": *allowFile})

	ctx, cancel := context.WithCancel(context.Background())
	d := &daemon{
		configPath: *configPath,
		hostsFile:  *hostsFile,
		allowFile:  *allowFile,
		certDir:    cfg.TLS.CertDir,
		listenAddr: cfg.TLS.ListenAddr,
		socket:     cfg.Control.Socket,
		cfg:        cfg,
		logger:     logger,
		loader:     certs.NewLoader(),
		shutdown:   cancel,
		issueCert:  certs.Issue,
		flushDNS:   flushDNSCache,
	}

	// Certs: load or generate one per distinct hostname (tunnels that share a
	// hostname via path_prefix share its certificate).
	certsRes := d.syncCerts(cfg)

	// Supervisor.
	d.sup = supervisor.New(logger, supervisor.KubectlExecer{Env: cfg.Environment})
	sup := d.sup

	// Proxy.
	d.prx = proxy.New(cfg.TLS.ListenAddr, logger, sup, d.loader)
	prx := d.prx
	if err := prx.Update(cfg.Tunnels); err != nil {
		log.Fatalf("proxy update: %v", err)
	}

	// Hosts file: a write failure is logged, never fatal.
	if hr := d.syncHosts(cfg, certsRes); len(hr.Skipped) > 0 {
		names := make([]string, 0, len(hr.Skipped))
		for _, s := range hr.Skipped {
			names = append(names, s.Hostname)
		}
		logger.Daemon("warn", "", "hosts_skipped", "hostnames not in the hosts file and not allowed",
			map[string]any{"hostnames": names, "allowlist": hr.Managed})
	}

	sup.SetNotifier(d.notice)

	// Control server.
	ctrl := control.NewServer(d, cfg.Control.Socket)
	d.ctrl = ctrl
	if err := ctrl.Start(); err != nil {
		log.Fatalf("control server: %v", err)
	}
	logger.Daemon("info", "", "control_ready", "control socket listening",
		map[string]any{"socket": cfg.Control.Socket})

	// Supervisor start.
	if err := sup.Start(ctx, cfg); err != nil {
		log.Fatalf("supervisor start: %v", err)
	}

	// Proxy start in background.
	go func() {
		logger.Daemon("info", "", "proxy_start", "TLS proxy listening",
			map[string]any{"addr": cfg.TLS.ListenAddr})
		if err := prx.Start(); err != nil {
			logger.Daemon("error", "", "proxy_exit", err.Error(), nil)
		}
	}()

	// SIGHUP → reload.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		for sig := range sigCh {
			switch sig {
			case syscall.SIGHUP:
				if _, err := d.Reload(); err != nil {
					logger.Daemon("error", "", "reload_failed", err.Error(), nil)
				}
			case syscall.SIGINT, syscall.SIGTERM:
				logger.Daemon("info", "", "signal", fmt.Sprintf("received %s", sig), nil)
				cancel()
				return
			}
		}
	}()

	<-ctx.Done()
	logger.Daemon("info", "", "shutdown", "shutting down", nil)
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	_ = prx.Shutdown(shutdownCtx)
	sup.Stop()
	ctrl.Stop()
	logger.Daemon("info", "", "shutdown_complete", "bye", nil)
}
