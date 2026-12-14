package tunnelops

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/asumaran/kubetunnel/internal/config"
	"github.com/asumaran/kubetunnel/internal/control"
	"github.com/asumaran/kubetunnel/internal/dnsname"
	"github.com/asumaran/kubetunnel/internal/doctor"
)

// Close actions.
const (
	ActionClosed  = "closed"
	ActionPartial = "partial"
	ActionNotOpen = "not_open"
)

// CloseOptions: exactly one of Host and Group.
type CloseOptions struct {
	Host  string
	Group string
}

// Removed is a tunnel close took out of a tunnels.d file.
type Removed struct {
	Name     string `json:"name"`
	Hostname string `json:"hostname"`
	File     string `json:"file"`
}

// Kept is a tunnel close did not touch.
type Kept struct {
	Name   string `json:"name"`
	Source string `json:"source"`
	Reason string `json:"reason"`
}

// HostCheck says whether a closed host is still in the daemon's hosts file.
type HostCheck struct {
	Hostname string `json:"hostname"`
	Present  bool   `json:"present"`
	State    string `json:"state"`
	Reason   string `json:"reason,omitempty"`
}

// CloseResult is what close reports.
type CloseResult struct {
	Host         string                  `json:"host,omitempty"`
	Group        string                  `json:"group,omitempty"`
	Action       string                  `json:"action"`
	Removed      []Removed               `json:"removed"`
	DeletedFiles []string                `json:"deleted_files"`
	EditedFiles  []string                `json:"edited_files"`
	Kept         []Kept                  `json:"kept"`
	Reload       *control.ReloadResponse `json:"reload,omitempty"`
	Hosts        []HostCheck             `json:"hosts"`
	Next         []string                `json:"next"`
	Error        string                  `json:"error,omitempty"`
	ExitCode     int                     `json:"exit_code"`
}

func (r *CloseResult) fail(code int, format string, args ...any) *CloseResult {
	r.Error = fmt.Sprintf(format, args...)
	if r.Action == "" {
		r.Action = ActionError
	}
	r.ExitCode = code
	return r
}

type edit struct {
	path string
	prev []byte
	next []config.Tunnel // nil: delete the file
}

// Close removes a host's (or a group's) tunnels from tunnels.d, reloads and
// checks the hosts file. Tunnels from the main config are never touched.
func Close(ctx context.Context, deps Deps, opts CloseOptions) *CloseResult {
	r := &CloseResult{Removed: []Removed{}, DeletedFiles: []string{}, EditedFiles: []string{},
		Kept: []Kept{}, Hosts: []HostCheck{}, Next: []string{}}
	if (opts.Host == "") == (opts.Group == "") {
		return r.fail(ExitError, "give a host or --group, not both")
	}
	if opts.Host != "" {
		host, _, err := doctor.ParseTarget(opts.Host)
		if err != nil {
			return r.fail(ExitError, "%v", err)
		}
		r.Host = host
	} else {
		if err := ValidGroup(opts.Group); err != nil {
			return r.fail(ExitError, "%v", err)
		}
		r.Group = opts.Group
	}
	info, err := deps.Daemon.Info()
	if err != nil {
		r.Next = append(r.Next, deps.CLI.Kickstart()...)
		return r.fail(ExitError, "daemon unreachable: %v", err)
	}
	dir := info.TunnelsDir
	unlock, err := lockDir(dir)
	if err != nil {
		return r.fail(ExitError, "%v", err)
	}
	defer unlock()
	cfg, err := config.Load(info.ConfigPath)
	if err != nil {
		return r.fail(ExitError, "%v", err)
	}

	var edits []edit
	hosts := map[string]bool{}
	if r.Group != "" {
		path := groupPath(dir, r.Group)
		tunnels, prev, err := readGroup(path)
		if err != nil {
			return r.fail(ExitError, "%v", err)
		}
		if prev == nil {
			r.Action = ActionNotOpen
			return r
		}
		// Hosts that keep tunnels elsewhere: say so (they stay served).
		defer func() {
			if r.Error != "" {
				return
			}
			for h := range hosts {
				for _, t := range tunnelsFor(cfg, h) {
					if t.Source != path && filepath.Dir(t.Source) != dir {
						r.Kept = append(r.Kept, Kept{Name: t.Name, Source: t.Source,
							Reason: "comes from the main config; close never edits it, remove the block by hand"})
					}
				}
			}
			if len(r.Kept) > 0 && r.Action == ActionClosed {
				r.Action, r.ExitCode = ActionPartial, ExitNotReady
			}
		}()
		for _, t := range tunnels {
			r.Removed = append(r.Removed, Removed{Name: t.Name, Hostname: dnsname.Normalize(t.Hostname), File: path})
			hosts[dnsname.Normalize(t.Hostname)] = true
		}
		edits = append(edits, edit{path: path, prev: prev})
	} else {
		hosts[r.Host] = true
		files := map[string]bool{}
		for _, t := range tunnelsFor(cfg, r.Host) {
			if filepath.Dir(t.Source) == dir {
				files[t.Source] = true
				continue
			}
			r.Kept = append(r.Kept, Kept{Name: t.Name, Source: t.Source,
				Reason: "comes from the main config; close never edits it, remove the block by hand"})
		}
		paths := make([]string, 0, len(files))
		for p := range files {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		for _, p := range paths {
			tunnels, prev, err := readGroup(p)
			if err != nil {
				return r.fail(ExitError, "%v", err)
			}
			var rest []config.Tunnel
			for _, t := range tunnels {
				if dnsname.Normalize(t.Hostname) == r.Host {
					r.Removed = append(r.Removed, Removed{Name: t.Name, Hostname: r.Host, File: p})
					continue
				}
				rest = append(rest, t)
			}
			edits = append(edits, edit{path: p, prev: prev, next: rest})
		}
		if len(edits) == 0 {
			if len(r.Kept) > 0 {
				r.Action = ActionPartial
				r.ExitCode = ExitNotReady
				return r
			}
			// Nothing to remove; a line left by an earlier close may remain.
			r.Action = ActionNotOpen
			e := doctor.ReadHostsEntry(deps.ReadFile, info.HostsFile, r.Host)
			c := HostCheck{Hostname: r.Host, State: e.State, Present: e.State != "none"}
			switch {
			case e.Error != "":
				c.State, c.Reason = "unknown", "could not read "+info.HostsFile+": "+e.Error
			case c.Present:
				c.Reason = "no tunnel serves it but the hosts file still maps it (`tunnelctl reload` removes it when allowed, otherwise sudo tunnelctl install)"
			}
			r.Hosts = append(r.Hosts, c)
			if c.Present || e.Error != "" {
				r.Action, r.ExitCode = ActionPartial, ExitNotReady
			}
			return r
		}
	}

	undo := func() {
		var failed []string
		for _, e := range edits {
			if err := restore(e.path, e.prev); err != nil {
				failed = append(failed, fmt.Sprintf("%s: %v", e.path, err))
			}
		}
		r.Removed, r.DeletedFiles, r.EditedFiles = []Removed{}, []string{}, []string{}
		if len(failed) > 0 {
			r.Next = append(r.Next, "restore by hand, the rollback failed for: "+strings.Join(failed, "; "))
		}
	}
	for _, e := range edits {
		if len(e.next) == 0 {
			if err := os.Remove(e.path); err != nil {
				undo()
				return r.fail(ExitError, "remove %s: %v", e.path, err)
			}
			r.DeletedFiles = append(r.DeletedFiles, e.path)
			continue
		}
		data, err := encodeGroup(e.next)
		if err == nil {
			err = writeAtomic(e.path, data)
		}
		if err != nil {
			undo()
			return r.fail(ExitError, "write %s: %v", e.path, err)
		}
		r.EditedFiles = append(r.EditedFiles, e.path)
	}
	after, err := config.Load(info.ConfigPath)
	if err != nil {
		undo()
		return r.fail(ExitError, "the config does not validate after the edit (files restored): %v", err)
	}
	reload, err := deps.Daemon.Reload()
	if err != nil {
		undo()
		note := "files restored"
		// The daemon may have applied the edit before failing or timing
		// out: reload again so it follows the restored files.
		if _, rerr := deps.Daemon.Reload(); rerr != nil {
			note += "; the compensating reload failed too: " + rerr.Error()
			r.Next = append(r.Next, deps.CLI.Status(), deps.CLI.Reload())
		}
		return r.fail(ExitError, "reload failed (%s): %v", note, err)
	}
	r.Reload = reload
	unlock()

	// Check the hosts file for every host that no longer has a tunnel.
	stale := map[string]bool{}
	for _, h := range reload.Hosts.Stale {
		stale[h] = true
	}
	names := make([]string, 0, len(hosts))
	for h := range hosts {
		names = append(names, h)
	}
	sort.Strings(names)
	r.Action = ActionClosed
	for _, h := range names {
		if len(tunnelsFor(after, h)) > 0 {
			continue // still served (main config or another file)
		}
		e := doctor.ReadHostsEntry(deps.ReadFile, info.HostsFile, h)
		c := HostCheck{Hostname: h, State: e.State, Present: e.State != "none"}
		switch {
		case e.Error != "":
			c.State, c.Reason = "unknown", "could not read "+info.HostsFile+": "+e.Error
		case e.State == "outside_block":
			c.Reason = "the line is outside the kubetunnel block; remove it by hand"
		case e.State == "in_block" && stale[h]:
			c.Reason = "outside the allowlist, so the daemon leaves it (sudo tunnelctl install rewrites the block)"
		case e.State == "in_block" && reload.Hosts.Error != "":
			c.Reason = "the daemon could not write the hosts file: " + reload.Hosts.Error
		case e.State == "in_block" && !reload.Hosts.Managed:
			c.Reason = "no usable allowlist, so the daemon does not edit the hosts file"
		}
		r.Hosts = append(r.Hosts, c)
		if c.Present || e.Error != "" {
			r.Action = ActionPartial
		}
	}
	if len(r.Kept) > 0 {
		r.Action = ActionPartial
	}
	if r.Action == ActionPartial {
		r.ExitCode = ExitNotReady
	}
	return r
}
