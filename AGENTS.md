# AGENTS.md: operating kubetunnel as an AI agent

Read this before touching kubetunnel on a user's machine. It covers the
day-to-day tasks a user will ask for: installing, adding a tunnel for a
hostname, checking why one is down, updating. For code changes to kubetunnel
itself see [`CLAUDE.md`](./CLAUDE.md).

## What kubetunnel is, in two lines

A root daemon (`kubetunneld`) keeps one `kubectl port-forward` alive per
configured tunnel and fronts them with an HTTPS reverse proxy on
`127.0.0.1:443`. `/etc/hosts` points each configured hostname at `127.0.0.1`
and mkcert issues a locally trusted cert per hostname, so the browser opens the
real URL (`https://service.staging.example.com`) and the request lands on the
pod without ever leaving the machine. `tunnelctl` is the CLI that talks to the
daemon over `/var/run/kubetunnel.sock`.

It is not a VPN and it does not grant access. The user needs working `kubectl`
access to the target cluster and namespace. If `kubectl` cannot port-forward,
kubetunnel cannot either.

## Where things live

| What | Path |
|---|---|
| User config (hand-edited) | `~/.config/kubetunnel/config.yaml` |
| Extra tunnel files (one per group, written by `tunnelctl open` or by hand) | `~/.config/kubetunnel/tunnels.d/*.yaml`, each with a `tunnels:` key |
| Which kube context serves which hostname suffix (for `open`/`doctor`) | `discovery:` in the user config |
| Hostname suffixes the daemon may add to `/etc/hosts` (root-owned) | `/etc/kubetunnel/allowed-suffixes` |
| Certs issued by mkcert | `~/.local/share/kubetunnel/certs/` |
| Logs (JSON lines) | `~/Library/Logs/kubetunnel/{daemon,access,kubectl}.log` |
| LaunchDaemon plist | `/Library/LaunchDaemons/dev.kubetunnel.plist` |
| Control socket | `/var/run/kubetunnel.sock` |
| `/etc/hosts` block | delimited `# kubetunnel` block, kept in sync by the daemon on every reload (allowed suffixes only) and by `sudo tunnelctl install` |

Never commit the user's config into this repo. It holds company hostnames and
cluster names.

## sudo and agents

Root is needed for installing binaries, (re)starting the LaunchDaemon, and
allowing a new hostname suffix once (`sudo tunnelctl allow-suffix .example.com`).
After a suffix is allowed, `tunnelctl reload` adds and removes `/etc/hosts`
entries for every hostname under it, and issues its cert, with no sudo and no
restart of the other tunnels. A hostname outside every allowed suffix still
needs `sudo tunnelctl install` (which also restarts the daemon).

The allowlist exists because the config and the control socket are writable by
the user: without it any local process could point any domain at 127.0.0.1.
Never make the file user-writable, and do not allow a suffix broader than the
user asked for.

An agent session usually has no TTY for the password prompt. Do not retry
`sudo` in a loop. Hand the user exactly one command to run themselves and
continue when it returns; `tunnelctl reload` prints that command when a
hostname is skipped. In Claude Code the `!` prefix runs it in-session so the
output lands in the conversation:

```
! sudo tunnelctl allow-suffix .staging.example.com && tunnelctl reload
```

Everything else (`reload`, `status`, `logs`, `restart`, `allow-suffix --list`)
runs as the user and you can run it directly.

## Prerequisites checklist (run these, do not assume)

```bash
command -v go mkcert kubectl                 # brew install go mkcert kubectl
kubectl config get-contexts                  # the target cluster must be here
kubectl --context <ctx> auth can-i create pods/portforward -n <namespace>
kubectl --context <ctx> get svc -n <namespace>   # the target Service exists
```

For GKE the kubeconfig entry comes from
`gcloud container clusters get-credentials <cluster> --region <region> --project <project> --dns-endpoint`
after `gcloud auth login`. Prefer the DNS endpoint (`--dns-endpoint`): it
authenticates with the Google account, needs no VPN and keeps working when the
cluster's public API server IP is closed. If a context for that cluster already
exists, check which endpoint it uses before trusting it:
`kubectl config view -o jsonpath='{.clusters[?(@.name=="<ctx>")].cluster.server}'`
should print a `https://gke-<hash>.<region>.gke.goog` host. A private IP
(`10.x`) only works from inside the cluster's VPC and times out from a laptop,
VPN or not; a public IP stops answering the day the cluster closes it. Re-run
`get-credentials` with `--dns-endpoint` to fix either: it overwrites the entry
and keeps the context name, so `kube_context` in the tunnel config does not
change and the daemon picks the new endpoint up on the next `kubectl` launch,
without `tunnelctl reload`. If `gcloud` does not know the flag, run
`gcloud components update`. The daemon runs under launchd with a minimal `PATH`,
so the gcloud auth plugin must be reachable through `environment.path_additions`
in the config (`/opt/homebrew/share/google-cloud-sdk/bin` on Apple Silicon
Homebrew, `/usr/local/share/google-cloud-sdk/bin` on Intel). Check with
`ls "$(gcloud info --format='value(installation.sdk_root)')/bin/gke-gcloud-auth-plugin"`.

## First install

```bash
git clone https://github.com/asumaran/kubetunnel.git ~/Developer/kubetunnel
cd ~/Developer/kubetunnel
./scripts/install.sh        # prompts for sudo twice; hand it to the user if you have no TTY
tunnelctl status
```

The script copies `config.example.yaml` to `~/.config/kubetunnel/config.yaml`
when none exists. The example tunnels point at `example.com` hosts and will
sit in `Backoff`; replace them with real tunnels (next section) and reload.

## Recipe: open, check and close a URL (use this first)

Three commands do the whole job for a URL; each takes `--json`, and the JSON
is the contract (field names below). They always talk to the daemon on
`--socket` and read its paths from it (`/info`): config, `tunnels.d`, hosts
file, allowlist and front address are never assumed.

```bash
tunnelctl doctor https://foo.staging.example.com --json   # read-only diagnosis
tunnelctl open   https://foo.staging.example.com --json   # discover, write tunnels.d, reload, verify
tunnelctl close  foo.staging.example.com --json           # remove, reload, check the hosts line left
```

`open` needs the kube context for the host. Pass `--context`, or give the user
config a `discovery:` list once (the longest matching suffix wins):

```yaml
discovery:
  - suffix: .staging.example.com
    kube_context: gke_my-project_europe-west1_staging
```

### `tunnelctl doctor <url|host> [--json] [--public-resolver host:port]`

Read-only. Reports `daemon` (reachable, socket, paths from `/info`),
`resolution.system` and `resolution.public` (an A/AAAA query straight to
`1.1.1.1:53` by default, never the hosts file),
`hosts_entry` (`file`, `state`: `in_block` / `outside_block` / `none`, `addr`
of the first matching line, `entries`), `allowlist` (`valid`, `allowed`,
`matched_suffix`, `suggested_suffix`, `fix`), `discovery` (matching rule or
null), `tunnels` (name, path_prefix, state, last_error, local_port, target,
source), `vpns` (from `scutil --nc list`: name, status, type), and two HTTPS
probes, `front_probe` (dials the daemon's `listen_addr` with the host as SNI;
only when the host has tunnels) and `system_probe` (normal resolution). Each
probe has `status`, `size`, `remote_ip`, `server`, `via`, `location`,
`body_prefix` (first 256 bytes), `tls_verified`, `error`; 5 s timeout, no
redirects followed. It ends with `verdict`, `reason` and `next` (commands):

| `verdict` | Meaning | `next` |
|---|---|---|
| `tunneled_ok` | tunnels Running, host in the daemon's hosts file, `front_probe` answered by the service; with `/etc/hosts` also `system_probe.remote_ip` loopback | none |
| `tunnel_not_ready` | a tunnel is not `Running`, the hosts entry is not written yet, or the front answered with its own 404/502/503 | `tunnelctl logs ...` or `tunnelctl reload` |
| `auth_required` | the kube context's credentials are rejected; the tunnel is paused | `notifications.on_auth_required_click` from the config (the user's login command), plus `tunnelctl resume` when that command does not resume this daemon; without it only `tunnelctl resume`, and `reason` says to log in first |
| `stale_hosts_entry` | the hosts file maps the host to 127.0.0.1 with no tunnel, or a line points it elsewhere and wins over the block | `tunnelctl open <url>` (or edit the line outside the block) |
| `not_tunneled` | no tunnel serves the host (or the path), or the system resolves it elsewhere despite the hosts entry | `tunnelctl open <url>`; DNS cache flush |
| `suffix_not_allowed` | the daemon may not map this host | `sudo tunnelctl allow-suffix <.suffix>` then `tunnelctl open <url>` |
| `daemon_down` | the socket does not answer | `sudo launchctl kickstart system/dev.kubetunnel` |
| `target_gone` | a tunnel's last error says its namespace/Service/pod no longer exists | `tunnelctl close <host>`, then `open` again |

Exit status: 0 for `tunneled_ok`, 2 for any other verdict, 1 on error.
`doctor` knows nothing about any company's network: a `system_probe` that
reached a public load balancer is reported as facts (`remote_ip`, `via`,
`server`, `size`, `body_prefix`) for you to interpret.

### `tunnelctl open <url> [--group <name>] [--context <ctx>] [--namespace <ns>] [--service <svc> --port <n>] [--dry-run] [--wait 60s] [--json]`

1. If the host's suffix is not allowed: exit 4, `action: suffix_not_allowed`,
   `fix` holds the one sudo command and `next` that command followed by the
   same `open` (run it as is: `open` reads the allowlist fresh, no reload
   needed in between); nothing is written. A `--dry-run` does not stop here:
   it reports `suffix_allowed: false` and `fix` and goes on.
2. Context from `--context` (`context_source: flag`) or `discovery:`
   (`discovery`).
3. Discovery with `kubectl get -o json` (`-A`, or `-n` with `--namespace`):
   VirtualService, then HTTPRoute, then Ingress; a kind the cluster does not
   serve is skipped (a `notes` line), any other kubectl error (auth, RBAC,
   network, also when reading a Service) stops with exit 1. VirtualServices
   bound only to `mesh` (or with no `gateways`, Istio's mesh default) are
   ignored, and so are VirtualServices with only `tcp` or `tls` routes (a
   `notes` line each). An object that lists the hostname exactly beats one
   that covers it through a wildcard (`*.example.com`), whatever the kind;
   between wildcards the more specific one (longer suffix) wins, on a tie
   the earlier kind, and a wildcard object passed over gets a `notes` line. Several VirtualServices for one host are merged
   when their paths do not overlap. A headless backend Service
   (`clusterIP: None`) with a selector is a valid target: port-forward picks
   one of its pods, and `notes` says so. `--service/--port` skip discovery.
4. Translation: one tunnel per path prefix (prefix `/` is the catch-all), a
   prefix rewrite to `/` becomes `strip_prefix`, named or omitted ports are
   read from the Service. A regex path that is a literal followed by `.*`
   (`^/api(.*)$`, `^\/a\/(b)(.*)`; anchors and groups do not matter, Istio
   matches the whole path) is that prefix. A `uriRegexRewrite` becomes
   `strip_prefix` when it is `^/api(.*)$` -> `\1` (or `^/api/(.*)$` ->
   `/\1`) on that same prefix, or `^/<head>(.*)$` -> `\1` where `<head>`
   cannot match `/` and, on the route prefix, stops at a `/` (e.g.
   `^/v[0-9]+(.*)$` on `/v2/orders` strips `/v2`); one that provably never
   matches the route prefix is ignored with a `notes` line. Istio matches prefixes as plain strings and
   kubetunnel as whole path segments: a prefix without a trailing `/` gets a
   `notes` line, and a path an earlier, shorter prefix takes only as a string
   is manual. Other regex paths (classes, optional groups, alternation),
   exact paths, weights, header, `method`, `gateways` or `port` matches,
   redirects, other regex rewrites, authority rewrites, subsets, overlapping
   VirtualServices, and a Service without selector end as exit 3,
   `action: manual`, with a `manual` list (`reason`, `kind`, `namespace`,
   `name`, `rule`, `object`); nothing is written. Decide, then rerun with
   `--namespace --service --port`.
5. Free local ports in 41000-41999 (not in the config, not listening), names
   `<host-with-dashes>` or `<host-with-dashes>-<path>`, written to
   `tunnels.d/<group>.yaml` (default group: the hostname with dashes, cut
   with a hash suffix past 63 characters; several
   hosts may share a `--group`) under a lock; the file is restored if
   validation or the reload fails (and reloaded again so the daemon follows
   the restored file). Then reload, wait for `Running` (`--wait`),
   and verify with `doctor`.

JSON: `host`, `url`, `action` (`opened`, `already_open`, `dry_run`, `manual`,
`suffix_not_allowed`, `error`), `group`, `file`, `kube_context`,
`context_source`, `suffix_allowed`, `fix`, `routes`, `backends`, `manual`,
`notes`, `tunnels`, `reload` (the reload response), `states`, `doctor` (the
full doctor report), `verdict`, `next`, `error`, `exit_code`.

Exit status: 0 opened (or already open) and verified, or a dry run; 1 error;
2 written but not verified (see `verdict` and `states`; e.g. the backend is
scaled to zero); 3 manual; 4 suffix not allowed. Opening a host that is
already open reports its state and writes nothing.

### `tunnelctl close <host> | --group <name> [--json]`

Removes the host's tunnels from every `tunnels.d` file (a file left empty is
deleted), or with `--group` deletes `tunnels.d/<name>.yaml`; then reloads and
checks the daemon's hosts file. Tunnels from the main config are never
touched: they come back under `kept`.

JSON: `host`, `group`, `action` (`closed`, `partial`, `not_open`, `error`),
`removed` (`name`, `hostname`, `file`), `deleted_files`, `edited_files`,
`kept` (`name`, `source`, `reason`), `reload`, `hosts` (`hostname`,
`present`, `state`, `reason`), `next`, `error`, `exit_code`.

Exit status: 0 closed or nothing was open; 1 error; 2 something remains (a
main-config tunnel, or a hosts line outside the allowlist that only
`sudo tunnelctl install` removes, also when nothing was open). A `hosts`
entry whose file could not be read has `state: unknown`.

## Recipe: add a tunnel by hand (fallback)

Use this when `open` ends in `manual`, or to understand what it does.

The request is "I want to open `https://foo.staging.example.com` locally".
Follow the steps in order.

### 1. Find the Service behind the hostname

`kubectl port-forward` bypasses the cluster's ingress, so you have to find the
backend the ingress would have picked. Look at whatever routes hostnames in
that cluster, in this order:

```bash
CTX=<kube_context>
# Istio VirtualService
kubectl --context $CTX get virtualservice -A -o json \
  | jq -r '.items[] | [.metadata.namespace, .metadata.name, (.spec.hosts|join(","))] | @tsv' \
  | grep <hostname>
# Gateway API HTTPRoute
kubectl --context $CTX get httproute -A -o json \
  | jq -r '.items[] | [.metadata.namespace, .metadata.name, ((.spec.hostnames // [])|join(","))] | @tsv' \
  | grep <hostname>
# Kubernetes Ingress
kubectl --context $CTX get ingress -A -o json \
  | jq -r '.items[] | [.metadata.namespace, .metadata.name, ([.spec.rules[]?.host]|join(","))] | @tsv' \
  | grep <hostname>
```

Then read the matching object (`kubectl get <kind> <name> -n <ns> -o yaml`) and
take the backend Service and port. Watch for:

- A headless "exposer" Service with no selector: follow its endpoints or the
  Deployment it fronts and target the real Service instead. A headless Service
  that has a selector is fine as is: port-forward picks one of its pods, the
  same pods the app's own Service selects when the selectors agree.
- One host fanned out to several Services by path (`/api` to one, `/` to
  another): one tunnel per path with `path_prefix`, same `hostname`. The
  longest prefix wins and a tunnel without prefix is the catch-all.
- A URI rewrite in the route (Istio `rewrite.uri`, nginx `rewrite-target`):
  replay it with `strip_prefix`, otherwise the pod receives a path it does not
  serve.

Confirm the Service and its endpoints exist before writing config:

```bash
kubectl --context $CTX get svc,endpointslices -n <ns> -l app=<name>
```

### 2. Pick a free local port

```bash
grep -o 'local_port: [0-9]*' ~/.config/kubetunnel/config.yaml | sort -t: -k2 -n | tail -1
```

Use the next number. Ports are arbitrary; keep them unique.

### 3. Add the tunnel block

Either append it to `tunnels:` in the main config, or, for a tunnel you add on
the user's behalf, write it to its own file
`~/.config/kubetunnel/tunnels.d/<group>.yaml` (create the directory if it is
missing) with a top-level `tunnels:` key. The main config is often a
hand-commented file kept in a dotfiles repo; `tunnels.d` keeps it untouched and
makes removal a file delete. Names, hostname+path routes and local ports must
be unique across all files.

```yaml
  - name: <short-unique-name>
    hostname: <hostname>
    kube_context: <kube_context>
    namespace: <ns>
    target: svc/<service>
    remote_port: <service port>
    local_port: <free port>
    # path_prefix: /api        # only when sharing the hostname by path
    # strip_prefix: /api       # only when the ingress rewrites the path
    # health_check:            # only when the target has a cheap health route
    #   path: /healthz
    #   interval: 30s
```

Do not add `health_check` unless you know the endpoint exists. A probe against
a path the app does not serve makes the supervisor restart the tunnel forever.

### 4. Reload

```bash
tunnelctl reload           # starts the new tunnel, issues its cert, maps the hostname
tunnelctl status           # expect Running / OK
```

`reload` prints what it did: `cert + <host>`, `hosts + <host>`, and
`hosts skipped <host>` with the exact `fix:` command when the hostname's
suffix is not allowed. `tunnelctl reload --json` gives the same as
`{hosts:{added,removed,skipped,error},certs:{issued,errors}}`. The mkcert CA
must have been installed once (`tunnelctl cert-install`, done by the installer).

### 5. Only if reload skipped the hostname: allow its suffix (needs sudo)

```
! sudo tunnelctl allow-suffix .staging.example.com && tunnelctl reload
```

Until the hostname is in the hosts block it still resolves through public DNS
and the request goes to the real load balancer, so any geo-block or IAP wall in
front of it still applies. `tunnelctl allow-suffix --list` shows what is
allowed. For a one-off hostname you do not want to allow a whole suffix for,
`sudo tunnelctl install` maps every configured hostname (and restarts the
daemon); later reloads keep it while it stays in the config.

### 6. Verify end to end

```bash
grep <hostname> /etc/hosts                                   # 127.0.0.1 <hostname>
curl -sS -o /dev/null -w 'http=%{http_code} ip=%{remote_ip}\n' https://<hostname>/
```

`ip=127.0.0.1` proves the request went through the tunnel. A public IP means
reload skipped the hostname (step 5) or it is misspelled in the config. A `503` with
`Retry-After` means the tunnel is still starting; a `404 no tunnel for <host><path>`
means the path matched no `path_prefix` and there is no catch-all.

## Recipe: remove a tunnel

`tunnelctl close <host>` for tunnels in `tunnels.d`. By hand: delete its block from the config (or its file from `tunnels.d`), then
`tunnelctl reload`. The reload unloads its cert and removes its hosts entry
(`hosts - <host>`) when its suffix is allowed. An entry outside the allowlist
(added earlier by `sudo tunnelctl install`) is never touched by the daemon:
reload lists it as `hosts stale <host>` and `sudo tunnelctl install` cleans
it. Without an allowlist the daemon leaves `/etc/hosts` alone.

## Recipe: diagnose a tunnel that is not `Running`

Start with `tunnelctl doctor <url> --json`; the table below explains the log
lines behind its verdicts.

```bash
tunnelctl status            # --json adds each tunnel's source file
tunnelctl logs --tail 200 --filter 'tunnel:<name>'
tunnelctl debug --name <name>
```

| Symptom in logs | Cause | Fix |
|---|---|---|
| `kubectl` times out (`i/o timeout`) and `kubectl config view -o jsonpath='{.clusters[?(@.name=="<ctx>")].cluster.server}'` prints an IP instead of a `*.gke.goog` host | the kubeconfig points at the cluster's private endpoint (`10.x`, reachable only from inside its VPC) or at a public IP the cluster has closed | regenerate the context against the DNS endpoint: `get-credentials ... --dns-endpoint` (same context name, no config change) |
| `You must be logged in to the server` | cloud auth expired | `gcloud auth login` (or the provider's equivalent); backoff retries on its own |
| tunnels in `AuthRequired`, `auth_required` in the daemon log, a "login required" desktop notification | the credential helper of that kube context failed (`gcloud` wants a new login); the tunnels are paused on purpose so they do not respawn `kubectl` forever | the user runs `gcloud auth login`; tunnels resume within 2 min on their own, or at once with `tunnelctl resume`. Clicking the notification runs `notifications.on_auth_required_click` from the config. `tunnelctl notify-test` checks that notifications reach the user. Install `terminal-notifier` (`brew install terminal-notifier`) so that clicking a notification just dismisses it; without it they go through `osascript` and a click opens Script Editor |
| `executable gke-gcloud-auth-plugin not found` | launchd `PATH` lacks the SDK | add the SDK `bin` dir to `environment.path_additions`, `tunnelctl reload` |
| `namespaces "<ns>" not found` / `services "<svc>" not found` | the target is gone (ephemeral PR environments expire) | remove the tunnel |
| `Backoff` with hundreds of restarts | same as above, or no `pods/portforward` permission | `kubectl auth can-i create pods/portforward -n <ns>` |
| `no certificate for "<host>"` in a TLS error, or `cert ! <host>` in the reload output | the daemon could not issue the cert (mkcert missing, CA not installed) | `tunnelctl cert-install` once, then `tunnelctl reload` |
| `hosts skipped <host>: suffix not in the allowlist` | the suffix was never allowed | run the `fix:` command reload prints (`sudo tunnelctl allow-suffix ...`) |
| `hosts skipped <host>: no usable allowlist ... (owned by uid ...)` or `(... writable by group or others)` | the allowlist file is not root-owned 0644, so the daemon ignores it | let `sudo tunnelctl allow-suffix <suffix>` rewrite it |
| `hosts ! <file>: ...` in the reload output | writing the hosts file failed; tunnels and certs still applied | read `tunnelctl logs --filter 'event:hosts_error'` |
| `daemon unreachable: dial unix /var/run/kubetunnel.sock` | daemon not running | `sudo launchctl kickstart -k system/dev.kubetunnel` (user runs it) |
| healthy tunnel, app answers `404`/`403` | missing `strip_prefix` or wrong backend | re-read the route object from step 1 |
| `Running`, but the browser shows the public site's error page | hosts entry missing | `tunnelctl reload` and follow its `fix:` line |

Remember the environment itself may be down: staging clusters often scale to
zero outside office hours. `kubectl get deploy -n <ns>` with `0/0` replicas is
not a kubetunnel problem.

## Recipe: update kubetunnel

```bash
cd <repo>
git pull
./scripts/update.sh         # rebuilds, installs, restarts the daemon
tunnelctl status
```

`update.sh` does not touch `/etc/hosts` itself, but the restarted daemon syncs
the hosts block on startup for allowed suffixes. Hostnames outside the
allowlist still need `sudo tunnelctl install`. Do not use
`tunnelctl install` to apply a code-only update (see `CLAUDE.md` for why).

## Day-2 commands

```bash
tunnelctl status                         # table: state, uptime, restarts, health, route, port, target
tunnelctl dashboard                      # TUI
tunnelctl logs -f                        # live tail
tunnelctl logs --filter 'status:5xx'     # proxy access log
tunnelctl restart --name <name>
tunnelctl reload                         # after any config edit (--json for the result)
tunnelctl status --json                  # machine-readable status, with each tunnel's source file
tunnelctl allow-suffix --list            # suffixes the daemon may map on reload
tunnelctl doctor <url> --json            # why a URL does or does not go through kubetunnel
tunnelctl open <url> --json              # tunnel a URL (discovery, tunnels.d, reload, verify)
tunnelctl close <host> --json            # undo open
```

## Things not to do

- Do not run `kubectl port-forward` by hand next to the daemon on the same
  local port; the supervisor owns those ports.
- Do not edit `/etc/hosts` by hand; the daemon and `tunnelctl install` own
  the block.
- Do not run `tunnelctl shutdown`. It stops every tunnel and launchd does not
  relaunch the daemon (it exits cleanly); it refuses to run without `--yes`.
  To apply config changes use `tunnelctl reload`.
- Do not add `health_check` paths you have not verified.
- Do not put company hostnames, cluster names or namespaces into this
  repository (README, examples, tests). The repo is public.
