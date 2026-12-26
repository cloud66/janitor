package executors

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cloud66/janitor/core"
)

const testGCPCredentials = `{"type":"service_account","project_id":"test-project"}`

// newGCPCtx builds a context pointing the Google Cloud executor at the test server.
func newGCPCtx(ts *httptest.Server) context.Context {
	ctx := context.Background()
	ctx = context.WithValue(ctx, core.GCPProjectKey, "test-project")
	ctx = context.WithValue(ctx, core.GCPCredentialsKey, testGCPCredentials)
	ctx = context.WithValue(ctx, core.GCPBaseURLKey, ts.URL)
	return ctx
}

// newGCPPagedServer serves page2 for ?pageToken=page-2 and page1 otherwise.
func newGCPPagedServer(t *testing.T, path, page1, page2 string) *httptest.Server {
	t.Helper()
	first, second := readFixture(t, page1), readFixture(t, page2)
	mux := http.NewServeMux()
	mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("pageToken") == "page-2" {
			w.Write(second)
			return
		}
		w.Write(first)
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts
}

func TestGoogleCloud_ServersGet(t *testing.T) {
	ts := newGCPPagedServer(t, "/projects/test-project/aggregated/instances",
		"googlecloud/instances_page1.json", "googlecloud/instances_page2.json")
	warnBuf := &bytes.Buffer{}
	ctx := context.WithValue(newGCPCtx(ts), core.WarnWriterKey, warnBuf)

	servers, err := GoogleCloud{}.ServersGet(ctx, nil, nil)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if len(servers) != 3 {
		t.Fatalf("want 3 servers across 2 pages, got %d", len(servers))
	}
	byName := map[string]core.Server{}
	for _, server := range servers {
		byName[server.Name] = server
	}

	running := byName["c66shopweb-abc"]
	if running.VendorID != "zones/us-central1-a/instances/c66shopweb-abc" {
		t.Errorf("unexpected VendorID %q", running.VendorID)
	}
	if running.Region != "us-central1-a" || running.State != "RUNNING" || running.Age <= 0 {
		t.Errorf("unexpected region/state/age: %+v", running)
	}
	if want := []string{"env=test", "team=core"}; !reflect.DeepEqual(running.Tags, want) {
		t.Errorf("want sorted tags %v, got %v", want, running.Tags)
	}

	// GCE says TERMINATED for a stopped VM that still exists; janitor uses it for one that is gone
	if got := byName["stopped-vm"].State; got != "STOPPED" {
		t.Errorf("want STOPPED, got %q", got)
	}
	if got := byName["vm-bad-created"].Age; got != 0 {
		t.Errorf("want Age=0 for a malformed timestamp, got %v", got)
	}

	warnings := warnBuf.String()
	if !strings.Contains(warnings, "vm-bad-created") {
		t.Errorf("want a warning naming the VM with a bad timestamp, got %q", warnings)
	}
	if !strings.Contains(warnings, "zones/europe-west2-c") {
		t.Errorf("want a warning for the unreachable zone, got %q", warnings)
	}
	if strings.Contains(warnings, "zones/us-central1-b") {
		t.Errorf("an empty zone is normal and must not warn, got %q", warnings)
	}
}

func TestGoogleCloud_VolumesGet(t *testing.T) {
	ts := newGCPPagedServer(t, "/projects/test-project/aggregated/disks",
		"googlecloud/disks_page1.json", "googlecloud/disks_page2.json")
	warnBuf := &bytes.Buffer{}
	ctx := context.WithValue(newGCPCtx(ts), core.WarnWriterKey, warnBuf)

	volumes, err := GoogleCloud{}.VolumesGet(ctx)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if len(volumes) != 4 {
		t.Fatalf("want 4 disks across 2 pages, got %d", len(volumes))
	}
	byName := map[string]core.Volume{}
	for _, volume := range volumes {
		byName[volume.Name] = volume
	}

	if !byName["c66shopweb-abc-disk1"].Attached {
		t.Errorf("a disk with users must be reported as attached")
	}
	orphan := byName["orphan-disk"]
	if orphan.Attached || orphan.Age <= 0 {
		t.Errorf("want an unattached disk with an age, got %+v", orphan)
	}
	if orphan.VendorID != "zones/us-central1-a/disks/orphan-disk" || orphan.Region != "us-central1-a" {
		t.Errorf("unexpected VendorID/Region: %+v", orphan)
	}
	regional := byName["regional-disk"]
	if regional.VendorID != "regions/us-central1/disks/regional-disk" || regional.Region != "us-central1" {
		t.Errorf("unexpected regional VendorID/Region: %+v", regional)
	}
	if got := byName["disk-no-created"].Age; got != 0 {
		t.Errorf("want Age=0 for a missing timestamp, got %v", got)
	}
	if !strings.Contains(warnBuf.String(), "disk-no-created") {
		t.Errorf("want a warning naming the disk, got %q", warnBuf.String())
	}
}

func TestGoogleCloud_Delete_Paths(t *testing.T) {
	var mu sync.Mutex
	var got []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"name":"operation-1","status":"RUNNING"}`))
	}))
	defer ts.Close()
	ctx := newGCPCtx(ts)

	if err := (GoogleCloud{}).ServerDelete(ctx, core.Server{VendorID: "zones/us-central1-a/instances/vm-a"}); err != nil {
		t.Errorf("ServerDelete: %v", err)
	}
	if err := (GoogleCloud{}).VolumeDelete(ctx, core.Volume{VendorID: "zones/us-central1-a/disks/disk-a"}); err != nil {
		t.Errorf("zonal VolumeDelete: %v", err)
	}
	if err := (GoogleCloud{}).VolumeDelete(ctx, core.Volume{VendorID: "regions/us-central1/disks/disk-b"}); err != nil {
		t.Errorf("regional VolumeDelete: %v", err)
	}

	want := []string{
		"DELETE /projects/test-project/zones/us-central1-a/instances/vm-a",
		"DELETE /projects/test-project/zones/us-central1-a/disks/disk-a",
		"DELETE /projects/test-project/regions/us-central1/disks/disk-b",
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("want calls %v, got %v", want, got)
	}
}

func TestGoogleCloud_Delete_MalformedIDMakesNoCall(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Write([]byte(`{}`))
	}))
	defer ts.Close()
	ctx := newGCPCtx(ts)

	for _, bad := range []string{
		"", "vm-a", "zones/us-central1-a/instances/", "zones//instances/vm-a",
		"zones/us-central1-a/disks/disk-a", "regions/us-central1/instances/vm-a",
		"zones/us-central1-a/instances/vm-a/extra",
	} {
		if err := (GoogleCloud{}).ServerDelete(ctx, core.Server{VendorID: bad}); err == nil {
			t.Errorf("ServerDelete(%q): want an error", bad)
		}
	}
	for _, bad := range []string{"", "disk-a", "global/x/disks/disk-a", "zones/us-central1-a/instances/vm-a"} {
		if err := (GoogleCloud{}).VolumeDelete(ctx, core.Volume{VendorID: bad}); err == nil {
			t.Errorf("VolumeDelete(%q): want an error", bad)
		}
	}
	if atomic.LoadInt32(&calls) != 0 {
		t.Errorf("malformed IDs must not reach the API, got %d calls", calls)
	}
}

func TestGoogleCloud_Delete_SurfacesOperationError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"name":"operation-1","status":"DONE","error":{"errors":[{"code":"RESOURCE_IN_USE","message":"disk is busy"}]}}`))
	}))
	defer ts.Close()

	err := GoogleCloud{}.VolumeDelete(newGCPCtx(ts), core.Volume{VendorID: "zones/us-central1-a/disks/disk-a"})
	if err == nil || !strings.Contains(err.Error(), "disk is busy") {
		t.Errorf("want the operation's error, got %v", err)
	}
}

// covers deletion protection, which Google refuses with a 400, and failed listings.
func TestGoogleCloud_APIErrorsAreReturned(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":{"code":400,"message":"refused by google"}}`))
	}))
	defer ts.Close()
	ctx := newGCPCtx(ts)

	_, serversErr := GoogleCloud{}.ServersGet(ctx, nil, nil)
	_, volumesErr := GoogleCloud{}.VolumesGet(ctx)
	_, loadBalancersErr := GoogleCloud{}.LoadBalancersGet(ctx, false)
	for call, err := range map[string]error{
		"ServersGet":         serversErr,
		"VolumesGet":         volumesErr,
		"LoadBalancersGet":   loadBalancersErr,
		"ServerDelete":       GoogleCloud{}.ServerDelete(ctx, core.Server{VendorID: "zones/z/instances/vm-a"}),
		"VolumeDelete":       GoogleCloud{}.VolumeDelete(ctx, core.Volume{VendorID: "zones/z/disks/disk-a"}),
		"LoadBalancerDelete": GoogleCloud{}.LoadBalancerDelete(ctx, core.LoadBalancer{Name: "lb1-abc"}),
	} {
		if err == nil || !strings.Contains(err.Error(), "refused by google") {
			t.Errorf("%s: want Google's error, got %v", call, err)
		}
	}
}

// the key and the configured project must agree, so that swapping one of them
// by mistake cannot point deletions at another project.
func TestGoogleCloud_ProjectLock(t *testing.T) {
	var calls int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	cases := []struct {
		name, project, credentials string
	}{
		{"no project", "", testGCPCredentials},
		{"no credentials", "test-project", ""},
		{"credentials are not JSON", "test-project", "nope"},
		{"credentials without a project", "test-project", `{"type":"service_account"}`},
		{"key belongs to another project", "test-project", `{"type":"service_account","project_id":"other-project"}`},
		{"not a service account key", "test-project", `{"type":"authorized_user","project_id":"test-project"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.WithValue(newGCPCtx(ts), core.GCPProjectKey, tc.project)
			ctx = context.WithValue(ctx, core.GCPCredentialsKey, tc.credentials)

			if _, err := (GoogleCloud{}).ServersGet(ctx, nil, nil); err == nil {
				t.Errorf("ServersGet: want an error")
			}
			if _, err := (GoogleCloud{}).VolumesGet(ctx); err == nil {
				t.Errorf("VolumesGet: want an error")
			}
			if _, err := (GoogleCloud{}).LoadBalancersGet(ctx, false); err == nil {
				t.Errorf("LoadBalancersGet: want an error")
			}
			if err := (GoogleCloud{}).LoadBalancerDelete(ctx, core.LoadBalancer{Name: "lb1-abc"}); err == nil {
				t.Errorf("LoadBalancerDelete: want an error")
			}
			if err := (GoogleCloud{}).ServerDelete(ctx, core.Server{VendorID: "zones/z/instances/vm-a"}); err == nil {
				t.Errorf("ServerDelete: want an error")
			}
			if err := (GoogleCloud{}).VolumeDelete(ctx, core.Volume{VendorID: "zones/z/disks/disk-a"}); err == nil {
				t.Errorf("VolumeDelete: want an error")
			}
		})
	}
	if atomic.LoadInt32(&calls) != 0 {
		t.Errorf("a failed lock must not reach the API, got %d calls", calls)
	}
}

func TestGCPTags_MarkersFromCloud66Names(t *testing.T) {
	cases := []struct {
		name string
		want []string
	}{
		{"c66permanent-dbweb-abc", []string{"C66-STACK=permanent"}},
		{"c66my-permanentweb-abc", []string{"C66-STACK=permanent"}},
		{"c66rails-sampleweb-abc-disk1", []string{"C66-STACK=sample"}},
		{"c66longtestweb-abc", []string{"C66-STACK=long"}},
		{"c66shopweb-abc", []string{}},
		// only Cloud 66 names glue words together, so others keep main's stricter word matching
		{"supermanent-vm", []string{}},
	}
	for _, tc := range cases {
		if got := gcpTags(tc.name, nil); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("gcpTags(%q): want %v, got %v", tc.name, tc.want, got)
		}
	}
}

func TestGoogleCloud_Unsupported(t *testing.T) {
	ctx := context.Background()
	if _, err := (GoogleCloud{}).SshKeysGet(ctx); !errors.Is(err, core.ErrUnsupported) {
		t.Errorf("SshKeysGet: want ErrUnsupported, got %v", err)
	}
}
