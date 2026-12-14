package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/asumaran/kubetunnel/internal/allowlist"
	"github.com/asumaran/kubetunnel/internal/certs"
	"github.com/asumaran/kubetunnel/internal/config"
	"github.com/asumaran/kubetunnel/internal/control"
	"github.com/asumaran/kubetunnel/internal/hostsfile"
	"github.com/asumaran/kubetunnel/internal/logging"
	"github.com/asumaran/kubetunnel/internal/tui"
	"github.com/spf13/cobra"
)

const defaultSocket = "/var/run/kubetunnel.sock"

var (
	configPath string
	socketPath string
)

func main() {
	root := &cobra.Command{
		Use:   "tunnelctl",
		Short: "Control kubetunneld — manage kubectl port-forward tunnels with a local HTTPS reverse proxy.",
	}
	root.PersistentFlags().StringVar(&configPath, "config", defaultConfigPath(), "config file")
	root.PersistentFlags().StringVar(&socketPath, "socket", defaultSocket, "daemon control socket")

	root.AddCommand(statusCmd())
	root.AddCommand(logsCmd())
	root.AddCommand(dashboardCmd())
	root.AddCommand(restartCmd())
	root.AddCommand(reloadCmd())
	root.AddCommand(shutdownCmd())
	root.AddCommand(notifyTestCmd())
	root.AddCommand(resumeCmd())
	root.AddCommand(certInstallCmd())
	root.AddCommand(installCmd())
	root.AddCommand(uninstallCmd())
	root.AddCommand(debugCmd())
	root.AddCommand(allowSuffixCmd())
	root.AddCommand(doctorCmd())
	root.AddCommand(openCmd())
	root.AddCommand(closeCmd())

	if err := root.Execute(); err != nil {
		var code exitCode
		if errors.As(err, &code) {
			os.Exit(int(code))
		}
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func defaultConfigPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "kubetunnel", "config.yaml")
}

func client() *control.Client { return control.NewClient(socketPath) }

func statusCmd() *cobra.Command {
	var jsonOut bool
	c := &cobra.Command{
		Use:   "status",
		Short: "Show tunnel status",
		RunE: func(cmd *cobra.Command, args []string) error {
			resp, err := client().Status()
			if err != nil {
				return fmt.Errorf("daemon unreachable: %w", err)
			}
			if jsonOut {
				return printJSON(resp)
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "NAME\tSTATE\tUPTIME\tRESTARTS\tHEALTH\tHOSTNAME\tLOCAL\tTARGET")
			for _, t := range resp.Tunnels {
				health := "OK"
				if !t.HealthOK {
					health = "FAIL"
				}
				uptime := t.Uptime
				if uptime == "" {
					uptime = "—"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\t:%d\t%s\n",
					t.Name, t.State, uptime, t.Restarts, health, t.Route(), t.LocalPort, t.InternalTarget())
			}
			return w.Flush()
		},
	}
	c.Flags().BoolVar(&jsonOut, "json", false, "print the daemon's status response as JSON (includes each tunnel's source file)")
	return c
}

func statErr(path string) error {
	_, err := os.Lstat(path)
	return err
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false) // keep "&&" in fix commands readable
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func logsCmd() *cobra.Command {
	var (
		name    string
		filter  string
		tail    int
		follow  bool
		jsonOut bool
	)
	c := &cobra.Command{
		Use:   "logs",
		Short: "Show tunnel logs",
		Long:  "Show logs. Supports DSL filters (e.g. 'level:error AND tunnel:api').",
		RunE: func(cmd *cobra.Command, args []string) error {
			cli := client()
			if !follow {
				resp, err := cli.Logs(name, filter, tail)
				if err != nil {
					return err
				}
				for _, e := range resp.Entries {
					printEntry(e, jsonOut)
				}
				return nil
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ch, err := cli.StreamLogs(ctx, name, filter)
			if err != nil {
				return err
			}
			for e := range ch {
				printEntry(e, jsonOut)
			}
			return nil
		},
	}
	c.Flags().StringVar(&name, "name", "", "tunnel name (default: all)")
	c.Flags().StringVar(&filter, "filter", "", "DSL filter")
	c.Flags().IntVar(&tail, "tail", 200, "number of entries")
	c.Flags().BoolVarP(&follow, "follow", "f", false, "follow new entries")
	c.Flags().BoolVar(&jsonOut, "json", false, "JSON output")
	return c
}

func printEntry(e logging.Entry, asJSON bool) {
	if asJSON {
		data, _ := json.Marshal(e)
		fmt.Println(string(data))
		return
	}
	ts := e.Time.Local().Format("15:04:05")
	level := strings.ToUpper(e.Level)
	if level == "" {
		level = "    "
	}
	tname := e.Tunnel
	if tname == "" {
		tname = "-"
	}
	fmt.Printf("%s %-5s [%s] %s %s\n", ts, level, tname, e.Event, e.Msg)
}

func dashboardCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "dashboard",
		Short: "Launch the TUI dashboard",
		RunE: func(cmd *cobra.Command, args []string) error {
			return tui.Run(socketPath)
		},
	}
}

func restartCmd() *cobra.Command {
	var name string
	c := &cobra.Command{
		Use:   "restart",
		Short: "Restart a tunnel",
		RunE: func(cmd *cobra.Command, args []string) error {
			if name == "" {
				return fmt.Errorf("--name required")
			}
			return client().Restart(name)
		},
	}
	c.Flags().StringVar(&name, "name", "", "tunnel name")
	return c
}

func reloadCmd() *cobra.Command {
	var jsonOut bool
	c := &cobra.Command{
		Use:   "reload",
		Short: "Hot-reload config: tunnels, routes, certificates and the hosts file",
		Long: `Re-read the config (and tunnels.d) and apply it without restarting
unchanged tunnels. New hostnames get a certificate, and, when their suffix is in
the root-owned allowlist (see allow-suffix), an entry in the hosts file.
Hostnames removed from the config leave the hosts file when their suffix is
allowed; the daemon never adds nor removes any other entry (those show as
"stale" until sudo tunnelctl install). Without an allowlist the hosts file is
left alone.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			resp, err := client().Reload()
			if err != nil {
				return err
			}
			if jsonOut {
				return printJSON(resp)
			}
			printReload(resp)
			return nil
		},
	}
	c.Flags().BoolVar(&jsonOut, "json", false, "print the daemon's reload response as JSON")
	return c
}

func printReload(r *control.ReloadResponse) {
	fmt.Println("✓ config reloaded")
	for _, h := range r.Certs.Issued {
		fmt.Printf("  cert    + %s\n", h)
	}
	for _, e := range r.Certs.Errors {
		fmt.Printf("  cert    ! %s: %s\n", e.Hostname, e.Error)
	}
	for _, h := range r.Hosts.Added {
		fmt.Printf("  hosts   + %s\n", h)
	}
	for _, h := range r.Hosts.Removed {
		fmt.Printf("  hosts   - %s\n", h)
	}
	for _, h := range r.Hosts.Stale {
		fmt.Printf("  hosts   stale %s: no longer configured, outside the allowlist (sudo tunnelctl install removes it)\n", h)
	}
	for _, s := range r.Hosts.Skipped {
		fmt.Printf("  hosts   skipped %s: %s\n", s.Hostname, s.Reason)
		if s.Fix != "" {
			fmt.Printf("          fix: %s\n", s.Fix)
		}
	}
	if r.Hosts.Error != "" {
		fmt.Printf("  hosts   ! %s: %s\n", r.Hosts.File, r.Hosts.Error)
	}
}

func shutdownCmd() *cobra.Command {
	var yes bool
	c := &cobra.Command{
		Use:   "shutdown",
		Short: "Stop the daemon and every tunnel; launchd does not relaunch it",
		Long: `Stop the daemon and every tunnel. The daemon exits cleanly, so launchd
does NOT relaunch it: start it again with
  sudo launchctl kickstart system/dev.kubetunnel
To apply config changes use "tunnelctl reload" instead.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !yes {
				return fmt.Errorf("refusing to shut down without --yes: this stops every tunnel and launchd does not relaunch the daemon (use `tunnelctl reload` to apply config changes)")
			}
			return client().Shutdown()
		},
	}
	c.Flags().BoolVar(&yes, "yes", false, "confirm stopping the daemon")
	return c
}

func allowSuffixCmd() *cobra.Command {
	var (
		file   string
		list   bool
		remove bool
	)
	c := &cobra.Command{
		Use:   "allow-suffix [.suffix]",
		Short: "Let the daemon add hostnames under a suffix to the hosts file on reload (requires sudo)",
		Long: `Manage the root-owned allowlist of hostname suffixes. The daemon adds a
config hostname to the hosts file on reload only when it ends with one of
these suffixes (".example.com" allows "a.example.com", not "example.com").
Nothing restarts: the daemon re-reads the file on every reload.

  sudo tunnelctl allow-suffix .example.com
  sudo tunnelctl allow-suffix --remove .example.com
  tunnelctl allow-suffix --list`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if list {
				// Judge the file as the daemon will: the installed daemon
				// runs as root, so only root may own the default file. A
				// custom --file is for a daemon run as this user.
				trusted := os.Geteuid()
				if file == allowlist.DefaultPath {
					trusted = 0
				}
				l := allowlist.LoadAs(file, trusted)
				if !l.Valid {
					fmt.Printf("%s: ignored by the daemon (%s)\n", file, l.Reason)
					if file == allowlist.DefaultPath && !os.IsNotExist(statErr(file)) {
						fmt.Println("  repair it with: sudo tunnelctl allow-suffix <.suffix> (rewrites it root-owned, mode 0644)")
					}
					return nil
				}
				for _, s := range l.Suffixes {
					fmt.Println(s)
				}
				return nil
			}
			if len(args) != 1 {
				return fmt.Errorf("give a suffix, e.g. tunnelctl allow-suffix .example.com (or --list)")
			}
			suffix, err := allowlist.NormalizeSuffix(args[0])
			if err != nil {
				return err
			}
			if file == allowlist.DefaultPath && os.Geteuid() != 0 {
				verb := "allow-suffix"
				if remove {
					verb += " --remove"
				}
				return fmt.Errorf("must run as root: sudo tunnelctl %s %s", verb, suffix)
			}
			current, err := allowlist.ReadForEdit(file)
			if err != nil {
				return err
			}
			next := make([]string, 0, len(current)+1)
			found := false
			for _, s := range current {
				if s == suffix {
					found = true
					if remove {
						continue
					}
				}
				next = append(next, s)
			}
			switch {
			case remove && !found:
				fmt.Printf("%s was not in %s\n", suffix, file)
				return nil
			case !remove && found:
				// Rewrite anyway: this is also how a file with the wrong
				// owner or mode (which the daemon ignores) gets repaired.
				fmt.Printf("%s is already in %s; rewriting the file\n", suffix, file)
			case !remove:
				next = append(next, suffix)
			}
			if file == allowlist.DefaultPath && os.Geteuid() == 0 {
				// The directory must be root's too, or its owner could
				// swap the file.
				dir := filepath.Dir(file)
				if err := os.MkdirAll(dir, 0o755); err != nil {
					return err
				}
				if err := os.Lchown(dir, 0, 0); err != nil {
					return err
				}
				if err := os.Chmod(dir, 0o755); err != nil {
					return err
				}
			}
			if err := allowlist.Write(file, next); err != nil {
				return fmt.Errorf("write %s: %w", file, err)
			}
			if remove {
				fmt.Printf("✓ removed %s from %s\n", suffix, file)
			} else {
				fmt.Printf("✓ allowed %s in %s\n", suffix, file)
			}
			fmt.Println("  apply it with: tunnelctl reload")
			return nil
		},
	}
	c.Flags().StringVar(&file, "file", allowlist.DefaultPath, "allowlist file (must match the daemon's --allow-file)")
	c.Flags().BoolVar(&list, "list", false, "print the allowed suffixes (no root needed)")
	c.Flags().BoolVar(&remove, "remove", false, "remove the suffix instead of adding it")
	return c
}

func resumeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "resume",
		Short: "Retry now the tunnels paused for rejected credentials (after logging in again)",
		RunE: func(cmd *cobra.Command, args []string) error {
			return client().Resume()
		},
	}
}

func notifyTestCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "notify-test",
		Short: "Ask the daemon to post a test desktop notification",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := client().NotifyTest(); err != nil {
				return err
			}
			fmt.Println("notification sent")
			return nil
		},
	}
}

func certInstallCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "cert-install",
		Short: "Install the local CA (runs `mkcert -install`) and generate certs for configured hostnames",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := certs.Install(); err != nil {
				return fmt.Errorf("mkcert -install: %w", err)
			}
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			for _, hostname := range cfg.HostnameList() {
				certPath, keyPath, err := certs.EnsureCert(cfg.TLS.CertDir, hostname)
				if err != nil {
					fmt.Printf("! %s: %v\n", hostname, err)
					continue
				}
				fmt.Printf("✓ %s\n  cert: %s\n  key:  %s\n", hostname, certPath, keyPath)
			}
			return nil
		},
	}
}

func installCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "install",
		Short: "Install /etc/hosts entries and the LaunchDaemon plist (requires sudo)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			if os.Geteuid() != 0 {
				return fmt.Errorf("must run as root: sudo tunnelctl install")
			}
			if err := hostsfile.Install("", cfg.HostnameList()); err != nil {
				return fmt.Errorf("install /etc/hosts: %w", err)
			}
			fmt.Println("✓ /etc/hosts updated")
			if err := installPlist(configPath); err != nil {
				return fmt.Errorf("install plist: %w", err)
			}
			fmt.Println("✓ LaunchDaemon installed — kubetunneld is running")
			return nil
		},
	}
}

func uninstallCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "uninstall",
		Short: "Remove /etc/hosts entries and the LaunchDaemon plist (requires sudo)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if os.Geteuid() != 0 {
				return fmt.Errorf("must run as root: sudo tunnelctl uninstall")
			}
			if err := uninstallPlist(); err != nil {
				fmt.Printf("! plist: %v\n", err)
			} else {
				fmt.Println("✓ LaunchDaemon removed")
			}
			if err := hostsfile.Uninstall(""); err != nil {
				return fmt.Errorf("remove /etc/hosts entries: %w", err)
			}
			fmt.Println("✓ /etc/hosts cleaned")
			return nil
		},
	}
}

func debugCmd() *cobra.Command {
	var name string
	c := &cobra.Command{
		Use:   "debug",
		Short: "Dump diagnostic info for a tunnel",
		RunE: func(cmd *cobra.Command, args []string) error {
			if name == "" {
				return fmt.Errorf("--name required")
			}
			fmt.Printf("# Debug dump for %s (%s)\n\n", name, time.Now().Format(time.RFC3339))
			// Minimal implementation: pull status + recent entries via client.
			st, err := client().Status()
			if err != nil {
				return err
			}
			for _, t := range st.Tunnels {
				if t.Name != name {
					continue
				}
				data, _ := json.MarshalIndent(t, "", "  ")
				fmt.Println(string(data))
			}
			logs, err := client().Logs(name, "", 500)
			if err != nil {
				return err
			}
			fmt.Println("\n## Recent log entries")
			for _, e := range logs.Entries {
				printEntry(e, false)
			}
			return nil
		},
	}
	c.Flags().StringVar(&name, "name", "", "tunnel name")
	return c
}
