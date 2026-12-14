package discover

import (
	"encoding/json"
	"fmt"
	"strings"
)

// --- Istio VirtualService ---

type vsObject struct {
	Spec struct {
		Hosts    []string `json:"hosts"`
		Gateways []string `json:"gateways"`
		HTTP     []vsHTTP `json:"http"`
	} `json:"spec"`
}

type vsHTTP struct {
	Name           string                       `json:"name"`
	Match          []map[string]json.RawMessage `json:"match"`
	Route          []vsRouteDest                `json:"route"`
	Redirect       json.RawMessage              `json:"redirect"`
	DirectResponse json.RawMessage              `json:"directResponse"`
	Delegate       json.RawMessage              `json:"delegate"`
	Rewrite        *struct {
		URI             string          `json:"uri"`
		Authority       string          `json:"authority"`
		URIRegexRewrite json.RawMessage `json:"uriRegexRewrite"`
	} `json:"rewrite"`
	Headers json.RawMessage `json:"headers"`
	Mirror  json.RawMessage `json:"mirror"`
}

type vsRouteDest struct {
	Destination struct {
		Host   string `json:"host"`
		Subset string `json:"subset"`
		Port   struct {
			Number int `json:"number"`
		} `json:"port"`
	} `json:"destination"`
	Weight int `json:"weight"`
}

type stringMatch struct {
	Exact  *string `json:"exact"`
	Prefix *string `json:"prefix"`
	Regex  *string `json:"regex"`
}

// vsHosts returns the hosts a VirtualService serves from outside the mesh.
// One bound only to the mesh (`gateways: [mesh]`, or no gateways) never sees a request for
// the public hostname, so it does not count.
func vsHosts(raw json.RawMessage) []string {
	var o vsObject
	_ = json.Unmarshal(raw, &o)
	// An omitted gateways field means mesh only (Istio's default).
	for _, g := range o.Spec.Gateways {
		if g != "mesh" {
			return o.Spec.Hosts
		}
	}
	return nil
}

// vsServesHTTP reports whether a VirtualService has http routes; one with
// only tcp or tls routes never answers an HTTP request for the host.
func vsServesHTTP(raw json.RawMessage) (bool, string) {
	var o vsObject
	if err := json.Unmarshal(raw, &o); err != nil {
		return true, "" // let the translator report it
	}
	if len(o.Spec.HTTP) == 0 {
		return false, "it has no http routes (tcp or tls only)"
	}
	return true, ""
}

// virtualService translates the http routes in order. Istio picks the first
// route that matches; kubetunnel picks the longest path prefix. Dropping
// every prefix an earlier route already covers makes both agree.
func (t *translator) virtualService(raw json.RawMessage, host string) {
	t.raw, t.meta = raw, metaOf(raw)
	var o vsObject
	if err := json.Unmarshal(raw, &o); err != nil {
		t.manual("", fmt.Sprintf("could not parse the VirtualService: %v", err))
		return
	}
	if len(o.Spec.HTTP) == 0 {
		t.manual("", "the VirtualService has no http routes (tcp or tls only)")
		return
	}
	var covered []string // raw Istio prefixes already routed, in order
	for i, h := range o.Spec.HTTP {
		rule := fmt.Sprintf("http[%d]", i)
		if h.Name != "" {
			rule += " (" + h.Name + ")"
		}
		switch {
		case !isEmptyJSON(h.Redirect):
			t.manual(rule, "the route is a redirect")
			continue
		case !isEmptyJSON(h.DirectResponse):
			t.manual(rule, "the route answers directly (directResponse)")
			continue
		case !isEmptyJSON(h.Delegate):
			t.manual(rule, "the route delegates to another VirtualService")
			continue
		case len(h.Route) == 0:
			t.manual(rule, "the route has no destination")
			continue
		case len(h.Route) > 1:
			t.manual(rule, fmt.Sprintf("the route splits traffic across %d destinations (weights)", len(h.Route)))
			continue
		}
		if h.Rewrite != nil && h.Rewrite.Authority != "" {
			t.manual(rule, fmt.Sprintf("the route rewrites the authority to %q (kubetunnel keeps the Host header)", h.Rewrite.Authority))
			continue
		}
		if !isEmptyJSON(h.Headers) {
			t.note("%s %s/%s %s: header manipulation ignored", t.kind, t.meta.Namespace, t.meta.Name, rule)
		}
		if !isEmptyJSON(h.Mirror) {
			t.note("%s %s/%s %s: mirror ignored", t.kind, t.meta.Namespace, t.meta.Name, rule)
		}

		var prefixes []string // raw prefixes; "" is "every path"
		fromRegex := map[string]bool{}
		bad := ""
		if len(h.Match) == 0 {
			prefixes = []string{""}
		}
		for _, m := range h.Match {
			// gateways and port restrict which traffic the rule sees;
			// kubetunnel cannot tell, so they are a decision too.
			if extra := keysBeyond(m, "uri", "name", "ignoreUriCase"); len(extra) > 0 {
				bad = "the route matches on " + strings.Join(extra, ", ")
				break
			}
			if isEmptyJSON(m["uri"]) {
				prefixes = append(prefixes, "")
				continue
			}
			var sm stringMatch
			if err := json.Unmarshal(m["uri"], &sm); err != nil {
				bad = "unreadable uri match"
				break
			}
			switch {
			case sm.Regex != nil:
				p, ok := regexPrefix(*sm.Regex)
				if !ok {
					bad = fmt.Sprintf("the route matches the path by regex %q (not a literal prefix followed by .*)", *sm.Regex)
					break
				}
				prefixes = append(prefixes, p)
				fromRegex[p] = true
			case sm.Exact != nil:
				bad = fmt.Sprintf("the route matches the exact path %q (kubetunnel matches prefixes)", *sm.Exact)
			case sm.Prefix != nil && *sm.Prefix != "" && !strings.HasPrefix(*sm.Prefix, "/"):
				bad = fmt.Sprintf("path prefix %q does not start with /", *sm.Prefix)
			case sm.Prefix != nil:
				prefixes = append(prefixes, *sm.Prefix)
			default:
				prefixes = append(prefixes, "")
			}
			if bad != "" {
				break
			}
			if !isEmptyJSON(m["ignoreUriCase"]) {
				t.note("%s %s/%s %s: ignoreUriCase not replayed (kubetunnel matches paths case-sensitively)", t.kind, t.meta.Namespace, t.meta.Name, rule)
			}
		}
		if bad == "" && h.Rewrite != nil && h.Rewrite.URI != "" && !isEmptyJSON(h.Rewrite.URIRegexRewrite) {
			bad = "the route sets both rewrite.uri and uriRegexRewrite"
		}
		if bad != "" {
			t.manual(rule, bad)
			continue
		}

		dest := h.Route[0].Destination
		if dest.Subset != "" {
			t.manual(rule, fmt.Sprintf("the destination picks subset %q (port-forward to the Service reaches any pod)", dest.Subset))
			continue
		}
		svc, ns, ok := istioHost(dest.Host, t.meta.Namespace)
		if !ok {
			t.manual(rule, fmt.Sprintf("destination %q is not a Service of this cluster", dest.Host))
			continue
		}
		for _, p := range prefixes {
			switch shadowed(covered, p) {
			case shadowFull:
				t.note("%s %s/%s %s: path %q is never reached (an earlier route covers it)", t.kind, t.meta.Namespace, t.meta.Name, rule, displayPrefix(p))
				continue
			case shadowString:
				t.manual(rule, fmt.Sprintf("path %q is taken by an earlier, shorter prefix in Istio (plain string match), but kubetunnel matches whole path segments", displayPrefix(p)))
				continue
			}
			if p != "" && p != "/" && !strings.HasSuffix(p, "/") {
				t.note("%s %s/%s %s: Istio prefix %q also matches %s<more> (e.g. %sx); kubetunnel matches %s and %s/... only",
					t.kind, t.meta.Namespace, t.meta.Name, rule, p, p, p, p, p)
			}
			var strip, err string
			switch {
			case h.Rewrite != nil && !isEmptyJSON(h.Rewrite.URIRegexRewrite):
				var noop bool
				strip, noop, err = regexStrip(p, h.Rewrite.URIRegexRewrite)
				if noop {
					t.note("%s %s/%s %s: uriRegexRewrite never matches a path under %q, so it is not replayed", t.kind, t.meta.Namespace, t.meta.Name, rule, displayPrefix(p))
				}
			case fromRegex[p] && rewriteURI(h) != "":
				// With a regex match, Istio's rewrite.uri replaces the
				// whole path, which strip_prefix cannot do.
				err = fmt.Sprintf("the route rewrites the whole path to %q (regex match)", rewriteURI(h))
			default:
				strip, err = stripFor(p, rewriteURI(h))
			}
			if err != "" {
				t.manual(rule, err)
				continue
			}
			t.add(pending{
				Backend: Backend{PathPrefix: normPrefix(p), StripPrefix: strip, Namespace: ns, Service: svc, Port: dest.Port.Number},
				rule:    t.kind + " " + t.meta.Namespace + "/" + t.meta.Name + " " + rule,
			})
		}
		covered = append(covered, prefixes...)
	}
	t.covered = covered
}

func rewriteURI(h vsHTTP) string {
	if h.Rewrite == nil {
		return ""
	}
	return h.Rewrite.URI
}

type shadow int

const (
	shadowNone shadow = iota
	// shadowFull: an earlier prefix takes every request for p in Istio
	// and in kubetunnel alike, so p can be dropped.
	shadowFull
	// shadowString: Istio's plain string match gives p's requests to an
	// earlier prefix that kubetunnel (whole segments) would not match.
	shadowString
)

// shadowed compares p with the prefixes of earlier routes. Istio takes the
// first route whose prefix is a plain string prefix of the path.
func shadowed(covered []string, p string) shadow {
	res := shadowNone
	for _, c := range covered {
		if !strings.HasPrefix(p, c) && c != "/" {
			continue
		}
		nc := normPrefix(c)
		if nc == "" || p == c || normPrefix(p) == nc || strings.HasPrefix(p, nc+"/") {
			return shadowFull
		}
		res = shadowString
	}
	return res
}

// stripFor maps a prefix rewrite onto strip_prefix. Only a rewrite to "/"
// (drop the matched prefix) has an equivalent; anything else is manual.
func stripFor(prefix, rewrite string) (string, string) {
	if rewrite == "" {
		return "", ""
	}
	np := normPrefix(prefix)
	if rewrite == "/" {
		return np, ""
	}
	return "", fmt.Sprintf("the route rewrites %q to %q (kubetunnel can only strip a prefix)", displayPrefix(prefix), rewrite)
}

// istioHost reads a destination host as <svc>, <svc>.<ns>,
// <svc>.<ns>.svc or <svc>.<ns>.svc.cluster.local. Anything else is not a
// Service of this cluster.
func istioHost(h, defaultNS string) (svc, ns string, ok bool) {
	h = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
	parts := strings.Split(h, ".")
	switch {
	case h == "" || strings.Contains(h, "*"):
		return "", "", false
	case len(parts) == 1:
		return parts[0], defaultNS, true
	case len(parts) == 2:
		return parts[0], parts[1], true
	case len(parts) == 3 && parts[2] == "svc":
		return parts[0], parts[1], true
	case len(parts) == 5 && parts[2] == "svc" && parts[3] == "cluster" && parts[4] == "local":
		return parts[0], parts[1], true
	}
	return "", "", false
}

// --- Gateway API HTTPRoute ---

type httpRouteObject struct {
	Spec struct {
		Hostnames []string        `json:"hostnames"`
		Rules     []httpRouteRule `json:"rules"`
	} `json:"spec"`
}

type httpRouteRule struct {
	Name    string                       `json:"name"`
	Matches []map[string]json.RawMessage `json:"matches"`
	Filters []struct {
		Type       string `json:"type"`
		URLRewrite *struct {
			Hostname string `json:"hostname"`
			Path     *struct {
				Type               string `json:"type"`
				ReplacePrefixMatch string `json:"replacePrefixMatch"`
				ReplaceFullPath    string `json:"replaceFullPath"`
			} `json:"path"`
		} `json:"urlRewrite"`
	} `json:"filters"`
	BackendRefs []struct {
		Group     string `json:"group"`
		Kind      string `json:"kind"`
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
		Port      int    `json:"port"`
	} `json:"backendRefs"`
}

func httpRouteHosts(raw json.RawMessage) []string {
	var o httpRouteObject
	_ = json.Unmarshal(raw, &o)
	return o.Spec.Hostnames
}

// httpRoute translates the rules. Gateway API already gives the longest
// path prefix precedence, as kubetunnel does.
func (t *translator) httpRoute(raw json.RawMessage, host string) {
	t.raw, t.meta = raw, metaOf(raw)
	var o httpRouteObject
	if err := json.Unmarshal(raw, &o); err != nil {
		t.manual("", fmt.Sprintf("could not parse the HTTPRoute: %v", err))
		return
	}
	for i, r := range o.Spec.Rules {
		rule := fmt.Sprintf("rules[%d]", i)
		if r.Name != "" {
			rule += " (" + r.Name + ")"
		}
		if len(r.BackendRefs) != 1 {
			if len(r.BackendRefs) == 0 {
				t.manual(rule, "the rule has no backend")
			} else {
				t.manual(rule, fmt.Sprintf("the rule splits traffic across %d backends (weights)", len(r.BackendRefs)))
			}
			continue
		}
		br := r.BackendRefs[0]
		if (br.Kind != "" && br.Kind != "Service") || br.Group != "" {
			t.manual(rule, fmt.Sprintf("the backend is a %s, not a Service", br.Kind))
			continue
		}
		rewrite, bad := "", ""
		for _, f := range r.Filters {
			switch f.Type {
			case "RequestHeaderModifier", "ResponseHeaderModifier", "RequestMirror":
				t.note("%s %s/%s %s: filter %s ignored", t.kind, t.meta.Namespace, t.meta.Name, rule, f.Type)
			case "URLRewrite":
				switch {
				case f.URLRewrite == nil:
				case f.URLRewrite.Hostname != "":
					bad = "the rule rewrites the hostname"
				case f.URLRewrite.Path != nil && f.URLRewrite.Path.Type == "ReplacePrefixMatch":
					rewrite = f.URLRewrite.Path.ReplacePrefixMatch
					if rewrite == "" {
						rewrite = "/"
					}
				case f.URLRewrite.Path != nil:
					bad = "the rule replaces the full path"
				}
			default:
				bad = "the rule uses filter " + f.Type
			}
		}
		if bad != "" {
			t.manual(rule, bad)
			continue
		}
		matches := r.Matches
		if len(matches) == 0 {
			matches = []map[string]json.RawMessage{{}}
		}
		var prefixes []string
		for _, m := range matches {
			if extra := keysBeyond(m, "path"); len(extra) > 0 {
				bad = "the rule matches on " + strings.Join(extra, ", ")
				break
			}
			if isEmptyJSON(m["path"]) {
				prefixes = append(prefixes, "/")
				continue
			}
			var pm struct {
				Type  string `json:"type"`
				Value string `json:"value"`
			}
			_ = json.Unmarshal(m["path"], &pm)
			if pm.Type == "" {
				pm.Type = "PathPrefix"
			}
			if pm.Value == "" {
				pm.Value = "/"
			}
			if pm.Type != "PathPrefix" {
				bad = fmt.Sprintf("the rule matches the path with %s %q (kubetunnel matches prefixes)", pm.Type, pm.Value)
				break
			}
			prefixes = append(prefixes, pm.Value)
		}
		if bad != "" {
			t.manual(rule, bad)
			continue
		}
		ns := br.Namespace
		if ns == "" {
			ns = t.meta.Namespace
		}
		for _, p := range prefixes {
			strip, err := stripFor(p, rewrite)
			if err != "" {
				t.manual(rule, err)
				continue
			}
			t.add(pending{
				Backend: Backend{PathPrefix: normPrefix(p), StripPrefix: strip, Namespace: ns, Service: br.Name, Port: br.Port},
				rule:    t.kind + " " + t.meta.Namespace + "/" + t.meta.Name + " " + rule,
			})
		}
	}
}

// --- Ingress ---

type ingressBackend struct {
	Service *struct {
		Name string `json:"name"`
		Port struct {
			Number int    `json:"number"`
			Name   string `json:"name"`
		} `json:"port"`
	} `json:"service"`
	Resource json.RawMessage `json:"resource"`
}

type ingressObject struct {
	Spec struct {
		DefaultBackend *ingressBackend `json:"defaultBackend"`
		Rules          []struct {
			Host string `json:"host"`
			HTTP *struct {
				Paths []struct {
					Path     string         `json:"path"`
					PathType string         `json:"pathType"`
					Backend  ingressBackend `json:"backend"`
				} `json:"paths"`
			} `json:"http"`
		} `json:"rules"`
	} `json:"spec"`
}

func ingressHosts(raw json.RawMessage) []string {
	var o ingressObject
	_ = json.Unmarshal(raw, &o)
	var out []string
	for _, r := range o.Spec.Rules {
		out = append(out, r.Host)
	}
	return out
}

// ingressManualAnnotations change routing in ways a prefix match cannot
// replay.
var ingressManualAnnotations = []string{"/rewrite-target", "/use-regex", "/canary"}

func (t *translator) ingress(raw json.RawMessage, host string) {
	t.raw, t.meta = raw, metaOf(raw)
	var o ingressObject
	if err := json.Unmarshal(raw, &o); err != nil {
		t.manual("", fmt.Sprintf("could not parse the Ingress: %v", err))
		return
	}
	for k, v := range t.meta.Annotations {
		for _, suffix := range ingressManualAnnotations {
			if strings.HasSuffix(k, suffix) && v != "false" {
				t.manual("", fmt.Sprintf("annotation %s=%q changes routing", k, v))
				return
			}
		}
	}
	add := func(rule, path string, b ingressBackend) {
		if b.Service == nil || !isEmptyJSON(b.Resource) {
			t.manual(rule, "the backend is not a Service")
			return
		}
		t.add(pending{
			Backend:  Backend{PathPrefix: normPrefix(path), Namespace: t.meta.Namespace, Service: b.Service.Name, Port: b.Service.Port.Number},
			PortName: b.Service.Port.Name,
			rule:     t.kind + " " + t.meta.Namespace + "/" + t.meta.Name + " " + rule,
		})
	}
	exact := false
	for _, r := range o.Spec.Rules {
		if strings.EqualFold(strings.TrimSuffix(r.Host, "."), host) {
			exact = true
		}
	}
	for i, r := range o.Spec.Rules {
		h := strings.ToLower(strings.TrimSuffix(r.Host, "."))
		if exact && h != host || !exact && !(strings.HasPrefix(h, "*.") && strings.HasSuffix(host, h[1:])) {
			continue
		}
		rule := fmt.Sprintf("rules[%d]", i)
		if r.HTTP == nil || len(r.HTTP.Paths) == 0 {
			if o.Spec.DefaultBackend == nil {
				t.manual(rule, "the rule has no paths and the Ingress no default backend")
				continue
			}
			add(rule+" (defaultBackend)", "/", *o.Spec.DefaultBackend)
			continue
		}
		for j, p := range r.HTTP.Paths {
			prule := fmt.Sprintf("%s.paths[%d]", rule, j)
			path := p.Path
			if path == "" {
				path = "/"
			}
			switch {
			case p.PathType == "Exact":
				t.manual(prule, fmt.Sprintf("exact path %q (kubetunnel matches prefixes)", path))
				continue
			case p.PathType != "Prefix" && strings.ContainsAny(path, `*()[]$^?+\|{}`):
				t.manual(prule, fmt.Sprintf("path %q looks like a regex", path))
				continue
			case !strings.HasPrefix(path, "/"):
				t.manual(prule, fmt.Sprintf("path %q does not start with /", path))
				continue
			}
			add(prule, path, p.Backend)
		}
	}
}
