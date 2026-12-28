package executors

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloud66/janitor/core"
)

const (
	gcpOldTimestamp = "2024-01-01T00:00:00.000-08:00"
	testGCPZone     = "zones/us-central1-a"
)

// fakeGCPNetwork imitates the parts of Google's API that load balancers use. Like the
// real one, it refuses to delete a resource in use, and a delete only lands once waited for.
type fakeGCPNetwork struct {
	mu        sync.Mutex
	resources map[string]map[string]any // "global/urlMaps/<name>" or "zones/<zone>/instanceGroups/<name>"
	uses      map[string][]string       // resource path → paths it references
	deleted   []string                  // in the order the deletes landed
	calls     []string                  // every non-GET request

	// intercept sees every request first, as "<method> <path>" plus any "?pageToken=<token>".
	// a status code other than 0 is answered with the body; 0 lets the fake answer as usual
	intercept func(call string) (int, map[string]any)
}

func newFakeGCPNetwork(t *testing.T) (*fakeGCPNetwork, context.Context) {
	t.Helper()
	fake := &fakeGCPNetwork{
		resources: map[string]map[string]any{},
		uses:      map[string][]string{},
	}
	ts := httptest.NewServer(fake)
	t.Cleanup(ts.Close)
	return fake, newGCPCtx(ts)
}

// add registers a resource; uses lists the paths it references.
func (f *fakeGCPNetwork) add(path string, fields map[string]any, uses ...string) {
	resource := map[string]any{"name": path[strings.LastIndex(path, "/")+1:], "creationTimestamp": gcpOldTimestamp}
	for key, value := range fields {
		resource[key] = value
	}
	f.resources[path] = resource
	f.uses[path] = uses
}

// addLoadBalancer registers every part Cloud 66 creates, including the ones for HTTPS.
func (f *fakeGCPNetwork) addLoadBalancer(name string, instances int) {
	group := testGCPZone + "/instanceGroups/" + name + "-instancegroup"
	global := func(kind, suffix string) string { return "global/" + kind + "/" + name + "-" + suffix }

	f.add(group, map[string]any{"size": instances})
	f.add(global("httpHealthChecks", "healthcheck"), nil)
	f.add(global("backendServices", "service"),
		map[string]any{"backends": []any{map[string]any{"group": gcpTestURL(group)}}},
		group, global("httpHealthChecks", "healthcheck"))
	f.add(global("urlMaps", "urlmap"),
		map[string]any{"defaultService": gcpTestURL(global("backendServices", "service"))},
		global("backendServices", "service"))
	f.add(global("addresses", "reservedip"), gcpTestLabels())
	f.add(global("sslCertificates", "ssl-qwert"), nil)
	f.add(global("targetHttpProxies", "httpproxy"),
		map[string]any{"urlMap": gcpTestURL(global("urlMaps", "urlmap"))},
		global("urlMaps", "urlmap"))
	f.add(global("targetHttpsProxies", "httpsproxy"),
		map[string]any{"urlMap": gcpTestURL(global("urlMaps", "urlmap"))},
		global("urlMaps", "urlmap"), global("sslCertificates", "ssl-qwert"))
	f.add(global("forwardingRules", "httprule"),
		map[string]any{"target": gcpTestURL(global("targetHttpProxies", "httpproxy"))},
		global("targetHttpProxies", "httpproxy"), global("addresses", "reservedip"))
	f.add(global("forwardingRules", "httpsrule"),
		map[string]any{"target": gcpTestURL(global("targetHttpsProxies", "httpsproxy"))},
		global("targetHttpsProxies", "httpsproxy"), global("addresses", "reservedip"))
}

// gcpTestLabels are the fields of a reserved IP that Cloud 66 labelled, plus any extra "key", "value" pairs.
func gcpTestLabels(extra ...string) map[string]any {
	labels := map[string]any{"c66-stack": "shop"}
	for i := 0; i+1 < len(extra); i += 2 {
		labels[extra[i]] = extra[i+1]
	}
	return map[string]any{"labels": labels}
}

// testGCPLoadBalancer is what main hands back for a load balancer made by addLoadBalancer.
func testGCPLoadBalancer(name string) core.LoadBalancer {
	return core.LoadBalancer{Name: name, Tags: []string{"c66-stack=shop"}}
}

func gcpTestURL(path string) string {
	return "https://www.googleapis.com/compute/v1/projects/test-project/" + path
}

// gcpTestListing is the path that lists every part of one kind.
func gcpTestListing(kind string) string {
	if kind == gcpKindInstanceGroup {
		return "aggregated/" + kind
	}
	return "global/" + kind
}

func (f *fakeGCPNetwork) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	path := strings.TrimPrefix(r.URL.Path, "/projects/test-project/")
	call := r.Method + " " + path
	if r.Method != http.MethodGet {
		f.calls = append(f.calls, call)
	}
	if token := r.URL.Query().Get("pageToken"); token != "" {
		call += "?pageToken=" + token
	}
	if f.intercept != nil {
		if code, body := f.intercept(call); code != 0 {
			f.reply(w, code, body)
			return
		}
	}

	switch {
	case r.Method == http.MethodGet:
		f.reply(w, http.StatusOK, f.listing(path))
	case r.Method == http.MethodDelete:
		f.serveDelete(w, path)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/wait"):
		f.serveWait(w, path)
	default:
		f.reply(w, http.StatusNotImplemented, map[string]any{})
	}
}

// listing builds the answer to a list request.
func (f *fakeGCPNetwork) listing(path string) map[string]any {
	if path == "aggregated/instanceGroups" {
		groups := map[string]any{"instanceGroups": f.list(testGCPZone + "/instanceGroups/")}
		return map[string]any{"items": map[string]any{testGCPZone: groups}}
	}
	return map[string]any{"items": f.list(path + "/")}
}

// editListing changes the answer to one list request before it is sent.
func (f *fakeGCPNetwork) editListing(listing string, edit func(page map[string]any)) {
	f.intercept = func(call string) (int, map[string]any) {
		if call != "GET "+listing {
			return 0, nil
		}
		page := f.listing(listing)
		edit(page)
		return http.StatusOK, page
	}
}

// warnAboutZone adds a zone to the instance group listing that has a warning instead of groups.
func (f *fakeGCPNetwork) warnAboutZone(code string) {
	f.editListing("aggregated/instanceGroups", func(page map[string]any) {
		page["items"].(map[string]any)["zones/europe-west2-c"] = map[string]any{
			"warning": map[string]any{"code": code, "message": "nothing from this zone"},
		}
	})
}

// deletes counts the delete requests, whether or not they succeeded.
func (f *fakeGCPNetwork) deletes() int {
	count := 0
	for _, call := range f.calls {
		if strings.HasPrefix(call, "DELETE ") {
			count++
		}
	}
	return count
}

func (f *fakeGCPNetwork) list(prefix string) []any {
	items := []any{}
	for path, resource := range f.resources {
		if strings.HasPrefix(path, prefix) {
			items = append(items, resource)
		}
	}
	return items
}

func (f *fakeGCPNetwork) serveDelete(w http.ResponseWriter, path string) {
	if _, ok := f.resources[path]; !ok {
		f.reply(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": 404, "message": path + " was not found"}})
		return
	}
	for user, used := range f.uses {
		for _, target := range used {
			if target == path {
				f.reply(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": 400, "message": path + " is already being used by " + user}})
				return
			}
		}
	}
	// the operation name carries the path, so that the wait knows what to remove
	f.reply(w, http.StatusOK, map[string]any{"name": strings.ReplaceAll(path, "/", "."), "status": "RUNNING"})
}

func (f *fakeGCPNetwork) serveWait(w http.ResponseWriter, path string) {
	parts := strings.Split(strings.TrimSuffix(path, "/wait"), "/")
	operation := parts[len(parts)-1]
	resource := strings.ReplaceAll(operation, ".", "/")
	segments := strings.Split(resource, "/")
	scope := strings.Join(segments[:len(segments)-2], "/")
	if !strings.HasPrefix(path, scope+"/operations/") {
		f.reply(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": 404, "message": "no such operation in this scope"}})
		return
	}
	delete(f.resources, resource)
	delete(f.uses, resource)
	f.deleted = append(f.deleted, resource)
	f.reply(w, http.StatusOK, map[string]any{"name": operation, "status": "DONE"})
}

func (f *fakeGCPNetwork) reply(w http.ResponseWriter, code int, body map[string]any) {
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(body)
}

func gcpLoadBalancersByName(t *testing.T, ctx context.Context) map[string]core.LoadBalancer {
	t.Helper()
	loadBalancers, err := GoogleCloud{}.LoadBalancersGet(ctx, false)
	if err != nil {
		t.Fatalf("LoadBalancersGet: %v", err)
	}
	byName := map[string]core.LoadBalancer{}
	for _, loadBalancer := range loadBalancers {
		byName[loadBalancer.Name] = loadBalancer
	}
	if len(byName) != len(loadBalancers) {
		t.Fatalf("a load balancer is listed twice: %+v", loadBalancers)
	}
	return byName
}

func TestGoogleCloud_LoadBalancersGet_GroupsParts(t *testing.T) {
	fake, ctx := newFakeGCPNetwork(t)
	fake.addLoadBalancer("lb1-abc", 0)
	fake.addLoadBalancer("lb2-xyz", 2)
	// a half-finished delete can leave a single part behind, and a reserved IP is billed
	fake.add("global/addresses/lb3-old-reservedip", gcpTestLabels())
	for _, foreign := range []string{
		"global/forwardingRules/my-rule", "global/addresses/office-reservedip", "global/urlMaps/lb-abc-urlmap",
		"global/backendServices/lb4-abcd-service", "global/backendServices/lb4-abc-service-v2", "global/urlMaps/mylb4-abc-urlmap",
	} {
		fake.add(foreign, nil)
	}

	byName := gcpLoadBalancersByName(t, ctx)

	if len(byName) != 3 {
		t.Fatalf("want lb1-abc, lb2-xyz and lb3-old only, got %v", byName)
	}
	for name, want := range map[string]int{"lb1-abc": 0, "lb2-xyz": 2, "lb3-old": 0} {
		got := byName[name]
		if got.InstanceCount != want {
			t.Errorf("%s: want %d instances, got %d", name, want, got.InstanceCount)
		}
		if got.Age < 1 || got.Region != "global" || got.Type != "googlecloud" {
			t.Errorf("%s: unexpected age/region/type: %+v", name, got)
		}
		if got.KeepReason != "" {
			t.Errorf("%s: want nothing against a delete, got %q", name, got.KeepReason)
		}
	}
}

func TestGoogleCloud_LoadBalancersGet_CountsEveryBackend(t *testing.T) {
	fake, ctx := newFakeGCPNetwork(t)
	fake.addLoadBalancer("lb1-abc", 0)
	extra := testGCPZone + "/instanceGroups/added-by-hand"
	fake.add(extra, map[string]any{"size": 3})
	fake.resources["global/backendServices/lb1-abc-service"]["backends"] = []any{
		map[string]any{"group": gcpTestURL(testGCPZone + "/instanceGroups/lb1-abc-instancegroup")},
		map[string]any{"group": gcpTestURL(extra)},
	}
	// both groups hold servers, so a count that overwrites instead of adding is always wrong
	fake.resources[testGCPZone+"/instanceGroups/lb1-abc-instancegroup"]["size"] = 2
	// no backend service left, but the group still holds a server
	fake.add(testGCPZone+"/instanceGroups/lb2-xyz-instancegroup", map[string]any{"size": 1})

	byName := gcpLoadBalancersByName(t, ctx)

	if got := byName["lb1-abc"].InstanceCount; got != 5 {
		t.Errorf("want 2 instances of its own group and 3 of the extra one, got %d", got)
	}
	if got := byName["lb2-xyz"].InstanceCount; got != 1 {
		t.Errorf("want the leftover group's instance counted once, got %d", got)
	}
}

// main never deletes a load balancer whose count is -1.
func TestGoogleCloud_LoadBalancersGet_UnknownCount(t *testing.T) {
	t.Run("backend outside the listing", func(t *testing.T) {
		fake, ctx := newFakeGCPNetwork(t)
		fake.addLoadBalancer("lb1-abc", 0)
		fake.addLoadBalancer("lb2-xyz", 0)
		fake.resources["global/backendServices/lb1-abc-service"]["backends"] = []any{
			map[string]any{"group": gcpTestURL(testGCPZone + "/networkEndpointGroups/some-endpoints")},
		}
		byName := gcpLoadBalancersByName(t, ctx)
		if got := byName["lb1-abc"].InstanceCount; got != -1 {
			t.Errorf("want -1 for a backend that cannot be counted, got %d", got)
		}
		if got := byName["lb2-xyz"].InstanceCount; got != 0 {
			t.Errorf("another load balancer must not be affected, got %d", got)
		}
	})

	t.Run("an empty zone is normal", func(t *testing.T) {
		fake, ctx := newFakeGCPNetwork(t)
		fake.addLoadBalancer("lb1-abc", 0)
		fake.warnAboutZone("NO_RESULTS_ON_PAGE")
		if got := gcpLoadBalancersByName(t, ctx)["lb1-abc"].InstanceCount; got != 0 {
			t.Errorf("want 0, got %d", got)
		}
	})
}

// anything missing from any listing could be what connects a load balancer to its servers.
func TestGoogleCloud_LoadBalancersGet_IncompleteListing(t *testing.T) {
	type testCase struct {
		name, warning string
		damage        func(fake *fakeGCPNetwork)
	}
	cases := []testCase{
		{"one zone of the instance groups", "zones/europe-west2-c", func(fake *fakeGCPNetwork) {
			fake.warnAboutZone("UNREACHABLE")
		}},
		{"unreachable instance groups", "zones/europe-west2-c", func(fake *fakeGCPNetwork) {
			fake.editListing("aggregated/instanceGroups", func(page map[string]any) {
				page["unreachables"] = []any{"zones/europe-west2-c"}
			})
		}},
	}
	for _, kind := range slices.Concat(gcpLBDeleteStages...) {
		cases = append(cases, testCase{kind, kind, func(fake *fakeGCPNetwork) {
			fake.editListing(gcpTestListing(kind), func(page map[string]any) {
				page["warning"] = map[string]any{"code": "UNREACHABLE", "message": "try again later"}
			})
		}})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake, ctx := newFakeGCPNetwork(t)
			fake.addLoadBalancer("lb1-abc", 0)
			tc.damage(fake)
			warnBuf := &bytes.Buffer{}

			byName := gcpLoadBalancersByName(t, context.WithValue(ctx, core.WarnWriterKey, warnBuf))

			if got := byName["lb1-abc"].InstanceCount; got != -1 {
				t.Errorf("want -1 after an incomplete listing, got %d", got)
			}
			if !strings.Contains(warnBuf.String(), "incomplete for "+tc.warning) {
				t.Errorf("want a warning naming %s, got %q", tc.warning, warnBuf.String())
			}
		})
	}
}

// a listing that fails without an error would hide a label or a server.
func TestGoogleCloud_LoadBalancersGet_AnyFailedListingIsAnError(t *testing.T) {
	for _, kind := range slices.Concat(gcpLBDeleteStages...) {
		t.Run(kind, func(t *testing.T) {
			fake, ctx := newFakeGCPNetwork(t)
			fake.addLoadBalancer("lb1-abc", 0)
			fake.intercept = func(call string) (int, map[string]any) {
				if call == "GET "+gcpTestListing(kind) {
					return http.StatusForbidden, map[string]any{"error": map[string]any{"code": 403, "message": "no access to " + kind}}
				}
				return 0, nil
			}
			loadBalancers, err := GoogleCloud{}.LoadBalancersGet(ctx, false)
			if err == nil || !strings.Contains(err.Error(), "no access to "+kind) || len(loadBalancers) != 0 {
				t.Errorf("want only Google's error, got %+v, %v", loadBalancers, err)
			}
		})
	}
}

// only the reserved IP decides: Cloud 66 replaces forwarding rules when SSL changes, and no other part has labels.
func TestGoogleCloud_LoadBalancersGet_KeepReason(t *testing.T) {
	const address = "global/addresses/lb1-abc-reservedip"
	cases := []struct {
		name, want string
		change     func(fake *fakeGCPNetwork)
	}{
		{"labelled", "", func(*fakeGCPNetwork) {}},
		{"no label", "no c66-stack label", func(fake *fakeGCPNetwork) { delete(fake.resources[address], "labels") }},
		{"label on a forwarding rule only", "no c66-stack label", func(fake *fakeGCPNetwork) {
			delete(fake.resources[address], "labels")
			fake.resources["global/forwardingRules/lb1-abc-httprule"]["labels"] = gcpTestLabels()["labels"]
		}},
		{"no reserved IP", "no c66-stack label", func(fake *fakeGCPNetwork) { delete(fake.resources, address) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake, ctx := newFakeGCPNetwork(t)
			fake.addLoadBalancer("lb1-abc", 0)
			tc.change(fake)
			if got := gcpLoadBalancersByName(t, ctx)["lb1-abc"].KeepReason; got != tc.want {
				t.Errorf("want %q, got %q", tc.want, got)
			}
		})
	}
}

func TestGoogleCloud_LoadBalancersGet_ReadsEveryPage(t *testing.T) {
	for kind, suffix := range map[string]string{
		gcpKindForwardingRule: "httprule",
		gcpKindHTTPSProxy:     "httpsproxy",
		gcpKindHTTPProxy:      "httpproxy",
		gcpKindCertificate:    "ssl-qwert",
		gcpKindAddress:        "reservedip",
		gcpKindURLMap:         "urlmap",
		gcpKindBackendService: "service",
		gcpKindHealthCheck:    "healthcheck",
		gcpKindInstanceGroup:  "instancegroup",
	} {
		t.Run(kind, func(t *testing.T) {
			fake, ctx := newFakeGCPNetwork(t)
			scope := "global"
			if kind == gcpKindInstanceGroup {
				scope = testGCPZone
			}
			first := scope + "/" + kind + "/lb1-abc-" + suffix
			fake.add(first, nil)
			fake.intercept = func(call string) (int, map[string]any) {
				switch call {
				case "GET " + gcpTestListing(kind):
					page := fake.listing(gcpTestListing(kind))
					page["nextPageToken"] = "page-2"
					return http.StatusOK, page
				case "GET " + gcpTestListing(kind) + "?pageToken=page-2":
					delete(fake.resources, first)
					fake.add(scope+"/"+kind+"/lb2-xyz-"+suffix, nil)
				}
				return 0, nil
			}

			byName := gcpLoadBalancersByName(t, ctx)

			for _, name := range []string{"lb1-abc", "lb2-xyz"} {
				if _, ok := byName[name]; !ok {
					t.Errorf("want one part from each page, %s is missing from %v", name, byName)
				}
			}
		})
	}
}

// traffic that may end up at servers nobody counted makes the count unknown.
func TestGoogleCloud_LoadBalancersGet_UnknownRouting(t *testing.T) {
	const (
		httpRule   = "global/forwardingRules/lb1-abc-httprule"
		httpsRule  = "global/forwardingRules/lb1-abc-httpsrule"
		httpProxy  = "global/targetHttpProxies/lb1-abc-httpproxy"
		httpsProxy = "global/targetHttpsProxies/lb1-abc-httpsproxy"
		urlMap     = "global/urlMaps/lb1-abc-urlmap"
		service    = "global/backendServices/lb1-abc-service"
	)
	foreignService := gcpTestURL("global/backendServices/shop")
	cases := []struct {
		name, part, field string
		value             any
	}{
		{"HTTP rule to another load balancer", httpRule, "target", gcpTestURL("global/targetHttpProxies/lb2-xyz-httpproxy")},
		{"HTTP rule without a target", httpRule, "target", nil},
		{"HTTPS rule to a foreign proxy", httpsRule, "target", gcpTestURL("global/targetHttpsProxies/shop")},
		{"HTTPS rule without a target", httpsRule, "target", nil},
		{"HTTP proxy to a foreign URL map", httpProxy, "urlMap", gcpTestURL("global/urlMaps/shop")},
		{"HTTP proxy without a URL map", httpProxy, "urlMap", nil},
		{"HTTPS proxy to a part that was not listed", httpsProxy, "urlMap", gcpTestURL("global/urlMaps/lb1-abc-gone")},
		{"HTTPS proxy without a URL map", httpsProxy, "urlMap", nil},
		{"URL map to a foreign service", urlMap, "defaultService", foreignService},
		{"URL map to another project", urlMap, "defaultService",
			"https://www.googleapis.com/compute/v1/projects/other-project/global/backendServices/lb1-abc-service"},
		{"URL map without a service", urlMap, "defaultService", nil},
		{"host rules", urlMap, "hostRules", []any{map[string]any{"hosts": []any{"shop.example.com"}, "pathMatcher": "shop"}}},
		{"path matchers", urlMap, "pathMatchers", []any{map[string]any{"name": "shop", "defaultService": foreignService}}},
		{"route action", urlMap, "defaultRouteAction", map[string]any{
			"weightedBackendServices": []any{map[string]any{"backendService": foreignService, "weight": 100}}}},
		{"redirect", urlMap, "defaultUrlRedirect", map[string]any{"hostRedirect": "shop.example.com"}},
		{"error page from a bucket", urlMap, "defaultCustomErrorResponsePolicy", map[string]any{
			"errorService": gcpTestURL("global/backendBuckets/shop")}},
		// these can answer visitors although no server is left
		{"cached pages", service, "enableCDN", true},
		{"security policy", service, "securityPolicy", gcpTestURL("global/securityPolicies/shop")},
		{"edge security policy", service, "edgeSecurityPolicy", gcpTestURL("global/securityPolicies/shop")},
		{"dynamic forwarding", service, "dynamicForwarding", map[string]any{"ipPortSelection": map[string]any{"enabled": true}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake, ctx := newFakeGCPNetwork(t)
			fake.addLoadBalancer("lb1-abc", 0)
			fake.addLoadBalancer("lb2-xyz", 0)
			fake.resources[tc.part][tc.field] = tc.value

			byName := gcpLoadBalancersByName(t, ctx)

			if got := byName["lb1-abc"].InstanceCount; got != -1 {
				t.Errorf("want -1 when traffic cannot be followed, got %d", got)
			}
			if got := byName["lb2-xyz"].InstanceCount; got != 0 {
				t.Errorf("another load balancer must not be affected, got %d", got)
			}
		})
	}
}

// what an interrupted delete left behind must still be found empty, or it is never cleaned up.
func TestGoogleCloud_LoadBalancersGet_HalfDeleted(t *testing.T) {
	fake, ctx := newFakeGCPNetwork(t)
	fake.addLoadBalancer("lb1-abc", 0)
	kinds := slices.Concat(gcpLBDeleteStages...)
	for _, kind := range kinds[:len(kinds)-1] {
		fake.mu.Lock()
		for path := range fake.resources {
			if strings.Contains(path, "/"+kind+"/") {
				delete(fake.resources, path)
			}
		}
		fake.mu.Unlock()

		loadBalancer, ok := gcpLoadBalancersByName(t, ctx)["lb1-abc"]
		if !ok || loadBalancer.InstanceCount != 0 || loadBalancer.KeepReason != "" {
			t.Errorf("without %s and everything before it: want it empty and free to go, got %+v", kind, loadBalancer)
		}
	}
}

func TestGoogleCloud_LoadBalancersGet_AgeAndTags(t *testing.T) {
	fake, ctx := newFakeGCPNetwork(t)
	fake.addLoadBalancer("lb1-abc", 0)
	fake.resources["global/addresses/lb1-abc-reservedip"]["labels"] = gcpTestLabels("keep", "permanent")["labels"]
	fake.addLoadBalancer("lb2-xyz", 0)
	fake.resources["global/targetHttpsProxies/lb2-xyz-httpsproxy"]["creationTimestamp"] = "2025-01-01T00:00:00.000-08:00"
	fake.resources["global/forwardingRules/lb2-xyz-httprule"]["labels"] = map[string]any{"keep": "permanent"}
	fake.addLoadBalancer("lb3-bad", 0)
	fake.resources["global/urlMaps/lb3-bad-urlmap"]["creationTimestamp"] = "yesterday"

	byName := gcpLoadBalancersByName(t, ctx)

	for name, part := range map[string]string{"lb1-abc": "reserved IP", "lb2-xyz": "forwarding rule"} {
		if want := []string{"C66-STACK=permanent", "c66-stack=shop", "keep=permanent"}; !reflect.DeepEqual(byName[name].Tags, want) {
			t.Errorf("want the labels of the %s as tags %v, got %v", part, want, byName[name].Tags)
		}
	}
	// 2024 was a leap year, so the newer part is 366 days younger
	if diff := byName["lb1-abc"].Age - byName["lb2-xyz"].Age; diff < 365.9 || diff > 366.1 {
		t.Errorf("want the age of the newest part, got a difference of %.2f days", diff)
	}
	if got := byName["lb3-bad"].Age; got != 0 {
		t.Errorf("want Age=0 when any part has no usable timestamp, got %v", got)
	}
}

func TestGoogleCloud_LoadBalancerDelete_RemovesEveryPart(t *testing.T) {
	fake, ctx := newFakeGCPNetwork(t)
	fake.addLoadBalancer("lb1-abc", 0)
	fake.addLoadBalancer("lb2-xyz", 0)
	answeredEarly := false
	fake.intercept = func(call string) (int, map[string]any) {
		if answeredEarly || !strings.HasSuffix(call, "/wait") {
			return 0, nil
		}
		answeredEarly = true
		return http.StatusOK, map[string]any{"status": "RUNNING"}
	}

	if err := (GoogleCloud{}).LoadBalancerDelete(ctx, testGCPLoadBalancer("lb1-abc")); err != nil {
		t.Fatalf("LoadBalancerDelete: %v", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.deleted) != 10 {
		t.Errorf("want all 10 parts deleted, got %d: %v", len(fake.deleted), fake.deleted)
	}
	if len(fake.resources) != 10 {
		t.Errorf("want the other load balancer's 10 parts left, got %d", len(fake.resources))
	}
	for path := range fake.resources {
		if !strings.Contains(path, "/lb2-xyz-") {
			t.Errorf("%s should have been deleted", path)
		}
	}
}

func TestGoogleCloud_LoadBalancerDelete_RefusesWithoutDeleting(t *testing.T) {
	cases := []struct {
		name, target, want string
		change             func(fake *fakeGCPNetwork)
	}{
		{"a server joined since the listing", "lb1-abc", "1 instances", func(fake *fakeGCPNetwork) {
			fake.resources[testGCPZone+"/instanceGroups/lb1-abc-instancegroup"]["size"] = 1
		}},
		{"the count became unknown", "lb1-abc", "unknown", func(fake *fakeGCPNetwork) {
			fake.warnAboutZone("UNREACHABLE")
		}},
		{"traffic now goes elsewhere", "lb1-abc", "unknown", func(fake *fakeGCPNetwork) {
			fake.resources["global/urlMaps/lb1-abc-urlmap"]["defaultService"] = gcpTestURL("global/backendServices/shop")
		}},
		{"it was labelled permanent", "lb1-abc", "tags changed", func(fake *fakeGCPNetwork) {
			fake.resources["global/addresses/lb1-abc-reservedip"]["labels"] = gcpTestLabels("keep", "permanent")["labels"]
		}},
		{"its stack was renamed", "lb1-abc", "tags changed", func(fake *fakeGCPNetwork) {
			fake.resources["global/addresses/lb1-abc-reservedip"]["labels"] = gcpTestLabels("c66-stack", "permanent-shop")["labels"]
		}},
		{"its stack label was removed", "lb1-abc", "no c66-stack label", func(fake *fakeGCPNetwork) {
			delete(fake.resources["global/addresses/lb1-abc-reservedip"], "labels")
		}},
		{"a part was added", "lb1-abc", "newer", func(fake *fakeGCPNetwork) {
			created := map[string]any{"creationTimestamp": time.Now().Format(time.RFC3339)}
			fake.add("global/sslCertificates/lb1-abc-ssl-fresh", created)
		}},
		{"a creation time became unusable", "lb1-abc", "newer", func(fake *fakeGCPNetwork) {
			fake.resources["global/urlMaps/lb1-abc-urlmap"]["creationTimestamp"] = "yesterday"
		}},
		{"not a known load balancer", "lb9-zzz", "not found", func(*fakeGCPNetwork) {}},
		{"no name", "", "not found", func(*fakeGCPNetwork) {}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake, ctx := newFakeGCPNetwork(t)
			fake.addLoadBalancer("lb1-abc", 0)
			listed := gcpLoadBalancersByName(t, ctx)["lb1-abc"]
			if listed.InstanceCount != 0 {
				t.Fatalf("want an empty load balancer to start with, got %d instances", listed.InstanceCount)
			}
			listed.Name = tc.target
			fake.mu.Lock()
			tc.change(fake)
			fake.mu.Unlock()

			err := GoogleCloud{}.LoadBalancerDelete(ctx, listed)
			fake.mu.Lock()
			defer fake.mu.Unlock()

			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("want an error containing %q, got %v", tc.want, err)
			}
			if len(fake.calls) != 0 {
				t.Errorf("nothing may be deleted, got %v", fake.calls)
			}
		})
	}
}

// Google promises no order between parts, so the same labels can come back in another one.
func TestGoogleCloud_LoadBalancerDelete_SameTagsInAnotherOrder(t *testing.T) {
	fake, ctx := newFakeGCPNetwork(t)
	fake.addLoadBalancer("lb1-abc", 0)
	httpRule := fake.resources["global/forwardingRules/lb1-abc-httprule"]
	httpsRule := fake.resources["global/forwardingRules/lb1-abc-httpsrule"]
	httpRule["labels"] = map[string]any{"a": "1"}
	httpsRule["labels"] = map[string]any{"b": "2"}
	order := []any{httpRule, httpsRule}
	fake.editListing("global/forwardingRules", func(page map[string]any) {
		// once they are deleted there is nothing left to reorder
		if len(page["items"].([]any)) == len(order) {
			page["items"] = slices.Clone(order)
			slices.Reverse(order)
		}
	})
	listed := gcpLoadBalancersByName(t, ctx)["lb1-abc"]

	if err := (GoogleCloud{}).LoadBalancerDelete(ctx, listed); err != nil {
		t.Fatalf("LoadBalancerDelete: %v", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()

	if len(fake.resources) != 0 {
		t.Errorf("want every part deleted, got %v left", fake.resources)
	}
}

// the reserved IP carries the label, so it must outlive any part that could not be deleted: the next run then finishes.
func TestGoogleCloud_LoadBalancerDelete_NextRunFinishesAfterAFailure(t *testing.T) {
	const (
		certificate = "global/sslCertificates/lb1-abc-ssl-qwert"
		wait        = "POST global/operations/global.sslCertificates.lb1-abc-ssl-qwert/wait"
	)
	cases := []struct {
		name, call string
		code       int
		body       map[string]any
	}{
		{"the delete is refused", "DELETE " + certificate, http.StatusForbidden,
			map[string]any{"error": map[string]any{"code": 403, "message": "certificate is stuck"}}},
		{"the wait is refused", wait, http.StatusForbidden,
			map[string]any{"error": map[string]any{"code": 403, "message": "certificate is stuck"}}},
		{"the operation fails", wait, http.StatusOK,
			map[string]any{"status": "DONE", "error": map[string]any{
				"errors": []any{map[string]any{"code": "FAILED", "message": "certificate is stuck"}}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake, ctx := newFakeGCPNetwork(t)
			fake.addLoadBalancer("lb1-abc", 0)
			fake.intercept = func(call string) (int, map[string]any) {
				if call == tc.call {
					return tc.code, tc.body
				}
				return 0, nil
			}

			err := GoogleCloud{}.LoadBalancerDelete(ctx, testGCPLoadBalancer("lb1-abc"))
			fake.mu.Lock()
			defer fake.mu.Unlock()

			if err == nil || !strings.Contains(err.Error(), "certificate is stuck") || !strings.Contains(err.Error(), "lb1-abc-ssl-qwert") {
				t.Errorf("want an error naming the certificate, got %v", err)
			}
			if err != nil && !strings.Contains(err.Error(), "may no longer work") {
				t.Errorf("want an error saying that the load balancer may no longer work, got %v", err)
			}
			if len(fake.resources) != 3 || fake.resources[certificate] == nil || fake.resources["global/addresses/lb1-abc-reservedip"] == nil {
				t.Errorf("want the certificate, the instance group and the reserved IP left, got %v", fake.resources)
			}

			fake.intercept = nil
			fake.mu.Unlock()
			listed := gcpLoadBalancersByName(t, ctx)["lb1-abc"]
			err = GoogleCloud{}.LoadBalancerDelete(ctx, listed)
			fake.mu.Lock()
			if err != nil || listed.KeepReason != "" || len(fake.resources) != 0 {
				t.Errorf("want the next run to finish, got KeepReason %q, %v and %v left", listed.KeepReason, err, fake.resources)
			}
		})
	}
}

// a teardown takes minutes, and a released IP cannot be taken back, so what changes meanwhile must still save it.
func TestGoogleCloud_LoadBalancerDelete_ChecksAgainBeforeTheIPGoes(t *testing.T) {
	const (
		address     = "global/addresses/lb1-abc-reservedip"
		group       = testGCPZone + "/instanceGroups/lb1-abc-instancegroup"
		healthCheck = "POST global/operations/global.httpHealthChecks.lb1-abc-healthcheck/wait"
		groupDelete = "POST " + testGCPZone + "/operations/zones.us-central1-a.instanceGroups.lb1-abc-instancegroup/wait"
	)
	relabel := func(fake *fakeGCPNetwork) {
		fake.resources[address]["labels"] = gcpTestLabels("c66-stack", "permanent-shop")["labels"]
	}
	cases := []struct {
		name, during, want string
		change             func(fake *fakeGCPNetwork)
		left               []string
	}{
		{"a server joins", healthCheck, "1 instances", func(fake *fakeGCPNetwork) { fake.resources[group]["size"] = 1 }, []string{address, group}},
		{"the stack becomes permanent", healthCheck, "tags changed", relabel, []string{address, group}},
		{"the stack becomes permanent at the last moment", groupDelete, "tags changed", relabel, []string{address}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake, ctx := newFakeGCPNetwork(t)
			fake.addLoadBalancer("lb1-abc", 0)
			fake.intercept = func(call string) (int, map[string]any) {
				if call == tc.during {
					tc.change(fake)
				}
				return 0, nil
			}

			err := GoogleCloud{}.LoadBalancerDelete(ctx, testGCPLoadBalancer("lb1-abc"))
			fake.mu.Lock()
			defer fake.mu.Unlock()

			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "not finished") {
				t.Errorf("want an unfinished delete because of %q, got %v", tc.want, err)
			}
			if err != nil && !strings.Contains(err.Error(), "no longer works") {
				t.Errorf("want an error saying that the load balancer no longer works, got %v", err)
			}
			if left := slices.Sorted(maps.Keys(fake.resources)); !reflect.DeepEqual(left, tc.left) {
				t.Errorf("want %v left, got %v", tc.left, left)
			}
		})
	}
}

// Cloud 66 deletes its own load balancers too, so a part can vanish after the listing.
func TestGoogleCloud_LoadBalancerDelete_MissingPartIsFine(t *testing.T) {
	fake, ctx := newFakeGCPNetwork(t)
	address := "global/addresses/lb1-abc-reservedip"
	fake.add(address, gcpTestLabels())
	fake.add("global/httpHealthChecks/lb1-abc-healthcheck", nil)
	fake.intercept = func(call string) (int, map[string]any) {
		if call == "DELETE "+address {
			delete(fake.resources, address)
		}
		return 0, nil
	}

	if err := (GoogleCloud{}).LoadBalancerDelete(ctx, testGCPLoadBalancer("lb1-abc")); err != nil {
		t.Errorf("want no error, got %v", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if want := []string{"global/httpHealthChecks/lb1-abc-healthcheck"}; !reflect.DeepEqual(fake.deleted, want) {
		t.Errorf("want %v deleted, got %v", want, fake.deleted)
	}
}

func TestGoogleCloud_LoadBalancerDelete_StopsWhenCancelled(t *testing.T) {
	fake, ctx := newFakeGCPNetwork(t)
	fake.addLoadBalancer("lb1-abc", 0)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	fake.intercept = func(call string) (int, map[string]any) {
		if !strings.HasSuffix(call, "/wait") {
			return 0, nil
		}
		cancel()
		return http.StatusOK, map[string]any{"status": "RUNNING"}
	}

	err := GoogleCloud{}.LoadBalancerDelete(ctx, testGCPLoadBalancer("lb1-abc"))
	fake.mu.Lock()
	defer fake.mu.Unlock()

	if err == nil || !strings.Contains(err.Error(), "parts left") {
		t.Errorf("want an error saying that parts are left, got %v", err)
	}
	if got := fake.deletes(); got != 1 {
		t.Errorf("want no further deletes after the cancel, got %d", got)
	}
}

func TestGoogleCloud_LoadBalancerDelete_CancelledBetweenParts(t *testing.T) {
	cases := []struct {
		name        string
		cancelAfter int // completed deletes
		wantError   bool
	}{
		{"parts are left", 1, true},
		{"that was the last part", 10, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake, ctx := newFakeGCPNetwork(t)
			fake.addLoadBalancer("lb1-abc", 0)
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			// a connection goes idle once its answer is read in full: any earlier, and the wait itself fails
			ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{PutIdleConn: func(error) {
				fake.mu.Lock()
				defer fake.mu.Unlock()
				if len(fake.deleted) == tc.cancelAfter {
					cancel()
				}
			}})

			err := GoogleCloud{}.LoadBalancerDelete(ctx, testGCPLoadBalancer("lb1-abc"))
			fake.mu.Lock()
			defer fake.mu.Unlock()

			if tc.wantError && (err == nil || !strings.Contains(err.Error(), "parts left")) {
				t.Errorf("want an error saying that parts are left, got %v", err)
			}
			if !tc.wantError && err != nil {
				t.Errorf("want no error with every part gone, got %v", err)
			}
			if ctx.Err() == nil || len(fake.deleted) != tc.cancelAfter || fake.deletes() != tc.cancelAfter {
				t.Errorf("want exactly %d deletes before the cancel, got %v", tc.cancelAfter, fake.calls)
			}
		})
	}
}
