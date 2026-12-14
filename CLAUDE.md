# CLAUDE.md: kubetunnel

Operating the tool (install, add a tunnel, diagnose, update) is documented in
[`AGENTS.md`](./AGENTS.md). Read that first; it applies to any agent. This
file only adds notes for working on kubetunnel's own code.

## When the user asks to "update" / "install" / "reinstall" kubetunnel

Act immediately. Do not over-explain first. Pick the scenario and run the single
command. Verify with `tunnelctl status` afterward.

### Scenario A — code changed (no new/renamed tunnel hostname). The common case.

From the repo root:

```
./scripts/update.sh
```

That rebuilds both binaries, installs them to `/usr/local/bin`, and restarts the
daemon with `launchctl kickstart -k system/dev.kubetunnel` (in-place restart; the
daemon re-reads config and re-issues certs on boot). This is the canonical update
path.

With the sudoers snippet installed (see below), `update.sh` runs end-to-end with
no password prompt, so an agent can run it directly. The script picks its
restart branch from the presence of the LaunchDaemon plist (not
`sudo launchctl print`), so the non-interactive sudo path works reliably.

### Scenario B — config change that adds or renames a tunnel hostname.

With the hostname's suffix in the allowlist (`tunnelctl allow-suffix --list`),
this needs nothing beyond `tunnelctl reload`: the daemon issues the cert and
updates the `/etc/hosts` block on reload, and again on startup after
`update.sh`. Only a hostname outside every allowed suffix still needs

```
sudo tunnelctl install
```

or, better, a one-time `sudo tunnelctl allow-suffix <.suffix>` followed by
`tunnelctl reload`.

## Making it fully automatable (one-time per machine)

Check whether the sudoers snippet is already installed:

```
ls /etc/sudoers.d/kubetunnel-dev
```

Without it the `sudo` steps prompt for a password, and an agent session has no
TTY to type it, so the command fails. Install the snippet ONCE:

```
./scripts/install-sudoers.sh
```

It writes a `visudo`-validated `/etc/sudoers.d/kubetunnel-dev` whitelisting
exactly the commands `update.sh` needs (the two binary `install`s plus
`launchctl kickstart/bootout/bootstrap` for `system/dev.kubetunnel`). After this,
`./scripts/update.sh` runs end-to-end with no password.

## If you are blocked by sudo (no sudoers snippet, no TTY)

Do not retry sudo in a loop. Hand the user exactly ONE command to paste at the
prompt (the `!` prefix runs it in-session so the output lands in the conversation):

```
! ./scripts/update.sh
```

Then continue once it returns.

## Critical gotcha — do NOT use `tunnelctl install` for code updates

For code/logic changes use `update.sh` (which uses `kickstart -k`). Do NOT use
`tunnelctl install` to apply a code change: `install` does `bootout` + `bootstrap`,
and if the CURRENTLY INSTALLED `tunnelctl` predates the bootstrap-retry fix
(`63e6b10`), the async bootout race leaves the daemon dead (no socket, no process,
`Could not find service "dev.kubetunnel"`). Recovery is:

```
sudo launchctl bootstrap system /Library/LaunchDaemons/dev.kubetunnel.plist
```

`tunnelctl install` is only for first install or hostnames outside the allowlist
(Scenario B), and only after the installed binary has the retry fix.

## Knowing the installed "version" (git commit)

There is no explicit version (no `--version` flag, no `version` subcommand, no
ldflags). Go embeds VCS info at build time, so the installed commit is
recoverable when the binary was built from a clean checkout. The two binaries —
`kubetunneld` (daemon) and `tunnelctl` (CLI client, talks to the daemon over
`/var/run/kubetunnel.sock`) — are built together by `update.sh` from the same
module, so they should always share a commit; nothing enforces it, and they can
drift if installed separately (that is what broke things once: new daemon, old
`tunnelctl`).

```
go version -m /usr/local/bin/kubetunneld | awk '/vcs.revision/{print $2}'
go version -m /usr/local/bin/tunnelctl   | awk '/vcs.revision/{print $2}'
```

Also useful from `go version -m`: `vcs.time` (commit date) and `vcs.modified`
(`true` means a dirty build with uncommitted changes). No `vcs.*` lines at all
means the binary was built from a worktree with uncommitted changes or with
`-buildvcs=false`. Compare both binaries and the working tree
(`git rev-parse HEAD`) to confirm everything is in sync.

## Before merging code

```
go build ./... && go vet ./... && go test ./...
```

Then `./scripts/update.sh` on the maintainer's machine and `tunnelctl status`:
every tunnel `Running` / `OK`. If a tunnel is `FAIL`/`Starting` in a loop, read
its logs: `tunnelctl logs --tail 200 --filter 'tunnel:<name>'`. A common cause is
missing `pods/portforward` RBAC/IAM permission in the target namespace — check
with `kubectl auth can-i create pods/portforward -n <namespace>`.
