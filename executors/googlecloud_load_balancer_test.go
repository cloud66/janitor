package executors

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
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

	groupWarning map[string]any    // attached to one zone of the instance group listing
	failWait     map[string]string // resource path → error its delete operation ends with
	goneOnDelete map[string]bool   // resource path → answer the delete with a 404
	earlyWaits   int               // how many waits return before the operation is done
	beforeDelete func()            // runs once, when the second instance group listing arrives
	groupLists   int
}

func newFakeGCPNetwork(t *testing.T) (*fakeGCPNetwork, context.Context) {
	t.Helper()
	fake := &fakeGCPNetwork{
		resources:    map[string]map[string]any{},
		uses:         map[string][]string{},
		failWait:     map[string]string{},
		goneOnDelete: map[string]bool{},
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
	f.add(global("urlMaps", "urlmap"), nil, global("backendServices", "service"))
	f.add(global("addresses", "reservedip"), nil)
	f.add(global("sslCertificates", "ssl-qwert"), nil)
	f.add(global("targetHttpProxies", "httpproxy"), nil, global("urlMaps", "urlmap"))
	f.add(global("targetHttpsProxies", "httpsproxy"), nil, global("urlMaps", "urlmap"), global("sslCertificates", "ssl-qwert"))
	f.add(global("forwardingRules", "httprule"), nil, global("targetHttpProxies", "httpproxy"), global("addresses", "reservedip"))
	f.add(global("forwardingRules", "httpsrule"), nil, global("targetHttpsProxies", "httpsproxy"), global("addresses", "reservedip"))
}

func gcpTestURL(path string) string {
	return "https://www.googleapis.com/compute/v1/projects/test-project/" + path
}

func (f *fakeGCPNetwork) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	path := strings.TrimPrefix(r.URL.Path, "/projects/test-project/")
	if r.Method != http.MethodGet {
		f.calls = append(f.calls, r.Method+" "+path)
	}

	switch {
	case r.Method == http.MethodGet && path == "aggregated/instanceGroups":
		f.groupLists++
		if f.groupLists == 2 && f.beforeDelete != nil {
			f.beforeDelete()
		}
		zones := map[string]any{testGCPZone: map[string]any{"instanceGroups": f.list(testGCPZone + "/instanceGroups/")}}
		if f.groupWarning != nil {
			zones["zones/europe-west2-c"] = map[string]any{"warning": f.groupWarning}
		}
		f.reply(w, http.StatusOK, map[string]any{"items": zones})
	case r.Method == http.MethodGet:
		f.reply(w, http.StatusOK, map[string]any{"items": f.list(path + "/")})
	case r.Method == http.MethodDelete:
		f.serveDelete(w, path)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/wait"):
		f.serveWait(w, path)
	default:
		f.reply(w, http.StatusNotImplemented, map[string]any{})
	}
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
	if _, ok := f.resources[path]; !ok || f.goneOnDelete[path] {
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
	if f.earlyWaits > 0 {
		f.earlyWaits--
		f.reply(w, http.StatusOK, map[string]any{"name": operation, "status": "RUNNING"})
		return
	}
	if message := f.failWait[resource]; message != "" {
		f.reply(w, http.StatusOK, map[string]any{"name": operation, "status": "DONE",
			"error": map[string]any{"errors": []any{map[string]any{"code": "FAILED", "message": message}}}})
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
	fake.add("global/addresses/lb3-old-reservedip", nil)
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
	// no backend service left, but the group still holds a server
	fake.add(testGCPZone+"/instanceGroups/lb2-xyz-instancegroup", map[string]any{"size": 1})

	byName := gcpLoadBalancersByName(t, ctx)

	if got := byName["lb1-abc"].InstanceCount; got != 3 {
		t.Errorf("want the 3 instances of the extra backend counted, got %d", got)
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

	t.Run("a zone could not be listed", func(t *testing.T) {
		fake, ctx := newFakeGCPNetwork(t)
		fake.addLoadBalancer("lb1-abc", 0)
		fake.groupWarning = map[string]any{"code": "UNREACHABLE", "message": "zone is down"}
		warnBuf := &bytes.Buffer{}
		byName := gcpLoadBalancersByName(t, context.WithValue(ctx, core.WarnWriterKey, warnBuf))
		if got := byName["lb1-abc"].InstanceCount; got != -1 {
			t.Errorf("want -1 after an incomplete listing, got %d", got)
		}
		if !strings.Contains(warnBuf.String(), "zones/europe-west2-c") {
			t.Errorf("want a warning naming the zone, got %q", warnBuf.String())
		}
	})

	t.Run("an empty zone is normal", func(t *testing.T) {
		fake, ctx := newFakeGCPNetwork(t)
		fake.addLoadBalancer("lb1-abc", 0)
		fake.groupWarning = map[string]any{"code": "NO_RESULTS_ON_PAGE", "message": "nothing here"}
		if got := gcpLoadBalancersByName(t, ctx)["lb1-abc"].InstanceCount; got != 0 {
			t.Errorf("want 0, got %d", got)
		}
	})
}

func TestGoogleCloud_LoadBalancersGet_AgeAndTags(t *testing.T) {
	fake, ctx := newFakeGCPNetwork(t)
	fake.addLoadBalancer("lb1-abc", 0)
	fake.resources["global/addresses/lb1-abc-reservedip"]["labels"] = map[string]any{"keep": "permanent"}
	fake.addLoadBalancer("lb2-xyz", 0)
	fake.resources["global/targetHttpsProxies/lb2-xyz-httpsproxy"]["creationTimestamp"] = "2025-01-01T00:00:00.000-08:00"
	fake.addLoadBalancer("lb3-bad", 0)
	fake.resources["global/urlMaps/lb3-bad-urlmap"]["creationTimestamp"] = "yesterday"

	byName := gcpLoadBalancersByName(t, ctx)

	if want := []string{"keep=permanent"}; !reflect.DeepEqual(byName["lb1-abc"].Tags, want) {
		t.Errorf("want labels as tags %v, got %v", want, byName["lb1-abc"].Tags)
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
	fake.earlyWaits = 1

	if err := (GoogleCloud{}).LoadBalancerDelete(ctx, core.LoadBalancer{Name: "lb1-abc"}); err != nil {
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
			fake.groupWarning = map[string]any{"code": "UNREACHABLE", "message": "zone is down"}
		}},
		{"not a known load balancer", "lb9-zzz", "not found", func(*fakeGCPNetwork) {}},
		{"no name", "", "not found", func(*fakeGCPNetwork) {}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake, ctx := newFakeGCPNetwork(t)
			fake.addLoadBalancer("lb1-abc", 0)
			fake.beforeDelete = func() { tc.change(fake) }
			if got := gcpLoadBalancersByName(t, ctx)["lb1-abc"].InstanceCount; got != 0 {
				t.Fatalf("want an empty load balancer to start with, got %d instances", got)
			}

			err := GoogleCloud{}.LoadBalancerDelete(ctx, core.LoadBalancer{Name: tc.target})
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

// a part that cannot be deleted must not leave the billed reserved IP behind.
func TestGoogleCloud_LoadBalancerDelete_ContinuesPastAFailure(t *testing.T) {
	fake, ctx := newFakeGCPNetwork(t)
	fake.addLoadBalancer("lb1-abc", 0)
	certificate := "global/sslCertificates/lb1-abc-ssl-qwert"
	fake.failWait[certificate] = "certificate is stuck"

	err := GoogleCloud{}.LoadBalancerDelete(ctx, core.LoadBalancer{Name: "lb1-abc"})
	fake.mu.Lock()
	defer fake.mu.Unlock()

	if err == nil || !strings.Contains(err.Error(), "certificate is stuck") || !strings.Contains(err.Error(), "lb1-abc-ssl-qwert") {
		t.Errorf("want an error naming the certificate, got %v", err)
	}
	if len(fake.resources) != 1 || fake.resources[certificate] == nil {
		t.Errorf("want only the certificate left, got %v", fake.resources)
	}
}

// Cloud 66 deletes its own load balancers too, so a part can vanish after the listing.
func TestGoogleCloud_LoadBalancerDelete_MissingPartIsFine(t *testing.T) {
	fake, ctx := newFakeGCPNetwork(t)
	fake.add("global/addresses/lb1-abc-reservedip", nil)
	fake.add("global/httpHealthChecks/lb1-abc-healthcheck", nil)
	fake.goneOnDelete["global/addresses/lb1-abc-reservedip"] = true

	if err := (GoogleCloud{}).LoadBalancerDelete(ctx, core.LoadBalancer{Name: "lb1-abc"}); err != nil {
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
	fake.earlyWaits = 1000
	ctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()

	err := GoogleCloud{}.LoadBalancerDelete(ctx, core.LoadBalancer{Name: "lb1-abc"})
	fake.mu.Lock()
	defer fake.mu.Unlock()

	if err == nil {
		t.Errorf("want an error when the wait is cut short")
	}
	deletes := 0
	for _, call := range fake.calls {
		if strings.HasPrefix(call, "DELETE ") {
			deletes++
		}
	}
	if deletes != 1 {
		t.Errorf("want no further deletes after running out of time, got %d", deletes)
	}
}
