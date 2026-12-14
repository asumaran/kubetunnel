package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"strings"

	"github.com/asumaran/kubetunnel/internal/config"
	"github.com/asumaran/kubetunnel/internal/doctor"
	"github.com/asumaran/kubetunnel/internal/tunnelops"
	"github.com/spf13/cobra"
)

// exitCode ends the process with a specific status after the command has
// printed its own result.
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

const defaultPublicResolver = "1.1.1.1:53"

func cli() doctor.CLI { return doctor.CLI{Socket: socketPath} }

func doctorDeps(resolver string) doctor.Deps {
	d := doctor.Deps{
		Daemon:         client(),
		LookupSystem:   doctor.LookupSystem,
		LookupPublic:   doctor.PublicLookup(resolver),
		PublicResolver: resolver,
		ReadFile:       os.ReadFile,
		Probe:          doctor.HTTPProbe,
		LoadConfig:     config.Load,
		ConfigPath:     configPath,
		CLI:            cli(),
	}
	if runtime.GOOS == "darwin" {
		d.VPNs = doctor.ListVPNs
	}
	return d
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt)
}

func doctorCmd() *cobra.Command {
	var (
		jsonOut  bool
		resolver string
	)
	c := &cobra.Command{
		Use:   "doctor <url|host>",
		Short: "Diagnose whether a URL goes through kubetunnel (read-only)",
		Long: `Diagnose whether a URL reaches its service through kubetunnel. Read-only.

Reports the system and public DNS answers, the host's entry in the daemon's
hosts file, whether its suffix is allowlisted, its tunnels and their state,
the VPNs from scutil, and two HTTPS probes: front_probe (straight to the
daemon's listen address with the host as SNI) and system_probe (normal
resolution). Closes with a verdict and the commands to run next:

  tunneled_ok         the host is served through its tunnel
  tunnel_not_ready    a tunnel exists but is not Running, or the front fails
  auth_required       the kube context's credentials are rejected
  stale_hosts_entry   the hosts file maps the host somewhere it should not
  not_tunneled        no tunnel serves the host (or the system bypasses it)
  suffix_not_allowed  the daemon may not map this host (allow-suffix)
  daemon_down         the daemon does not answer
  target_gone         the namespace or Service behind a tunnel is gone

Exit status: 0 for tunneled_ok, 2 for any other verdict, 1 on error.`,
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := signalContext()
			defer cancel()
			rep, err := doctor.Run(ctx, doctorDeps(resolver), args[0])
			if err != nil {
				return err
			}
			if jsonOut {
				if err := printJSON(rep); err != nil {
					return err
				}
			} else {
				printDoctor(rep)
			}
			if rep.Verdict != doctor.TunneledOK {
				return exitCode(2)
			}
			return nil
		},
	}
	c.Flags().BoolVar(&jsonOut, "json", false, "print the full report as JSON")
	c.Flags().StringVar(&resolver, "public-resolver", defaultPublicResolver, "DNS server (host:port) for the public lookup")
	return c
}

func printDoctor(r *doctor.Report) {
	w := func(k, format string, args ...any) { fmt.Printf("%-10s %s\n", k, fmt.Sprintf(format, args...)) }
	w("host", "%s", r.URL)
	if r.Daemon.Reachable {
		w("daemon", "up (socket %s, front %s)", r.Daemon.Socket, r.Daemon.ListenAddr)
	} else {
		w("daemon", "DOWN: %s", r.Daemon.Error)
	}
	he := r.HostsEntry
	switch {
	case he.Error != "":
		w("hosts", "%s: %s", he.File, he.Error)
	case he.State == "none":
		w("hosts", "%s: no entry", he.File)
	default:
		w("hosts", "%s: %s -> %s", he.File, he.State, he.Addr)
	}
	if r.Allowlist.Allowed {
		w("allowlist", "allowed (%s)", r.Allowlist.MatchedSuffix)
	} else {
		reason := ""
		if !r.Allowlist.Valid {
			reason = " (" + r.Allowlist.Reason + ")"
		}
		w("allowlist", "not allowed in %s%s", r.Allowlist.File, reason)
	}
	if r.Discovery != nil {
		w("discovery", "%s -> %s", r.Discovery.Suffix, r.Discovery.KubeContext)
	}
	if len(r.Tunnels) == 0 {
		w("tunnels", "none")
	}
	for _, t := range r.Tunnels {
		line := fmt.Sprintf("%s %s :%d -> %s/%s:%d", t.Name, t.State, t.LocalPort, t.Namespace, t.Target, t.RemotePort)
		if t.PathPrefix != "" {
			line = t.PathPrefix + " " + line
		}
		if t.LastError != "" {
			line += " (" + t.LastError + ")"
		}
		w("tunnel", "%s", line)
	}
	w("dns", "system %s; public %s", lookupText(r.Resolution.System), lookupText(r.Resolution.Public))
	for _, v := range r.VPNs {
		w("vpn", "%s: %s", v.Name, v.Status)
	}
	if r.FrontProbe != nil {
		w("front", "%s", probeText(r.FrontProbe))
	}
	if r.SystemProbe != nil {
		w("system", "%s", probeText(r.SystemProbe))
	}
	w("verdict", "%s: %s", r.Verdict, r.Reason)
	for _, n := range r.Next {
		w("next", "%s", n)
	}
}

func lookupText(l doctor.Lookup) string {
	if l.Error != "" && len(l.Addrs) == 0 {
		return "error (" + l.Error + ")"
	}
	return strings.Join(l.Addrs, ",")
}

func probeText(p *doctor.Probe) string {
	if p.Status == 0 {
		return fmt.Sprintf("error: %s", p.Error)
	}
	s := fmt.Sprintf("%d from %s, %d bytes", p.Status, p.RemoteIP, p.Size)
	if p.Server != "" {
		s += ", server=" + p.Server
	}
	if p.Via != "" {
		s += ", via=" + p.Via
	}
	if p.Location != "" {
		s += ", location=" + p.Location
	}
	if !p.TLSVerified {
		s += ", tls unverified"
	}
	return s
}

func opsDeps() tunnelops.Deps {
	return tunnelops.Deps{
		Daemon:   client(),
		ReadFile: os.ReadFile,
		CLI:      cli(),
		Doctor: func(ctx context.Context, rawURL string) (*doctor.Report, error) {
			return doctor.Run(ctx, doctorDeps(defaultPublicResolver), rawURL)
		},
	}
}

func openCmd() *cobra.Command {
	var (
		opts    tunnelops.OpenOptions
		jsonOut bool
	)
	c := &cobra.Command{
		Use:   "open <url>",
		Short: "Discover the Service behind a URL and tunnel it (no sudo when the suffix is allowed)",
		Long: `Open the tunnels for a URL's host, end to end:

  1. check the host's suffix is in the daemon's allowlist (else exit 4 with
     the sudo command that allows it);
  2. pick the kube context (--context, or the longest matching suffix in the
     config's discovery: list);
  3. discover the route with kubectl get -o json, in this order:
     VirtualService, HTTPRoute, Ingress (--service/--port skip this);
  4. build one tunnel per backend (path_prefix per path, strip_prefix for a
     prefix rewrite to "/"), on free local ports;
  5. write tunnels.d/<group>.yaml (default group: the hostname with dashes),
     reload, wait for Running and verify with doctor.

Routing it cannot translate (regex or exact paths, weights, header matches,
redirects, a Service without selector) ends with exit 3 and a "manual" block
holding the object found; nothing is written. Opening a host that is already
open reports its state. The main config is never edited.

Exit status: 0 opened (or already open) and verified, or a dry run; 1 error;
2 written but not verified; 3 manual; 4 suffix not allowed.`,
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := signalContext()
			defer cancel()
			opts.URL = args[0]
			opts.ConfigPath = configPath
			opts.JSON = jsonOut
			r := tunnelops.Open(ctx, opsDeps(), opts)
			if jsonOut {
				if err := printJSON(r); err != nil {
					return err
				}
			} else {
				printOpen(r)
			}
			if r.ExitCode != 0 {
				return exitCode(r.ExitCode)
			}
			return nil
		},
	}
	c.Flags().StringVar(&opts.Group, "group", "", "tunnels.d file to write, without .yaml (default: the hostname with dashes); several hosts may share one")
	c.Flags().StringVar(&opts.Context, "context", "", "kube context (default: from the config's discovery: rules)")
	c.Flags().StringVar(&opts.Namespace, "namespace", "", "search only this namespace (required with --service)")
	c.Flags().StringVar(&opts.Service, "service", "", "skip discovery: tunnel the whole host to this Service")
	c.Flags().IntVar(&opts.Port, "port", 0, "Service port for --service")
	c.Flags().BoolVar(&opts.DryRun, "dry-run", false, "discover and print the tunnels without writing anything")
	c.Flags().DurationVar(&opts.Wait, "wait", tunnelops.DefaultWait, "how long to wait for the tunnels to be Running")
	c.Flags().BoolVar(&jsonOut, "json", false, "print the result as JSON")
	return c
}

func printOpen(r *tunnelops.OpenResult) {
	switch r.Action {
	case tunnelops.ActionOpened:
		fmt.Printf("✓ opened %s in %s\n", r.Host, r.File)
	case tunnelops.ActionAlreadyOpen:
		fmt.Printf("%s is already open", r.Host)
		if r.File != "" {
			fmt.Printf(" (%s)", r.File)
		}
		fmt.Println()
	case tunnelops.ActionDryRun:
		fmt.Printf("dry run for %s: would write %s\n", r.Host, r.File)
	}
	if r.KubeContext != "" {
		fmt.Printf("  context  %s (%s)\n", r.KubeContext, r.ContextSource)
	}
	for _, rt := range r.Routes {
		fmt.Printf("  route    %s %s/%s\n", rt.Kind, rt.Namespace, rt.Name)
	}
	for _, t := range r.Tunnels {
		prefix := t.PathPrefix
		if prefix == "" {
			prefix = "/"
		}
		line := fmt.Sprintf("  tunnel   %s  %s -> %s/%s:%d  local :%d", t.Name, prefix, t.Namespace, t.Target, t.RemotePort, t.LocalPort)
		if t.StripPrefix != "" {
			line += "  strip " + t.StripPrefix
		}
		fmt.Println(line)
	}
	for _, s := range r.States {
		line := fmt.Sprintf("  state    %s %s", s.Name, s.State)
		if s.LastError != "" {
			line += " (" + s.LastError + ")"
		}
		fmt.Println(line)
	}
	for _, m := range r.Manual {
		fmt.Printf("  manual   %s %s/%s %s: %s\n", m.Kind, m.Namespace, m.Name, m.Rule, m.Reason)
	}
	for _, n := range r.Notes {
		fmt.Printf("  note     %s\n", n)
	}
	if !r.SuffixAllowed && r.Fix != "" {
		fmt.Printf("  allow    %s\n", r.Fix)
	}
	if r.Verdict != "" {
		reason := ""
		if r.Doctor != nil {
			reason = ": " + r.Doctor.Reason
		}
		fmt.Printf("  verdict  %s%s\n", r.Verdict, reason)
	}
	for _, n := range r.Next {
		fmt.Printf("  next     %s\n", n)
	}
	if r.Error != "" {
		fmt.Fprintln(os.Stderr, "error:", r.Error)
	}
}

func closeCmd() *cobra.Command {
	var (
		opts    tunnelops.CloseOptions
		jsonOut bool
	)
	c := &cobra.Command{
		Use:   "close <host> | --group <name>",
		Short: "Remove a host's tunnels (or a group's file) from tunnels.d and reload",
		Long: `Remove the tunnels of a host from tunnels.d (deleting a file left empty),
or with --group delete tunnels.d/<name>.yaml; then reload and check that the
host left the daemon's hosts file. Tunnels from the main config are never
touched: close lists them under "kept".

Exit status: 0 closed (or nothing was open); 1 error; 2 something remains
(a main-config tunnel, or a hosts line the daemon may not remove).`,
		Args:          cobra.MaximumNArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				opts.Host = args[0]
			}
			ctx, cancel := signalContext()
			defer cancel()
			r := tunnelops.Close(ctx, opsDeps(), opts)
			if jsonOut {
				if err := printJSON(r); err != nil {
					return err
				}
			} else {
				printClose(r)
			}
			if r.ExitCode != 0 {
				return exitCode(r.ExitCode)
			}
			return nil
		},
	}
	c.Flags().StringVar(&opts.Group, "group", "", "delete this tunnels.d group file instead of one host")
	c.Flags().BoolVar(&jsonOut, "json", false, "print the result as JSON")
	return c
}

func printClose(r *tunnelops.CloseResult) {
	what := r.Host
	if r.Group != "" {
		what = "group " + r.Group
	}
	switch r.Action {
	case tunnelops.ActionNotOpen:
		fmt.Printf("%s is not open in tunnels.d\n", what)
	case tunnelops.ActionClosed:
		fmt.Printf("✓ closed %s\n", what)
	case tunnelops.ActionPartial:
		fmt.Printf("closed %s partly\n", what)
	}
	for _, t := range r.Removed {
		fmt.Printf("  removed  %s (%s)\n", t.Name, t.File)
	}
	for _, f := range r.DeletedFiles {
		fmt.Printf("  deleted  %s\n", f)
	}
	for _, k := range r.Kept {
		fmt.Printf("  kept     %s (%s): %s\n", k.Name, k.Source, k.Reason)
	}
	for _, h := range r.Hosts {
		if h.Present || h.State == "unknown" {
			fmt.Printf("  hosts    %s still %s: %s\n", h.Hostname, h.State, h.Reason)
		} else {
			fmt.Printf("  hosts    %s gone\n", h.Hostname)
		}
	}
	for _, n := range r.Next {
		fmt.Printf("  next     %s\n", n)
	}
	if r.Error != "" {
		fmt.Fprintln(os.Stderr, "error:", r.Error)
	}
}
