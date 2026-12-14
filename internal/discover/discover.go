package discover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/asumaran/kubetunnel/internal/dnsname"
)

// Options scope the search.
type Options struct {
	// Context is the kube context (required).
	Context string
	// Namespace limits the search to one namespace; empty searches all
	// namespaces (needs cluster-wide list permission).
	Namespace string
}

// Route identifies the object that serves the hostname.
type Route struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// Backend is one tunnel to build: requests for PathPrefix (empty is the
// catch-all) go to Service:Port in Namespace, with StripPrefix removed from
// the path first (replaying a prefix rewrite to "/").
type Backend struct {
	PathPrefix  string `json:"path_prefix,omitempty"`
	StripPrefix string `json:"strip_prefix,omitempty"`
	Namespace   string `json:"namespace"`
	Service     string `json:"service"`
	// Port is the Service port (what `kubectl port-forward svc/...` takes).
	Port int `json:"port"`
}

// Manual is something found that kubetunnel cannot translate on its own.
// Object is the Kubernetes object involved, so a person or agent can decide.
type Manual struct {
	Reason    string          `json:"reason"`
	Kind      string          `json:"kind"`
	Namespace string          `json:"namespace"`
	Name      string          `json:"name"`
	Rule      string          `json:"rule,omitempty"`
	Object    json.RawMessage `json:"object,omitempty"`
}

// Result is what Find returns. When Manual is not empty the caller must not
// open anything: Backends then holds only the part that did translate.
type Result struct {
	Routes   []Route   `json:"routes"`
	Backends []Backend `json:"backends"`
	Manual   []Manual  `json:"manual"`
	// Notes are facts worth knowing that did not stop the translation
	// (a resource type the cluster does not serve, a route shadowed by an
	// earlier one, header rewrites that were ignored).
	Notes []string `json:"notes"`
}

// ErrNoRoute means no VirtualService, HTTPRoute nor Ingress serves the host.
var ErrNoRoute = errors.New("no VirtualService, HTTPRoute or Ingress serves this hostname")

// kinds are listed in this order. An exact hostname match beats a wildcard
// one whatever the kind; between kinds of the same match quality, the
// earlier kind wins.
var kinds = []struct {
	kind     string
	resource string
	hosts    func(json.RawMessage) []string
	xlate    func(*translator, json.RawMessage, string)
	// serves reports whether a matched object can answer HTTP for the host;
	// one that cannot is skipped with a note and does not end the search.
	serves func(json.RawMessage) (bool, string)
}{
	{"VirtualService", "virtualservices.networking.istio.io", vsHosts, (*translator).virtualService, vsServesHTTP},
	{"HTTPRoute", "httproutes.gateway.networking.k8s.io", httpRouteHosts, (*translator).httpRoute, nil},
	{"Ingress", "ingresses.networking.k8s.io", ingressHosts, (*translator).ingress, nil},
}

// Find looks for the route object serving host and translates it. A
// resource type the cluster does not serve is skipped; any other kubectl
// error (auth, RBAC, network) is returned as is, never read as "not found".
//
// The search stops at the first kind with an exact hostname match; a kind
// that matches only through a wildcard ("*.example.com") is kept as a
// fallback and used only when no later kind lists the host exactly. Objects
// that cannot serve HTTP (a VirtualService with only tcp or tls routes) are
// skipped with a note.
func Find(ctx context.Context, k Kubectl, opts Options, host string) (*Result, error) {
	host = dnsname.Normalize(host)
	if opts.Context == "" {
		return nil, fmt.Errorf("no kube context given")
	}
	res := &Result{Routes: []Route{}, Backends: []Backend{}, Manual: []Manual{}, Notes: []string{}}
	type candidate struct {
		idx     int
		matched []json.RawMessage
		depth   int // length of the wildcard's suffix: longer is more specific
	}
	var wild *candidate
	for i, kd := range kinds {
		items, err := list(ctx, k, opts, kd.resource)
		if err != nil {
			if isMissingResourceType(err) {
				res.Notes = append(res.Notes, fmt.Sprintf("%s: the cluster does not serve %s", kd.kind, kd.resource))
				continue
			}
			// Even with a wildcard candidate in hand: an unreadable kind
			// may hold the exact match. res keeps the notes so far.
			return res, err
		}
		exact, wildcard, depth := matchHost(items, host, kd.hosts)
		exact = keepServing(res, kd.kind, kd.serves, exact)
		wildcard = keepServing(res, kd.kind, kd.serves, wildcard)
		if len(exact) > 0 {
			if wild != nil {
				noteSkippedWildcard(res, kinds[wild.idx].kind, wild.matched, kd.kind+" that lists the hostname exactly")
			}
			return translate(ctx, k, opts, res, i, exact, host)
		}
		// Between wildcards the more specific one wins whatever the kind;
		// on a tie, the earlier kind.
		if len(wildcard) > 0 && (wild == nil || depth > wild.depth) {
			if wild != nil {
				noteSkippedWildcard(res, kinds[wild.idx].kind, wild.matched, "more specific wildcard of the "+kd.kind)
			}
			wild = &candidate{idx: i, matched: wildcard, depth: depth}
		} else if len(wildcard) > 0 {
			noteSkippedWildcard(res, kd.kind, wildcard, "equally or more specific wildcard of the "+kinds[wild.idx].kind)
		}
	}
	if wild != nil {
		return translate(ctx, k, opts, res, wild.idx, wild.matched, host)
	}
	return res, ErrNoRoute
}

// keepServing drops the objects that cannot serve HTTP, with a note each.
func keepServing(res *Result, kind string, serves func(json.RawMessage) (bool, string), items []json.RawMessage) []json.RawMessage {
	if serves == nil {
		return items
	}
	var out []json.RawMessage
	for _, raw := range items {
		if ok, why := serves(raw); !ok {
			m := metaOf(raw)
			res.Notes = append(res.Notes, fmt.Sprintf("%s %s/%s skipped: %s", kind, m.Namespace, m.Name, why))
			continue
		}
		out = append(out, raw)
	}
	return out
}

func noteSkippedWildcard(res *Result, kind string, matched []json.RawMessage, winner string) {
	for _, raw := range matched {
		m := metaOf(raw)
		res.Notes = append(res.Notes, fmt.Sprintf("%s %s/%s matches only by wildcard; the %s wins", kind, m.Namespace, m.Name, winner))
	}
}

// translate turns the matched objects of kinds[idx] into backends.
func translate(ctx context.Context, k Kubectl, opts Options, res *Result, idx int, matched []json.RawMessage, host string) (*Result, error) {
	kd := kinds[idx]
	for _, raw := range matched {
		m := metaOf(raw)
		res.Routes = append(res.Routes, Route{Kind: kd.kind, Namespace: m.Namespace, Name: m.Name})
	}
	tr := &translator{ctx: ctx, k: k, opts: opts, res: res, kind: kd.kind, svcs: map[string]*svcLookup{}, noted: map[string]bool{}}
	var prefixSets [][]string
	manualBefore := len(res.Manual)
	for _, raw := range matched {
		tr.covered = nil
		kd.xlate(tr, raw, host)
		prefixSets = append(prefixSets, tr.covered)
	}
	// Istio merges the VirtualServices of one host in no fixed order:
	// that only matters when a path of one is covered by a path of
	// another. Gateway API and Ingress resolve by longest prefix, and
	// add() already reports two backends for one prefix.
	if kd.kind == "VirtualService" && len(matched) > 1 && overlap(prefixSets) {
		// The overlap is the decision to make; per-route conflicts it
		// causes would only repeat it.
		res.Manual = res.Manual[:manualBefore]
		for _, raw := range matched {
			m := metaOf(raw)
			res.Manual = append(res.Manual, Manual{
				Reason: fmt.Sprintf("%d VirtualServices serve %s with overlapping paths; Istio merges them in no fixed order", len(matched), host),
				Kind:   kd.kind, Namespace: m.Namespace, Name: m.Name, Object: trim(raw),
			})
		}
		return res, nil
	}
	if err := tr.resolveServices(); err != nil {
		return res, err
	}
	return res, nil
}

func list(ctx context.Context, k Kubectl, opts Options, resource string) ([]json.RawMessage, error) {
	args := []string{"--context=" + opts.Context, "get", resource, "-o", "json", "--request-timeout=20s"}
	if opts.Namespace != "" {
		args = append(args, "-n", opts.Namespace)
	} else {
		args = append(args, "-A")
	}
	out, err := k.Run(ctx, args...)
	if err != nil {
		return nil, err
	}
	var l struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(out, &l); err != nil {
		return nil, fmt.Errorf("parse %s list: %w", resource, err)
	}
	return l.Items, nil
}

// matchHost splits the objects that list host exactly from those that only
// cover it through a wildcard ("*.example.com"). Of the wildcard ones it
// keeps the most specific (longest suffix), and returns that suffix length.
func matchHost(items []json.RawMessage, host string, hostsOf func(json.RawMessage) []string) (exact, wild []json.RawMessage, depth int) {
	for _, raw := range items {
		e, w := false, 0
		for _, h := range hostsOf(raw) {
			h = dnsname.Normalize(strings.TrimSpace(h))
			switch {
			case h == host:
				e = true
			case strings.HasPrefix(h, "*.") && strings.HasSuffix(host, h[1:]) && len(host) > len(h)-1:
				w = max(w, len(h)-1)
			}
		}
		switch {
		case e:
			exact = append(exact, raw)
		case w > depth:
			wild, depth = []json.RawMessage{raw}, w
		case w > 0 && w == depth:
			wild = append(wild, raw)
		}
	}
	return exact, wild, depth
}

type objMeta struct {
	Name        string            `json:"name"`
	Namespace   string            `json:"namespace"`
	Annotations map[string]string `json:"annotations"`
}

func metaOf(raw json.RawMessage) objMeta {
	var o struct {
		Metadata objMeta `json:"metadata"`
	}
	_ = json.Unmarshal(raw, &o)
	return o.Metadata
}

// trim drops the bulky, useless parts of an object (managedFields and the
// last-applied annotation) before it goes into a Manual block.
func trim(raw json.RawMessage) json.RawMessage {
	var o map[string]any
	if err := json.Unmarshal(raw, &o); err != nil {
		return raw
	}
	if md, ok := o["metadata"].(map[string]any); ok {
		delete(md, "managedFields")
		if ann, ok := md["annotations"].(map[string]any); ok {
			delete(ann, "kubectl.kubernetes.io/last-applied-configuration")
			if len(ann) == 0 {
				delete(md, "annotations")
			}
		}
	}
	out, err := json.Marshal(o)
	if err != nil {
		return raw
	}
	return out
}

// overlap reports whether a path prefix of one set covers (or equals) one
// of another set, Istio-style (plain string prefix; "" is every path).
func overlap(sets [][]string) bool {
	for i := range sets {
		for j := i + 1; j < len(sets); j++ {
			for _, a := range sets[i] {
				for _, b := range sets[j] {
					if strings.HasPrefix(a, b) || strings.HasPrefix(b, a) {
						return true
					}
				}
			}
		}
	}
	return false
}

// pending is a backend whose Service still has to be read: Port 0 with
// PortName empty means "the Service's only port".
type pending struct {
	Backend
	PortName string
	rule     string
}

type svcLookup struct {
	raw json.RawMessage
	err error
}

type translator struct {
	ctx  context.Context
	k    Kubectl
	opts Options
	res  *Result
	kind string
	meta objMeta
	raw  json.RawMessage
	todo []pending
	svcs map[string]*svcLookup
	// noted dedupes notes that would repeat per backend.
	noted map[string]bool
	// covered are the raw path prefixes the last VirtualService routes.
	covered []string
}

func (t *translator) manual(rule, reason string) {
	t.res.Manual = append(t.res.Manual, Manual{
		Reason: reason, Kind: t.kind, Namespace: t.meta.Namespace, Name: t.meta.Name,
		Rule: rule, Object: trim(t.raw),
	})
}

func (t *translator) note(format string, args ...any) {
	t.res.Notes = append(t.res.Notes, fmt.Sprintf(format, args...))
}

// add queues a backend; a second backend for the same path prefix is a
// conflict unless it points at the same place.
func (t *translator) add(p pending) {
	for _, q := range t.todo {
		if q.PathPrefix != p.PathPrefix {
			continue
		}
		if q.Namespace == p.Namespace && q.Service == p.Service && q.Port == p.Port &&
			q.PortName == p.PortName && q.StripPrefix == p.StripPrefix {
			return
		}
		t.manual(p.rule, fmt.Sprintf("path %q is routed to two different backends (%s and %s)",
			displayPrefix(p.PathPrefix), q.rule, p.rule))
		return
	}
	t.todo = append(t.todo, p)
}

func displayPrefix(p string) string {
	if p == "" {
		return "/"
	}
	return p
}

// normPrefix turns a route path prefix into a kubetunnel path_prefix: "/"
// (or empty) is the catch-all, a trailing slash is dropped.
func normPrefix(p string) string {
	return strings.TrimRight(p, "/")
}

// resolveServices reads each backend's Service: it must exist, have a
// selector (port-forward needs pods), and expose the port asked for.
func (t *translator) resolveServices() error {
	for _, p := range t.todo {
		key := p.Namespace + "/" + p.Service
		lk, ok := t.svcs[key]
		if !ok {
			out, err := t.k.Run(t.ctx, "--context="+t.opts.Context, "get", "service", p.Service,
				"-n", p.Namespace, "-o", "json", "--request-timeout=20s")
			lk = &svcLookup{raw: out, err: err}
			t.svcs[key] = lk
		}
		svcManual := func(reason string) {
			t.res.Manual = append(t.res.Manual, Manual{
				Reason: reason, Kind: "Service", Namespace: p.Namespace, Name: p.Service,
				Rule: p.rule, Object: trim(lk.raw),
			})
		}
		if lk.err != nil {
			if isNotFound(lk.err) {
				svcManual(fmt.Sprintf("Service %s/%s (from %s) does not exist", p.Namespace, p.Service, p.rule))
				continue
			}
			// Auth, RBAC or network: stop, never read as "not found".
			return fmt.Errorf("read Service %s/%s: %w", p.Namespace, p.Service, lk.err)
		}
		var svc struct {
			Spec struct {
				Type      string            `json:"type"`
				ClusterIP string            `json:"clusterIP"`
				Selector  map[string]string `json:"selector"`
				Ports     []struct {
					Name string `json:"name"`
					Port int    `json:"port"`
				} `json:"ports"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(lk.raw, &svc); err != nil {
			svcManual(fmt.Sprintf("could not parse Service %s/%s: %v", p.Namespace, p.Service, err))
			continue
		}
		if svc.Spec.Type == "ExternalName" || len(svc.Spec.Selector) == 0 {
			svcManual(fmt.Sprintf("Service %s/%s has no selector (port-forward needs pods behind it)", p.Namespace, p.Service))
			continue
		}
		if svc.Spec.ClusterIP == "None" {
			key := "headless:" + p.Namespace + "/" + p.Service
			if !t.noted[key] {
				t.noted[key] = true
				t.note("Service %s/%s is a headless Service: port-forward picks one of its pods", p.Namespace, p.Service)
			}
		}
		port := 0
		switch {
		case p.Port != 0:
			for _, sp := range svc.Spec.Ports {
				if sp.Port == p.Port {
					port = sp.Port
				}
			}
			if port == 0 {
				svcManual(fmt.Sprintf("Service %s/%s does not expose port %d", p.Namespace, p.Service, p.Port))
				continue
			}
		case p.PortName != "":
			for _, sp := range svc.Spec.Ports {
				if sp.Name == p.PortName {
					port = sp.Port
				}
			}
			if port == 0 {
				svcManual(fmt.Sprintf("Service %s/%s has no port named %q", p.Namespace, p.Service, p.PortName))
				continue
			}
		default:
			if len(svc.Spec.Ports) != 1 {
				svcManual(fmt.Sprintf("the route names no port and Service %s/%s exposes %d", p.Namespace, p.Service, len(svc.Spec.Ports)))
				continue
			}
			port = svc.Spec.Ports[0].Port
		}
		b := p.Backend
		b.Port = port
		t.res.Backends = append(t.res.Backends, b)
	}
	return nil
}

// keysBeyond returns the keys of obj not in allowed, sorted for stable
// messages.
func keysBeyond(obj map[string]json.RawMessage, allowed ...string) []string {
	ok := map[string]bool{}
	for _, a := range allowed {
		ok[a] = true
	}
	var out []string
	for k, v := range obj {
		if ok[k] || isEmptyJSON(v) {
			continue
		}
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func isEmptyJSON(v json.RawMessage) bool {
	s := strings.TrimSpace(string(v))
	return s == "" || s == "null" || s == "[]" || s == "{}" || s == `""` || s == "false" || s == "0"
}
