# kubetunnel

A resilient `kubectl port-forward` supervisor with a local HTTPS reverse proxy. It lets you open the **real** staging/internal URL of a remote Kubernetes service directly in your browser — no `localhost:9000` fakery, no IAP login walls, no scripts taped to your shell — while a background daemon keeps the underlying tunnels alive, restarts them when they drop, and gives you a live TUI + structured logs of everything that happens.

macOS only, for now.

## The problem it solves

When you need to access an internal Kubernetes service from outside the cluster, the options usually look like this:

1. **The public URL** (`https://service.staging.internal.example.com`) — but it's fronted by Cloud Armor / IAP / geo-blocks, and from the wrong country or without the right SSO session you get a 403 or a redirect to a login page that never ends.
2. **`kubectl port-forward`** — works, but gives you `http://localhost:9001` instead of the real URL. That:
   - breaks any code that routes or signs URLs by Host header,
   - breaks TLS (no cert for `localhost`),
   - silently dies after a few minutes (auth expiry, pod reschedule, network blip),
   - forces you to babysit a terminal per service.
3. **VPN + /etc/hosts hacks** — fragile, machine-wide, conflicts with corporate VPN.

kubetunnel is option 2 turned into a proper background service, with the missing pieces filled in:

- A **reverse proxy** listens on `127.0.0.1:443` and fronts every port-forward, so you can open `https://service.staging.internal.example.com` in the browser and get the real thing.
- A **local CA** (via [`mkcert`](https://github.com/FiloSottile/mkcert)) issues per-hostname certs trusted by the system keychain, so there are no TLS warnings.
- `/etc/hosts` is rewritten (under a delimited block so it stays idempotent) to point each hostname at `127.0.0.1`.
- A **supervisor** runs one `kubectl port-forward` per tunnel, parses stdout for the readiness line, restarts with exponential backoff, and isolates failures so one dead tunnel never kills the rest.
- Everything is **launchd-managed**, so it survives reboots and crashes.
- A **TUI dashboard** and a `tunnelctl logs` CLI give you a live view with searchable, filterable, structured logs.

The end result: you forget the thing is there until you need to look at it.

## How it works

```mermaid
flowchart TB
    Browser["Browser<br/>opens https://api.staging.example.com"]
    Hosts[/"/etc/hosts hijack<br/>hostname resolves to 127.0.0.1"/]
    Proxy["Local HTTPS reverse proxy on :443<br/>with a mkcert-issued cert the OS trusts"]
    Sup["Supervisor<br/>routes by Host header and keeps<br/>kubectl alive with backoff + health checks"]
    KC["kubectl port-forward<br/>one long-lived process per tunnel"]
    Cluster[("Remote Kubernetes cluster<br/>pods behind IAP / geo-block")]

    Browser -->|"1. DNS"| Hosts
    Hosts -->|"2. 127.0.0.1"| Browser
    Browser -->|"3. HTTPS request"| Proxy
    Proxy -->|"4. pick tunnel"| Sup
    Sup -->|"5. forward to local port"| KC
    KC -->|"6. tunnel via kube API"| Cluster

    style Proxy fill:#7aa2f7,stroke:#3d59a1,color:#1a1b26
```

The trick is two-fold. First, `/etc/hosts` makes the OS believe that the real hostname lives on your own machine, so the browser connects to **127.0.0.1** instead of the internet. Second, a local HTTPS reverse proxy answers on `:443` with a cert the system keychain already trusts (courtesy of [`mkcert`](https://github.com/FiloSottile/mkcert)), looks at the `Host` header to pick the right backend, and hands the request to a `kubectl port-forward` that the supervisor keeps alive 24/7. From the browser's point of view nothing is different; from the pod's point of view the request arrives with the real `Host` header, as if it had come through the production load balancer.

From your perspective, you just open a normal URL in the browser. kubetunnel sits silently in the background, intercepts that traffic before it leaves your machine, and reroutes it through a `kubectl` tunnel to the real pod — so the URL in the address bar, the TLS cert, and the HTTP headers all match what you would see in production. The sequence diagram below zooms in on what happens step by step.

### Request walkthrough

```mermaid
sequenceDiagram
    autonumber
    participant B as Browser
    participant H as /etc/hosts
    participant P as Reverse proxy<br/>(:443, TLS)
    participant S as Supervisor
    participant K as kubectl<br/>port-forward
    participant A as GKE API server
    participant Pod as Remote pod
    participant L as Ring buffer<br/>(logs)
    participant T as tunnelctl / TUI

    B->>H: resolve api.staging.internal.example.com
    H-->>B: 127.0.0.1
    B->>P: TLS ClientHello (SNI = api.staging...)
    P->>P: pick mkcert-issued cert for SNI
    P-->>B: TLS handshake OK
    B->>P: GET /users/42<br/>Host: api.staging.internal.example.com
    P->>S: isReady("api")?
    S-->>P: true
    P->>K: GET /users/42<br/>(preserves Host, adds X-Forwarded-*)
    K->>A: tunneled request over kube API
    A->>Pod: forward to pod:8080
    Pod-->>A: 200 OK + body
    A-->>K: response
    K-->>P: response
    P-->>B: 200 OK + body
    P->>L: access log entry<br/>{status:200, duration_ms:142, ...}
    L-->>T: SSE push (live tail)
```

1. **Name resolution** — the browser asks the OS for the hostname; `/etc/hosts` hijacks it to `127.0.0.1`.
2. **TLS handshake** — the proxy picks the right cert per SNI from the mkcert store, so the browser trusts it with no warning.
3. **Routing** — the proxy looks up the backend by `Host` header. If the tunnel's supervisor state is not `Running` it short-circuits with a friendly `503 + Retry-After`.
4. **Forwarding** — request goes to `127.0.0.1:19001` where `kubectl port-forward` is listening. The proxy keeps the original `Host` and injects `X-Forwarded-Proto: https` and `X-Forwarded-Host` so the pod sees what it would see through Istio.
5. **Tunnel** — `kubectl` pipes the TCP through the GKE API server (authenticated with your kubeconfig) to the target pod's port.
6. **Response** — flows back the same way.
7. **Observability** — the proxy wraps the `ResponseWriter` to record status + bytes + duration, and the supervisor emits lifecycle events. Both land in a per-tunnel in-memory ring buffer that the TUI and `tunnelctl logs -f` subscribe to over SSE. Nothing polls the disk.

### What happens when things break

| Failure | What kubetunnel does |
|---|---|
| `kubectl` exits (pod rescheduled, network blip) | Supervisor catches the exit, logs it, enters **Backoff** for 1→60s (exponential with jitter), then re-spawns. |
| Cloud credentials expire (`gcloud` asks to log in again) | Every tunnel of that kube context enters **AuthRequired** and stops spawning `kubectl`; you get a desktop notification, and clicking it runs `notifications.on_auth_required_click` (e.g. `gcloud auth login && tunnelctl resume`). One tunnel probes every 2 min, so they also resume on their own once you log in. |
| Health-check fails N times in a row (configurable) | Supervisor kills the `kubectl` child and re-spawns from scratch. |
| `kubectl` keeps crashing (>10 restarts / 60s) | Tunnel enters **Failing**, pauses for 5 min, then retries. Other tunnels keep running. |
| A request arrives while a tunnel is reconnecting | Proxy returns a friendly HTML `503 Service Unavailable` with a `Retry-After`. Browser auto-retries and it just works a second later. |
| The daemon itself crashes | launchd relaunches it within ~10 s (throttled). On next start, it re-reads the config, re-issues certs if needed, and resumes. |
| Config changes | `tunnelctl reload` (or `SIGHUP`) — the supervisor diffs tunnels and starts/stops/keeps each one without dropping unrelated connections. New hostnames get their cert and, when their suffix is in the root-owned allowlist, their `/etc/hosts` entry; removed hostnames lose their cert and, under an allowed suffix, their entry. No sudo, no daemon restart. |

The guiding principle: **the daemon never dies because of a bad tunnel**. Every runner has its own goroutine with a `recover()`, every error is logged and bucketed to the offending tunnel, and the proxy keeps serving `503` for dead backends while the healthy ones remain untouched.

## Prerequisites

kubetunnel wraps the `kubectl` access you already have. Before installing, make sure that on this machine:

- `go`, `mkcert` and `kubectl` are installed (`brew install go mkcert kubectl`).
- `kubectl` can reach the target cluster: `kubectl config get-contexts` lists it and `kubectl --context <ctx> get svc -n <namespace>` works. For GKE that means `gcloud auth login` followed by `gcloud container clusters get-credentials <cluster> --region <region> --project <project> --dns-endpoint`. The DNS endpoint needs no VPN and keeps working when the cluster closes its public API server IP; re-running the command on an existing context keeps its name, so the tunnel config does not change.
- You may port-forward in the target namespace: `kubectl --context <ctx> auth can-i create pods/portforward -n <namespace>` answers `yes`.
- The gcloud auth plugin is reachable from launchd's minimal `PATH`. The example config lists the usual Homebrew locations under `environment.path_additions`; adjust if `gcloud info --format='value(installation.sdk_root)'` says otherwise.

## Install

```bash
git clone https://github.com/asumaran/kubetunnel.git ~/Developer/kubetunnel
cd ~/Developer/kubetunnel
./scripts/install.sh
```

The script:
1. Verifies `go`, `mkcert`, and `kubectl` are on `PATH`.
2. Builds `kubetunneld` + `tunnelctl` and installs them under `/usr/local/bin` (via `sudo`; a second `sudo` comes in step 5).
3. Copies `config.example.yaml` → `~/.config/kubetunnel/config.yaml` if you don't have one yet.
4. Runs `mkcert -install` to add its root CA to your system keychain, then issues a cert for every hostname in the config.
5. Writes the delimited `/etc/hosts` block and installs the LaunchDaemon at `/Library/LaunchDaemons/dev.kubetunnel.plist`.

From there, `kubetunneld` runs in the background as root, relaunches itself after crashes, and starts automatically at boot.

**Optional — add hostnames without sudo**: allow the hostname suffixes you tunnel to, once:
```bash
sudo tunnelctl allow-suffix .staging.example.com
```
This writes the root-owned `/etc/kubetunnel/allowed-suffixes`. From then on, `tunnelctl reload` adds and removes `/etc/hosts` entries for hostnames under that suffix by itself. Without the file the daemon never edits `/etc/hosts` and `sudo tunnelctl install` keeps that job. The list is root-owned on purpose: the config and the control socket are writable by your user, so the allowlist is what stops any local process from pointing arbitrary domains at `127.0.0.1`. The daemon flags `--hosts-file` and `--allow-file` override both paths (useful to run a second, unprivileged daemon for testing).

Tunnels can also live in `~/.config/kubetunnel/tunnels.d/*.yaml` (each file with a `tunnels:` key, loaded in alphabetical order after the main config), so tools can add and remove tunnels without rewriting a hand-edited config.

**Optional — skip password prompts on every update**:
```bash
./scripts/install-sudoers.sh
```
This writes a `visudo`-validated snippet at `/etc/sudoers.d/kubetunnel-dev` that whitelists exactly the three commands `scripts/update.sh` needs (binary installs + `launchctl kickstart` for `system/dev.kubetunnel`). After that, `./scripts/update.sh` runs end-to-end without ever asking for a password.

## Using it with an AI agent

[`AGENTS.md`](./AGENTS.md) is written for AI coding agents (Claude Code, Codex, Cursor and the like): the three commands that do the job end to end (`tunnelctl doctor`, `open` and `close`, all with `--json`, their verdicts and exit codes), prerequisites to check, the manual recipe to add a tunnel for a hostname (how to find the Service behind it, `path_prefix`/`strip_prefix`, `tunnels.d`, `reload` and the one-time `sudo tunnelctl allow-suffix`), how to diagnose a tunnel that is not `Running`, and how to update. A prompt that gets a fresh agent going:

```
I use kubetunnel (https://github.com/asumaran/kubetunnel, cloned at ~/Developer/kubetunnel)
to open internal Kubernetes URLs locally. Read AGENTS.md in that repo before doing
anything. My kube context is <context>. I want https://<hostname>/ to work in my
browser: run tunnelctl doctor and tunnelctl open on it (with --context <context>
unless my config has a discovery: rule), and if it needs sudo tell me the one
command it prints. If open ends in "manual", read the objects it found and add the
tunnel by hand following AGENTS.md. Done is doctor's verdict tunneled_ok.
```

## Commands

```bash
tunnelctl status                                     # table of tunnel states (+ local port and in-cluster target)
tunnelctl dashboard                                  # TUI with live logs
tunnelctl logs --tail 200                            # last 200 entries
tunnelctl logs -f                                    # live tail (SSE)
tunnelctl logs --filter "level:error AND tunnel:api"
tunnelctl logs --filter "status:5xx"                 # via proxy access log
tunnelctl logs --filter "duration_ms:>500"
tunnelctl restart --name api                         # force restart one tunnel
tunnelctl status --json                              # same, as JSON (+ each tunnel's source file)
tunnelctl reload                                     # hot-reload config, certs and hosts entries (--json)
tunnelctl debug --name api                           # dump config + recent entries
sudo tunnelctl allow-suffix .example.com             # let reload map hostnames under a suffix
tunnelctl allow-suffix --list                        # show the allowed suffixes
tunnelctl doctor https://a.example.com --json        # read-only diagnosis of a URL, with a verdict
tunnelctl open https://a.example.com --json          # discover the Service, write tunnels.d, reload, verify
tunnelctl open https://a.example.com --dry-run       # show the tunnels open would write
tunnelctl close a.example.com --json                 # remove what open wrote and reload
tunnelctl shutdown --yes                             # stop the daemon; launchd does NOT relaunch it
sudo tunnelctl uninstall                             # remove hosts entries + plist
```

## TUI keybindings

The dashboard is built from Bubbles components: a `table` for the tunnel list (with an in-cluster `TARGET` column), a `viewport` for the log pane (full scrollback), and `help` for the footer keymap.

| Key | Action |
|---|---|
| `↑`/`↓` or `j`/`k` | Navigate tunnels (table focus) or scroll the log pane (logs focus) |
| `PgUp`/`PgDn` | Scroll the log pane (logs focus) |
| `tab` | Switch focus between table and logs pane |
| `r` | Restart selected tunnel |
| `R` | Reload config |
| `/` | Incremental search in logs (with highlight) |
| `f` | DSL filter (see below) |
| `p` | Pause log stream |
| `F` | Toggle follow mode |
| `c` | Clear log pane |
| `esc` | Clear search |
| `q` / `ctrl+c` | Quit |

## Filter DSL

Used by both `tunnelctl logs --filter` and the TUI `f` prompt.

```
level:error                    # equality
tunnel:web                     # substring on tunnel name
status:5xx                     # status in 500..599
status:>=400                   # numeric comparison (<, <=, >, >=, ==)
duration_ms:>500               # slow requests (from access log)
path:/api/health               # substring on path
event:restart                  # exact event match
level:error AND tunnel:api     # AND (also implicit — two terms separated by a space)
level:error OR level:warn      # OR
NOT level:info                 # negation
(level:error AND tunnel:api) OR status:5xx   # grouping
"timeout"                      # quoted text search against msg/raw line
```

## Config

See [`config.example.yaml`](./config.example.yaml). Paths support `~` expansion.

Each tunnel needs at minimum `name`, `hostname`, `kube_context`, `namespace`, `target`, and `local_port`. Optional fields:

- `path_prefix` — restricts the tunnel to requests whose path starts with the prefix (segment-aware: `/stores` matches `/stores` and `/stores/x`, not `/storesx`). Several tunnels may share one `hostname` as long as their prefixes differ; the longest matching prefix wins, and a tunnel without `path_prefix` is the catch-all for that hostname. Use it to replay an ingress that fans a single host out to many services by path (e.g. Istio routing `/contentful` and `/stores` on the same gateway host to different services). Requests that match no prefix and have no catch-all get a `404`. Combine with `strip_prefix` when the ingress also rewrites the path.
- `strip_prefix` — a leading path prefix removed from every request before it is forwarded to the backend. Use it to replay an Istio `VirtualService` rewrite that `kubectl port-forward` bypasses, e.g. `strip_prefix: /cms-shield` turns `/cms-shield/foo` into `/foo` so the canonical public URL keeps working end-to-end.
- `health_check` — `path`, `interval`, `timeout`, `fail_threshold`. Leave it out entirely if the target has no cheap health endpoint; the supervisor will still detect kubectl crashes without it.
- `headers` — extra headers to inject into every request going through the proxy for that tunnel.
- `discovery` (top level) — a list of `{suffix, kube_context}`: the kube context `tunnelctl open` and `doctor` use for hostnames under each suffix (longest suffix wins). It keeps company cluster names in your config, out of the commands.
- `tunnels.d/*.yaml` (next to the config) — extra files with a `tunnels:` key, merged into the config; `tunnelctl open` writes one per group and `close` removes it. The main config is never edited by a program.
- `environment.path_additions` / `environment.extra` — globally prepended to `PATH` and merged into the env of every `kubectl` subprocess. Important when the daemon runs under launchd with a minimal `PATH` and cannot find auth plugins like `gke-gcloud-auth-plugin` under `/usr/local/share/google-cloud-sdk/bin`.

## Log locations

All logs are JSON lines, rotated by [`lumberjack`](https://github.com/natefinch/lumberjack):

- `~/Library/Logs/kubetunnel/daemon.log` — supervisor lifecycle events (`starting`, `ready`, `backoff`, `health_check_failed`, …).
- `~/Library/Logs/kubetunnel/access.log` — one structured entry per HTTPS request the proxy handles (method, host, path, status, duration, bytes, user-agent).
- `~/Library/Logs/kubetunnel/kubectl.log` — raw stdout/stderr of every `kubectl port-forward` subprocess, prefixed by tunnel name.
- `~/Library/Logs/kubetunnel/daemon.out.log` / `daemon.err.log` — launchd's own capture of the process (fallback in case the daemon dies before its logger is up).

Live tailing via `tunnelctl logs -f` does **not** poll files — it subscribes to an in-memory ring buffer over the control socket (SSE), so there's effectively no lag and no extra disk I/O.

## Checking the installed version (git commit)

There is no semantic version: the binaries carry no `--version` flag. But `go build` embeds the source's VCS info, so the commit each installed binary was built from is recoverable with `go version -m`. Check each binary on its own:

```bash
# Daemon
go version -m /usr/local/bin/kubetunneld | grep vcs

# CLI
go version -m /usr/local/bin/tunnelctl | grep vcs
```

Each prints `vcs.revision` (the commit), `vcs.time` (its date), and `vcs.modified`. To compare both binaries and the repo at a glance:

```bash
for b in kubetunneld tunnelctl; do
  rev=$(go version -m /usr/local/bin/$b | sed -n 's/.*vcs.revision=//p')
  mod=$(go version -m /usr/local/bin/$b | sed -n 's/.*vcs.modified=//p')
  echo "$b: ${rev:0:7} (modified=$mod)"
done
git rev-parse --short HEAD   # the working tree, for comparison
```

`vcs.modified=true` means the binary was built from a tree with uncommitted changes (a "dirty" build). `kubetunneld` (the daemon) and `tunnelctl` (the CLI) are built together by `scripts/update.sh`, so they should always report the same commit; if they diverge, one was installed on its own — re-run `./scripts/update.sh` to realign them.

## Troubleshooting

- **`daemon unreachable: dial unix /var/run/kubetunnel.sock: no such file`** — launchd isn't running the daemon. Check with `sudo launchctl print system/dev.kubetunnel`; force-start with `sudo launchctl kickstart -k system/dev.kubetunnel`; inspect `~/Library/Logs/kubetunnel/daemon.err.log`.
- **TLS error with `no certificate for "<host>"`** — the daemon has no cert for that hostname (it is not in the config, or mkcert failed: `tunnelctl reload` lists it under `cert !`). Run `tunnelctl cert-install` once, then `tunnelctl reload`.
- **`tunnelctl reload` says `hosts skipped <host>`** — its suffix is not in `/etc/kubetunnel/allowed-suffixes`. Run the `fix:` command it prints (`sudo tunnelctl allow-suffix ...`), or `sudo tunnelctl install` for a one-off hostname.
- **`kubectl exited: exit status 1` + `executable gke-gcloud-auth-plugin not found`** — the launchd `PATH` doesn't see your gcloud SDK install. Add the SDK's `bin` directory under `environment.path_additions` in your config and `tunnelctl reload`.
- **`kubectl exited: exit status 1` + `You must be logged in to the server`** — auth tokens expired. Run `gcloud auth login` (or `aws eks update-kubeconfig`, etc.) and let the supervisor's backoff retry pick it up.
- **`:443 bind: permission denied`** — the daemon has to run as root to listen on a privileged port. That's what the LaunchDaemon plist is for; a `LaunchAgent` (per-user) won't work on `:443`.
- **Browser shows "Not secure" warning** — mkcert's CA isn't trusted yet. Run `mkcert -install` once.
- **Request lands on the wrong tunnel** — two tunnels share a hostname. `tunnelctl status` will show both; config validation refuses duplicates on next `reload`.

## License

Personal tooling. No license granted. Use at your own risk.
