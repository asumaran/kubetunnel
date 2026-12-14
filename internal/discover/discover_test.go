package discover

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// fakeKubectl serves the fixtures in testdata. errs maps a resource (or
// "service") to the stderr kubectl would print, as a failed run.
type fakeKubectl struct {
	t     *testing.T
	lists map[string]string // resource -> fixture file
	errs  map[string]string
	calls []string
}

func (f *fakeKubectl) Run(ctx context.Context, args ...string) ([]byte, error) {
	f.calls = append(f.calls, strings.Join(args, " "))
	var resource, name, ns string
	for i, a := range args {
		switch {
		case a == "get" && i+1 < len(args):
			resource = args[i+1]
			if resource == "service" && i+2 < len(args) {
				name = args[i+2]
			}
		case a == "-n" && i+1 < len(args):
			ns = args[i+1]
		}
	}
	if msg, ok := f.errs[resource]; ok {
		return nil, &CmdError{Args: args, Stderr: msg, Err: errors.New("exit status 1")}
	}
	if resource == "service" {
		var svcs map[string]json.RawMessage
		if err := json.Unmarshal(f.read("services.json"), &svcs); err != nil {
			f.t.Fatal(err)
		}
		raw, ok := svcs[ns+"/"+name]
		if !ok {
			return nil, &CmdError{Args: args, Stderr: `Error from server (NotFound): services "` + name + `" not found`, Err: errors.New("exit status 1")}
		}
		return raw, nil
	}
	file, ok := f.lists[resource]
	if !ok {
		return []byte(`{"items":[]}`), nil
	}
	return f.read(file), nil
}

func (f *fakeKubectl) read(name string) []byte {
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

func newFake(t *testing.T) *fakeKubectl {
	return &fakeKubectl{t: t, lists: map[string]string{
		"virtualservices.networking.istio.io":  "virtualservices.json",
		"httproutes.gateway.networking.k8s.io": "httproutes.json",
		"ingresses.networking.k8s.io":          "ingresses.json",
	}, errs: map[string]string{}}
}

func find(t *testing.T, k Kubectl, host string) *Result {
	t.Helper()
	res, err := Find(context.Background(), k, Options{Context: "ctx"}, host)
	if err != nil {
		t.Fatalf("Find(%s): %v", host, err)
	}
	return res
}

func manualReasons(r *Result) []string {
	var out []string
	for _, m := range r.Manual {
		out = append(out, m.Rule+": "+m.Reason)
	}
	return out
}

func TestVirtualServiceTranslation(t *testing.T) {
	res := find(t, newFake(t), "Shop.Example.Test")
	if len(res.Manual) != 0 {
		t.Fatalf("unexpected manual: %v", manualReasons(res))
	}
	want := []Backend{
		{PathPrefix: "/api", StripPrefix: "/api", Namespace: "web", Service: "api", Port: 8080},
		{PathPrefix: "/static", Namespace: "cdn", Service: "static", Port: 80},
		{PathPrefix: "/assets", Namespace: "cdn", Service: "static", Port: 80},
		{Namespace: "web", Service: "frontend", Port: 80},
	}
	if !reflect.DeepEqual(res.Backends, want) {
		t.Fatalf("backends:\n got %+v\nwant %+v", res.Backends, want)
	}
	if len(res.Routes) != 1 || res.Routes[0] != (Route{Kind: "VirtualService", Namespace: "web", Name: "shop"}) {
		t.Fatalf("routes = %+v", res.Routes)
	}
	notes := strings.Join(res.Notes, "\n")
	if !strings.Contains(notes, `"/api/v2" is never reached`) || !strings.Contains(notes, "header manipulation ignored") {
		t.Fatalf("notes = %s", notes)
	}
}

func TestVirtualServiceManualCases(t *testing.T) {
	res := find(t, newFake(t), "odd.example.test")
	reasons := strings.Join(manualReasons(res), "\n")
	for _, want := range []string{
		"(regex): the route matches the path by regex \"^/r/[0-9]+\" (not a literal prefix",
		"(canary): the route splits traffic across 2 destinations",
		"(by-header): the route matches on headers",
		"(exact): the route matches the exact path \"/health\"",
		"(external): destination \"api.partner.example.com\" is not a Service",
		"(rewrite): the route rewrites \"/old\" to \"/new\"",
		"(headless): Service web/headless has no selector",
		"(redirect): the route is a redirect",
	} {
		if !strings.Contains(reasons, want) {
			t.Errorf("missing manual %q in:\n%s", want, reasons)
		}
	}
	if len(res.Manual) != 8 {
		t.Errorf("manual count = %d:\n%s", len(res.Manual), reasons)
	}
	// What did translate is still listed, for context.
	if len(res.Backends) != 1 || res.Backends[0].Service != "frontend" {
		t.Errorf("backends = %+v", res.Backends)
	}
	for _, m := range res.Manual {
		if len(m.Object) == 0 {
			t.Errorf("manual %q has no object", m.Reason)
		}
	}
}

func TestManualObjectIsTrimmed(t *testing.T) {
	res := find(t, newFake(t), "twin.example.test")
	if len(res.Manual) != 2 || !strings.Contains(res.Manual[0].Reason, "2 VirtualServices serve twin.example.test with overlapping paths") {
		t.Fatalf("manual = %v", manualReasons(res))
	}
	res = find(t, newFake(t), "odd.example.test")
	obj := string(res.Manual[0].Object)
	if !strings.Contains(obj, `"odd"`) {
		t.Fatalf("object = %s", obj)
	}
	// The shop VS carries managedFields and last-applied; trim drops them.
	raw := []byte(`{"metadata":{"name":"x","managedFields":[1],"annotations":{"kubectl.kubernetes.io/last-applied-configuration":"{}"}}}`)
	if got := string(trim(raw)); strings.Contains(got, "managedFields") || strings.Contains(got, "last-applied") {
		t.Fatalf("trim kept bulk: %s", got)
	}
}

func TestVirtualServicesMergeWhenDisjoint(t *testing.T) {
	res := find(t, newFake(t), "split.example.test")
	want := []Backend{
		{PathPrefix: "/a", StripPrefix: "/a", Namespace: "web", Service: "api", Port: 8080},
		{PathPrefix: "/b", Namespace: "cdn", Service: "static", Port: 80},
	}
	if len(res.Manual) != 0 || !reflect.DeepEqual(res.Backends, want) || len(res.Routes) != 2 {
		t.Fatalf("backends %+v routes %+v manual %v", res.Backends, res.Routes, manualReasons(res))
	}
}

func TestRewriteReasons(t *testing.T) {
	reasons := strings.Join(manualReasons(find(t, newFake(t), "rx.example.test")), "\n")
	for _, want := range []string{
		`(regex-rewrite): the route rewrites the path with a regex (uriRegexRewrite "^/v1(.*)$" -> "/x\\1")`,
		`(authority): the route rewrites the authority to "api.web.svc.cluster.local"`,
	} {
		if !strings.Contains(reasons, want) {
			t.Errorf("missing %q in:\n%s", want, reasons)
		}
	}
}

func TestOverlap(t *testing.T) {
	cases := []struct {
		sets [][]string
		want bool
	}{
		{[][]string{{"/a"}, {"/b"}}, false},
		{[][]string{{"/a"}, {"/ab"}}, true},
		{[][]string{{""}, {"/b"}}, true},
		{[][]string{{"/a", "/c"}, {"/b"}, {"/d"}}, false},
		{[][]string{{"/a"}, {"/a"}}, true},
	}
	for _, c := range cases {
		if got := overlap(c.sets); got != c.want {
			t.Errorf("overlap(%v) = %v", c.sets, got)
		}
	}
}

func TestWildcardHost(t *testing.T) {
	res := find(t, newFake(t), "a.wild.example.test")
	if len(res.Backends) != 1 || res.Backends[0].Service != "frontend" || res.Backends[0].Port != 80 {
		t.Fatalf("backends = %+v manual = %v", res.Backends, manualReasons(res))
	}
}

func TestHTTPRouteTranslation(t *testing.T) {
	res := find(t, newFake(t), "gw.example.test")
	want := []Backend{
		{PathPrefix: "/contentful", StripPrefix: "/contentful", Namespace: "web", Service: "contentful", Port: 80},
		{PathPrefix: "/stores", Namespace: "cdn", Service: "stores", Port: 8080},
		{Namespace: "web", Service: "frontend", Port: 80},
	}
	if !reflect.DeepEqual(res.Backends, want) {
		t.Fatalf("backends:\n got %+v\nwant %+v", res.Backends, want)
	}
	if len(res.Manual) != 1 || !strings.Contains(res.Manual[0].Reason, `Exact "/ping"`) {
		t.Fatalf("manual = %v", manualReasons(res))
	}
	if !strings.Contains(strings.Join(res.Notes, "\n"), "RequestHeaderModifier ignored") {
		t.Fatalf("notes = %v", res.Notes)
	}
}

func TestIngressTranslation(t *testing.T) {
	res := find(t, newFake(t), "ing.example.test")
	want := []Backend{
		{Namespace: "web", Service: "frontend", Port: 80},
		{PathPrefix: "/admin", Namespace: "web", Service: "api", Port: 8080},
	}
	if len(res.Manual) != 0 || !reflect.DeepEqual(res.Backends, want) {
		t.Fatalf("backends:\n got %+v\nwant %+v\nmanual %v", res.Backends, want, manualReasons(res))
	}
	res = find(t, newFake(t), "rw.example.test")
	if len(res.Manual) != 1 || !strings.Contains(res.Manual[0].Reason, "rewrite-target") {
		t.Fatalf("manual = %v", manualReasons(res))
	}
}

func TestMissingCRDFallsThrough(t *testing.T) {
	k := newFake(t)
	k.errs["virtualservices.networking.istio.io"] = `error: the server doesn't have a resource type "virtualservices"`
	k.errs["httproutes.gateway.networking.k8s.io"] = `error: the server doesn't have a resource type "httproutes"`
	res := find(t, k, "ing.example.test")
	if len(res.Routes) != 1 || res.Routes[0].Kind != "Ingress" {
		t.Fatalf("routes = %+v", res.Routes)
	}
	if len(res.Notes) != 2 {
		t.Fatalf("notes = %v", res.Notes)
	}
}

func TestAuthErrorIsNotNotFound(t *testing.T) {
	for _, stderr := range []string{
		`Error from server (Forbidden): virtualservices.networking.istio.io is forbidden: User "u" cannot list resource`,
		`error: You must be logged in to the server (Unauthorized)`,
		`Unable to connect to the server: dial tcp 10.0.0.1:443: i/o timeout`,
	} {
		k := newFake(t)
		k.errs["virtualservices.networking.istio.io"] = stderr
		_, err := Find(context.Background(), k, Options{Context: "ctx"}, "ing.example.test")
		if err == nil || errors.Is(err, ErrNoRoute) || !strings.Contains(err.Error(), stderr) {
			t.Errorf("stderr %q: err = %v", stderr, err)
		}
	}
}

func TestNoRoute(t *testing.T) {
	_, err := Find(context.Background(), newFake(t), Options{Context: "ctx"}, "nothing.example.test")
	if !errors.Is(err, ErrNoRoute) {
		t.Fatalf("err = %v", err)
	}
}

func TestNamespaceScopesTheSearch(t *testing.T) {
	k := newFake(t)
	if _, err := Find(context.Background(), k, Options{Context: "ctx", Namespace: "web"}, "shop.example.test"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(k.calls[0], "-n web") || strings.Contains(k.calls[0], "-A") ||
		!strings.Contains(k.calls[0], "--context=ctx") {
		t.Fatalf("first call = %q", k.calls[0])
	}
}

func TestIstioHost(t *testing.T) {
	cases := []struct {
		in, svc, ns string
		ok          bool
	}{
		{"api", "api", "def", true},
		{"api.other", "api", "other", true},
		{"api.other.svc", "api", "other", true},
		{"api.other.svc.cluster.local", "api", "other", true},
		{"api.other.svc.cluster.local.", "api", "other", true},
		{"api.example.com.au", "", "", false},
		{"*.local", "", "", false},
	}
	for _, c := range cases {
		svc, ns, ok := istioHost(c.in, "def")
		if svc != c.svc || ns != c.ns || ok != c.ok {
			t.Errorf("istioHost(%q) = %q %q %v", c.in, svc, ns, ok)
		}
	}
}

// ing.example.test has a VirtualService without gateways (mesh only, by
// Istio's default) and the Ingress that really serves it.
func TestImplicitMeshVirtualServiceIsIgnored(t *testing.T) {
	res := find(t, newFake(t), "ing.example.test")
	if len(res.Routes) != 1 || res.Routes[0].Kind != "Ingress" {
		t.Fatalf("routes = %+v", res.Routes)
	}
}

func TestMeshOnlyVirtualServiceIsIgnored(t *testing.T) {
	_, err := Find(context.Background(), newFake(t), Options{Context: "ctx"}, "mesh.example.test")
	if !errors.Is(err, ErrNoRoute) {
		t.Fatalf("err = %v", err)
	}
}

func TestPrefixBoundariesAndGatewayMatches(t *testing.T) {
	res := find(t, newFake(t), "edges.example.test")
	reasons := strings.Join(manualReasons(res), "\n")
	for _, want := range []string{
		`(apidocs): path "/apidocs" is taken by an earlier, shorter prefix in Istio`,
		"(mesh-rule): the route matches on gateways",
	} {
		if !strings.Contains(reasons, want) {
			t.Errorf("missing %q in:\n%s", want, reasons)
		}
	}
	if !strings.Contains(strings.Join(res.Notes, "\n"), `Istio prefix "/api" also matches`) {
		t.Errorf("notes = %v", res.Notes)
	}
}

func TestServiceReadErrorStopsDiscovery(t *testing.T) {
	k := newFake(t)
	k.errs["service"] = `Error from server (Forbidden): services "frontend" is forbidden`
	_, err := Find(context.Background(), k, Options{Context: "ctx"}, "shop.example.test")
	if err == nil || errors.Is(err, ErrNoRoute) || !strings.Contains(err.Error(), "Forbidden") {
		t.Fatalf("err = %v", err)
	}
}

func TestRegexPrefix(t *testing.T) {
	for _, c := range []struct {
		expr, want string
		ok         bool
	}{
		{`^/api(.*)$`, "/api", true},
		{`/api(.*)`, "/api", true},
		{`^/api.*`, "/api", true},
		{`^/api/.*$`, "/api/", true},
		{`^\/a\/b\/(c)(.*)`, "/a/b/c", true},
		{`^\/a\/(b\/c)(.*)`, "/a/b/c", true},
		{`^\/a\.json(.*)`, "/a.json", true},
		{`^/api`, "", false},                    // exact, no tail
		{`^/api(.*)/x`, "", false},              // something after the tail
		{`^/r/[0-9]+`, "", false},               // class
		{`^/r/[0-9]+(.*)`, "", false},           // class in the literal
		{`^/en(/shop/[a-z]*)?/(.*)`, "", false}, // optional group
		{`^/(a|b)(.*)`, "", false},              // alternation
		{`(?i)^/api(.*)`, "", false},            // case folding
		{`^api(.*)`, "", false},                 // not a path
		{`^/a.c(.*)`, "", false},                // unescaped dot
		{`^/api(.+)`, "", false},                // needs at least one more char
		{`([`, "", false},
	} {
		got, ok := regexPrefix(c.expr)
		if got != c.want || ok != c.ok {
			t.Errorf("regexPrefix(%q) = %q, %v; want %q, %v", c.expr, got, ok, c.want, c.ok)
		}
	}
}

func TestRegexStrip(t *testing.T) {
	for _, c := range []struct {
		prefix, match, rewrite string
		strip                  string
		noop                   bool
		bad                    string
	}{
		{"/api", `^/api(.*)$`, `\1`, "/api", false, ""},
		{"/api", `^/api(.*)`, `\1`, "/api", false, ""},
		{"/api/", `^/api/(.*)$`, `/\1`, "/api", false, ""},
		{"/api", `^\/api\/(.*)$`, `/\1`, "/api", false, ""},
		{"/api", `^/(api)(.*)$`, `\2`, "", false, "rewrites the path with a regex"}, // literal in a group: not read
		{"/api", `^/api(.*)$`, `/\1`, "", false, "rewrites the path with a regex"},  // would give //x
		{"/api/", `^/api/(.*)$`, `\1`, "", false, "rewrites the path with a regex"}, // would give x
		{"/api", `^/api(.*)$`, `\2`, "", false, "rewrites the path with a regex"},
		{"/api/v1", `^/api(.*)$`, `\1`, "/api", false, ""}, // strips a leading segment of the route
		{"/api", `^/v1(.*)$`, `\1`, "", true, ""},          // never fires on /api
		{"/api", `/api(.*)`, `\1`, "", false, "not anchored"},
		{"/docs/guide", `^/v[0-9]+[a-zA-Z0-9]*(.*)$`, `\1`, "", true, ""},
		{"/docs/guide", `^/d[0-9]+(.*)$`, `\1`, "", true, ""},
		{"/d1/guide", `^/d[0-9]+(.*)$`, `\1`, "/d1", false, ""}, // drops the first segment
		{"/v2/a/b", `^/v[0-9]+[a-zA-Z0-9]*(.*)$`, `\1`, "/v2", false, ""},
		{"/v2", `^/v[0-9]+[a-zA-Z0-9]*(.*)$`, `\1`, "/v2", false, ""},
		{"/v2x/a", `^/v[0-9]+(.*)$`, `\1`, "", false, "rewrites the path with a regex"},    // stops mid-segment
		{"/v2/a", `^/v[0-9/]+(.*)$`, `\1`, "", false, "rewrites the path with a regex"},    // class takes "/"
		{"/v2/a", `^/v.+?(.*)$`, `\1`, "", false, "rewrites the path with a regex"},        // any char
		{"/v2/a", `^/v[0-9]+(.*)$`, `/\1`, "", false, "rewrites the path with a regex"},    // would give //a
		{"/v2/a", `^/v[0-9]+(.*)$`, `\2`, "", false, "rewrites the path with a regex"},     // wrong group
		{"/V2/a", `(?i)^/v[0-9]+(.*)$`, `\1`, "", false, "rewrites the path with a regex"}, // case folding
		{"/docs", `^/doc(s|x)(.*)$`, `\2`, "", false, "rewrites the path with a regex"},    // cannot read it
		{"", `^/v[0-9]+(.*)$`, `\1`, "", false, "rewrites the path with a regex"},          // catch-all
	} {
		raw, _ := json.Marshal(map[string]string{"match": c.match, "rewrite": c.rewrite})
		strip, noop, why := regexStrip(c.prefix, raw)
		if strip != c.strip || noop != c.noop || (c.bad == "") != (why == "") || !strings.Contains(why, c.bad) {
			t.Errorf("regexStrip(%q, %q -> %q) = %q, %v, %q", c.prefix, c.match, c.rewrite, strip, noop, why)
		}
	}
}

func TestRegexRoutesTranslate(t *testing.T) {
	res := find(t, newFake(t), "rgx.example.test")
	want := []Backend{
		{PathPrefix: "/api", StripPrefix: "/api", Namespace: "web", Service: "frontend", Port: 80},
		{PathPrefix: "/static", StripPrefix: "/static", Namespace: "web", Service: "frontend", Port: 80},
		{PathPrefix: "/a/b/c", Namespace: "web", Service: "frontend", Port: 80},
		{PathPrefix: "/docs/guide", Namespace: "web", Service: "frontend", Port: 80},
		{PathPrefix: "/v2/orders", StripPrefix: "/v2", Namespace: "web", Service: "frontend", Port: 80},
	}
	if !reflect.DeepEqual(res.Backends, want) {
		t.Fatalf("backends:\n got %+v\nwant %+v", res.Backends, want)
	}
	reasons := strings.Join(manualReasons(res), "\n")
	if len(res.Manual) != 2 || !strings.Contains(reasons, "(optional)") || !strings.Contains(reasons, "(class)") {
		t.Fatalf("manual = %s", reasons)
	}
	notes := strings.Join(res.Notes, "\n")
	for _, n := range []string{
		`Istio prefix "/api" also matches /api<more>`,
		`uriRegexRewrite never matches a path under "/docs/guide"`,
	} {
		if !strings.Contains(notes, n) {
			t.Errorf("missing note %q in:\n%s", n, notes)
		}
	}
}

// A wildcard VirtualService with only tcp routes, in another namespace, must
// not hide the HTTPRoute that lists the hostname exactly. The HTTPRoute's
// backend is a headless Service with a selector: a valid target, with a note.
func TestTCPWildcardVirtualServiceDoesNotShadowExactHTTPRoute(t *testing.T) {
	res := find(t, newFake(t), "app.stage.example.com")
	if len(res.Manual) != 0 {
		t.Fatalf("unexpected manual: %v", manualReasons(res))
	}
	want := []Backend{{Namespace: "shop", Service: "app-exposer", Port: 80}}
	if !reflect.DeepEqual(res.Backends, want) {
		t.Fatalf("backends:\n got %+v\nwant %+v", res.Backends, want)
	}
	if len(res.Routes) != 1 || res.Routes[0] != (Route{Kind: "HTTPRoute", Namespace: "shop", Name: "app-exposer"}) {
		t.Fatalf("routes = %+v", res.Routes)
	}
	notes := strings.Join(res.Notes, "\n")
	for _, n := range []string{
		"VirtualService comms/sftp-wild skipped: it has no http routes (tcp or tls only)",
		"Service shop/app-exposer is a headless Service: port-forward picks one of its pods",
	} {
		if !strings.Contains(notes, n) {
			t.Errorf("missing note %q in:\n%s", n, notes)
		}
	}
}

// With nothing else serving the host, a tcp-only wildcard VirtualService is
// not a route: the result is "no route", with the skip noted.
func TestTCPOnlyVirtualServiceAloneIsNoRoute(t *testing.T) {
	res, err := Find(context.Background(), newFake(t), Options{Context: "ctx"}, "other.stage.example.com")
	if !errors.Is(err, ErrNoRoute) {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(strings.Join(res.Notes, "\n"), "comms/sftp-wild skipped") {
		t.Fatalf("notes = %v", res.Notes)
	}
}

// The inverse: an exact VirtualService beats a wildcard HTTPRoute, even
// though HTTPRoute is the kind listed later.
func TestExactVirtualServiceBeatsWildcardHTTPRoute(t *testing.T) {
	res := find(t, newFake(t), "api.edge.example.com")
	want := []Backend{{Namespace: "web", Service: "api", Port: 8080}}
	if len(res.Manual) != 0 || !reflect.DeepEqual(res.Backends, want) {
		t.Fatalf("backends %+v manual %v", res.Backends, manualReasons(res))
	}
	if len(res.Routes) != 1 || res.Routes[0].Kind != "VirtualService" {
		t.Fatalf("routes = %+v", res.Routes)
	}
	for _, n := range res.Notes {
		if strings.Contains(n, "headless") {
			t.Errorf("unexpected headless note: %s", n)
		}
	}
}

// An exact VirtualService that only passes TLS through is skipped; the
// wildcard HTTPRoute that does serve HTTP is used.
func TestExactTLSOnlyVirtualServiceFallsBackToWildcard(t *testing.T) {
	res := find(t, newFake(t), "tls.edge.example.com")
	want := []Backend{{Namespace: "web", Service: "frontend", Port: 80}}
	if len(res.Manual) != 0 || !reflect.DeepEqual(res.Backends, want) {
		t.Fatalf("backends %+v manual %v", res.Backends, manualReasons(res))
	}
	if len(res.Routes) != 1 || res.Routes[0] != (Route{Kind: "HTTPRoute", Namespace: "web", Name: "edge-wild"}) {
		t.Fatalf("routes = %+v", res.Routes)
	}
	if !strings.Contains(strings.Join(res.Notes, "\n"), "VirtualService web/tls-pass skipped") {
		t.Fatalf("notes = %v", res.Notes)
	}
}

// An HTTP wildcard VirtualService still serves a host no other kind lists
// exactly, and loses to one that does, with a note.
func TestWildcardVirtualServiceLosesToExactLaterKind(t *testing.T) {
	k := newFake(t)
	k.lists["httproutes.gateway.networking.k8s.io"] = "httproutes-wild-exact.json"
	res := find(t, k, "b.wild.example.test")
	if len(res.Routes) != 1 || res.Routes[0].Kind != "HTTPRoute" {
		t.Fatalf("routes = %+v", res.Routes)
	}
	if !strings.Contains(strings.Join(res.Notes, "\n"), "VirtualService web/wild matches only by wildcard; the HTTPRoute that lists the hostname exactly wins") {
		t.Fatalf("notes = %v", res.Notes)
	}
	res = find(t, k, "a.wild.example.test")
	if len(res.Routes) != 1 || res.Routes[0] != (Route{Kind: "VirtualService", Namespace: "web", Name: "wild"}) {
		t.Fatalf("routes = %+v", res.Routes)
	}
}

// Between wildcard matches the more specific one wins whatever the kind;
// a broader wildcard in a later kind loses to the earlier, narrower one.
func TestMoreSpecificWildcardWinsAcrossKinds(t *testing.T) {
	k := newFake(t)
	k.lists["httproutes.gateway.networking.k8s.io"] = "httproutes-wild-exact.json"
	res := find(t, k, "x.deep.wild.example.test")
	if len(res.Routes) != 1 || res.Routes[0] != (Route{Kind: "HTTPRoute", Namespace: "web", Name: "deep"}) {
		t.Fatalf("routes = %+v", res.Routes)
	}
	if !strings.Contains(strings.Join(res.Notes, "\n"), "VirtualService web/wild matches only by wildcard; the more specific wildcard of the HTTPRoute wins") {
		t.Fatalf("notes = %v", res.Notes)
	}
	// *.example.test (HTTPRoute broad) is broader than *.wild.example.test.
	res = find(t, k, "c.wild.example.test")
	if len(res.Routes) != 1 || res.Routes[0] != (Route{Kind: "VirtualService", Namespace: "web", Name: "wild"}) {
		t.Fatalf("routes = %+v", res.Routes)
	}
	if !strings.Contains(strings.Join(res.Notes, "\n"), "HTTPRoute web/broad matches only by wildcard") {
		t.Fatalf("notes = %v", res.Notes)
	}
}

// A later kind that cannot be listed may hold the exact match, so its error
// stops the search even with a wildcard candidate; the notes so far survive.
func TestListErrorAfterWildcardCandidateStops(t *testing.T) {
	k := newFake(t)
	k.errs["ingresses.networking.k8s.io"] = `Error from server (Forbidden): ingresses.networking.k8s.io is forbidden`
	res, err := Find(context.Background(), k, Options{Context: "ctx"}, "other.stage.example.com")
	if err == nil || errors.Is(err, ErrNoRoute) || !strings.Contains(err.Error(), "Forbidden") {
		t.Fatalf("err = %v", err)
	}
	if res == nil || !strings.Contains(strings.Join(res.Notes, "\n"), "comms/sftp-wild skipped") {
		t.Fatalf("res = %+v", res)
	}
}
