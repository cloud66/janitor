package executors

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

type gcpReply struct {
	code int
	body string
}

// newGCPDeleteServer answers every GET and DELETE with the given reply. The returned
// function lists the calls made so far.
func newGCPDeleteServer(t *testing.T, get, del gcpReply) (*httptest.Server, func() []string) {
	t.Helper()
	return newGCPRecordingServer(t, func(method, _ string) gcpReply {
		if method == http.MethodDelete {
			return del
		}
		return get
	})
}

// newGCPRecordingServer answers with whatever answer returns for a method and path. The
// returned function lists the calls made so far.
func newGCPRecordingServer(t *testing.T, answer func(method, path string) gcpReply) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var calls []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		mu.Unlock()
		reply := answer(r.Method, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(reply.code)
		w.Write([]byte(reply.body))
	}))
	t.Cleanup(ts.Close)
	return ts, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), calls...)
	}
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
	if running.VendorID != "zones/us-central1-a/instances/c66shopweb-abc/1001" {
		t.Errorf("unexpected VendorID %q", running.VendorID)
	}
	if running.Region != "us-central1-a" || running.State != "RUNNING" || running.Age <= 0 {
		t.Errorf("unexpected region/state/age: %+v", running)
	}
	if want := []string{"c66-stack=shop", "env=test", "team=core"}; !reflect.DeepEqual(running.Tags, want) {
		t.Errorf("want sorted tags %v, got %v", want, running.Tags)
	}

	for name, want := range map[string]string{"c66shopweb-abc": "", "stopped-vm": "no c66-stack label", "vm-bad-created": "no c66-stack label"} {
		if got := byName[name].KeepReason; got != want {
			t.Errorf("%s: want KeepReason %q, got %q", name, want, got)
		}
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
	for _, scope := range []string{"zones/europe-west2-c", "zones/asia-east1-a", "instances: UNREACHABLE"} {
		if !strings.Contains(warnings, scope) {
			t.Errorf("want a warning for %s, got %q", scope, warnings)
		}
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
	if orphan.VendorID != "zones/us-central1-a/disks/orphan-disk/2002" || orphan.Region != "us-central1-a" {
		t.Errorf("unexpected VendorID/Region: %+v", orphan)
	}
	regional := byName["regional-disk"]
	if regional.VendorID != "regions/us-central1/disks/regional-disk/2003" || regional.Region != "us-central1" {
		t.Errorf("unexpected regional VendorID/Region: %+v", regional)
	}
	if got := byName["disk-no-created"].Age; got != 0 {
		t.Errorf("want Age=0 for a missing timestamp, got %v", got)
	}
	for name, want := range map[string]string{"orphan-disk": "", "regional-disk": "no c66-stack label"} {
		if got := byName[name].KeepReason; got != want {
			t.Errorf("%s: want KeepReason %q, got %q", name, want, got)
		}
	}
	for _, want := range []string{"disk-no-created", "zones/asia-east1-a", "disks: UNREACHABLE"} {
		if !strings.Contains(warnBuf.String(), want) {
			t.Errorf("want a warning about %s, got %q", want, warnBuf.String())
		}
	}
}

// the listing must hand main both the marker in a name and the one in a label.
func TestGoogleCloud_Listings_CarryMarkers(t *testing.T) {
	ts, _ := newGCPDeleteServer(t, gcpReply{200, `{"items":{"` + testGCPZone + `":{
		"instances":[{"id":"1","name":"c66my-permanentweb-abc"},{"id":"2","name":"web","labels":{"c66-stack":"permanent-shop"}}],
		"disks":[{"id":"3","name":"c66my-permanentweb-abc-disk1"},{"id":"4","name":"web","labels":{"c66-stack":"permanent-shop"}}]}}}`}, gcpReply{})
	servers, err := GoogleCloud{}.ServersGet(newGCPCtx(ts), nil, nil)
	if err != nil || len(servers) != 2 {
		t.Fatalf("want 2 servers, got %+v, %v", servers, err)
	}
	volumes, err := GoogleCloud{}.VolumesGet(newGCPCtx(ts))
	if err != nil || len(volumes) != 2 {
		t.Fatalf("want 2 disks, got %+v, %v", volumes, err)
	}
	for _, server := range servers {
		if !slices.Contains(server.Tags, "C66-STACK=permanent") {
			t.Errorf("server %s: want the marker as a tag, got %v", server.Name, server.Tags)
		}
	}
	for _, volume := range volumes {
		if !slices.Contains(volume.Tags, "C66-STACK=permanent") {
			t.Errorf("disk %s: want the marker as a tag, got %v", volume.Name, volume.Tags)
		}
	}
}

// gcpTestAgo is a timestamp of that long ago, as Google Cloud writes it.
func gcpTestAgo(age time.Duration) string { return time.Now().Add(-age).Format(time.RFC3339) }

// a disk that was detached a moment ago can be on its way to another server.
func TestGoogleCloud_VolumesGet_AgeCountsFromTheLastDetach(t *testing.T) {
	const day = 24 * time.Hour
	cases := []struct {
		name, detached string
		want           float64 // days
	}{
		{"never attached", "", 10},
		{"detached later", gcpTestAgo(2 * day), 2},
		{"detached just now", gcpTestAgo(0), 0},
		// a disk keeps no detach time from before it existed, so the creation time still caps the age
		{"detach time before the creation", gcpTestAgo(20 * day), 10},
		{"unreadable detach time", "yesterday", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newGCPDeleteServer(t, gcpReply{200, `{"items":{"` + testGCPZone + `":{"disks":[{"id":"1","name":"data",
				"creationTimestamp":"` + gcpTestAgo(10*day) + `","lastDetachTimestamp":"` + tc.detached + `"}]}}}`}, gcpReply{})
			volumes, err := GoogleCloud{}.VolumesGet(newGCPCtx(ts))
			if err != nil || len(volumes) != 1 {
				t.Fatalf("want 1 disk, got %+v, %v", volumes, err)
			}
			if diff := volumes[0].Age - tc.want; diff < -0.01 || diff > 0.01 {
				t.Errorf("want an age of %v days, got %v", tc.want, volumes[0].Age)
			}
		})
	}
}

func TestGoogleCloud_VolumeDelete_AttachedAgain(t *testing.T) {
	ts, calls := newGCPDeleteServer(t, gcpReply{200, `{"id":"1001","labels":{"c66-stack":"shop"},"users":["` + gcpTestURL(testGCPZone+"/instances/vm-a") + `"]}`}, gcpReply{200, `{}`})
	err := GoogleCloud{}.VolumeDelete(newGCPCtx(ts), core.Volume{VendorID: testGCPZone + "/disks/disk-a/1001", Tags: []string{"c66-stack=shop"}})
	if err == nil || !strings.Contains(err.Error(), "attached") {
		t.Errorf("want a refusal because it is attached, got %v", err)
	}
	if got := calls(); len(got) != 1 {
		t.Errorf("want no delete, got %v", got)
	}
}

// an attach and detach since the listing starts the wait anew, which main cannot see.
func TestGoogleCloud_VolumeDelete_DetachedSinceTheListing(t *testing.T) {
	const day = 24 * time.Hour
	cases := []struct {
		name, detached string
		wantDelete     bool
	}{
		{"timestamps did not change", gcpTestAgo(5 * day), true},
		{"detached just now", gcpTestAgo(0), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts, calls := newGCPDeleteServer(t, gcpReply{200, `{"id":"1001","labels":{"c66-stack":"shop"},
				"creationTimestamp":"` + gcpTestAgo(10*day) + `","lastDetachTimestamp":"` + tc.detached + `"}`}, gcpReply{200, `{}`})
			volume := core.Volume{VendorID: testGCPZone + "/disks/disk-a/1001", Age: 4.9, Tags: []string{"c66-stack=shop"}}

			err := GoogleCloud{}.VolumeDelete(newGCPCtx(ts), volume)

			wantCalls := []string{"GET /projects/test-project/" + testGCPZone + "/disks/disk-a"}
			if tc.wantDelete {
				wantCalls = append(wantCalls, "DELETE /projects/test-project/"+testGCPZone+"/disks/disk-a")
				if err != nil {
					t.Errorf("want the disk deleted, got %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "not deleting "+volume.VendorID) || !strings.Contains(err.Error(), "detached since") {
				t.Errorf("want a refusal because it was detached since the listing, got %v", err)
			}
			if got := calls(); !reflect.DeepEqual(got, wantCalls) {
				t.Errorf("want calls %v, got %v", wantCalls, got)
			}
		})
	}
}

func TestGCPKeepReason(t *testing.T) {
	cases := []struct {
		name   string
		labels map[string]string
		want   string
	}{
		{"no labels", nil, "no c66-stack label"},
		{"other labels only", map[string]string{"c66-app": "shop", "team": "core"}, "no c66-stack label"},
		{"empty label", map[string]string{"c66-stack": ""}, "no c66-stack label"},
		{"labelled", map[string]string{"c66-stack": "shop"}, ""},
		{"longest value that is surely complete", map[string]string{"c66-stack": strings.Repeat("a", 62)}, ""},
		// the part that was cut off could have said permanent
		{"value at Google's limit", map[string]string{"c66-stack": strings.Repeat("a", 63)}, "c66-stack label may be cut off"},
		{"limit counted in characters", map[string]string{"c66-stack": strings.Repeat("é", 62)}, ""},
	}
	for _, tc := range cases {
		if got := gcpKeepReason(tc.labels); got != tc.want {
			t.Errorf("%s: want %q, got %q", tc.name, tc.want, got)
		}
	}
}

// a name can be reused between the listing and the delete, so the resource must still
// be the listed one, with the tags that main judged.
func TestGoogleCloud_Delete_OnlyTheListedResource(t *testing.T) {
	deleteServer := func(ctx context.Context, vendorID string, tags []string) error {
		return GoogleCloud{}.ServerDelete(ctx, core.Server{VendorID: vendorID, Tags: tags})
	}
	deleteVolume := func(ctx context.Context, vendorID string, tags []string) error {
		return GoogleCloud{}.VolumeDelete(ctx, core.Volume{VendorID: vendorID, Tags: tags})
	}
	resources := []struct {
		name, path string
		delete     func(ctx context.Context, vendorID string, tags []string) error
	}{
		{"server", "zones/us-central1-a/instances/vm-a", deleteServer},
		{"zonal disk", "zones/us-central1-a/disks/disk-a", deleteVolume},
		{"regional disk", "regions/us-central1/disks/disk-b", deleteVolume},
	}
	cases := []struct {
		name    string
		current gcpReply
		wantErr string // empty when the resource must be deleted
	}{
		{"unchanged", gcpReply{200, `{"id":"1001","labels":{"c66-stack":"shop","keep":"no"}}`}, ""},
		{"recreated under the same name", gcpReply{200, `{"id":"1002","labels":{"c66-stack":"shop","keep":"no"}}`}, "1002"},
		{"label added", gcpReply{200, `{"id":"1001","labels":{"c66-stack":"shop","keep":"no","life":"permanent"}}`}, "life=permanent"},
		{"label value changed", gcpReply{200, `{"id":"1001","labels":{"c66-stack":"shop","keep":"permanent"}}`}, "keep=permanent"},
		{"stack renamed", gcpReply{200, `{"id":"1001","labels":{"c66-stack":"permanent-shop","keep":"no"}}`}, "c66-stack=permanent-shop"},
		{"stack label removed", gcpReply{200, `{"id":"1001","labels":{"keep":"no"}}`}, "no c66-stack label"},
		{"already gone", gcpReply{404, `{"error":{"code":404,"message":"was not found"}}`}, "was not found"},
	}
	for _, resource := range resources {
		for _, tc := range cases {
			t.Run(resource.name+"/"+tc.name, func(t *testing.T) {
				ts, calls := newGCPDeleteServer(t, tc.current, gcpReply{200, `{"name":"operation-1","status":"RUNNING"}`})
				vendorID := resource.path + "/1001"

				err := resource.delete(newGCPCtx(ts), vendorID, []string{"c66-stack=shop", "keep=no"})

				wantCalls := []string{"GET /projects/test-project/" + resource.path}
				if tc.wantErr == "" {
					wantCalls = append(wantCalls, "DELETE /projects/test-project/"+resource.path)
					if err != nil {
						t.Errorf("want the resource deleted, got %v", err)
					}
				} else if err == nil || !strings.Contains(err.Error(), "not deleting "+vendorID) || !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("want a refusal naming %q and %q, got %v", vendorID, tc.wantErr, err)
				}
				if got := calls(); !reflect.DeepEqual(got, wantCalls) {
					t.Errorf("want calls %v, got %v", wantCalls, got)
				}
			})
		}
	}
}

// Google deletes an attached disk along with its server when autoDelete is on, so a marker
// on such a disk has to keep the server too.
func TestGoogleCloud_ServerDelete_KeepsMarkedDisks(t *testing.T) {
	const (
		project  = "/projects/test-project/"
		server   = testGCPZone + "/instances/vm-a"
		zonal    = testGCPZone + "/disks/disk-a"
		second   = testGCPZone + "/disks/disk-b"
		named    = testGCPZone + "/disks/c66my-permanentweb-abc-disk1"
		regional = "regions/us-central1/disks/disk-r"
	)
	attached := func(source string) string {
		return `{"type":"PERSISTENT","autoDelete":true,"deviceName":"data","source":"` + source + `"}`
	}
	labelled := func(label string) gcpReply {
		return gcpReply{200, `{"id":"2001","labels":{"c66-stack":"shop",` + label + `}}`}
	}
	unmarked := labelled(`"team":"core"`)
	permanent := labelled(`"keep":"permanent"`)

	cases := []struct {
		name    string
		disks   string              // the server's attached disks
		replies map[string]gcpReply // disk path → answer; any other disk is a 404
		fetched []string
		wantErr string // empty when the server must be deleted
	}{
		{"permanent label", attached(gcpTestURL(zonal)), map[string]gcpReply{zonal: permanent}, []string{zonal}, zonal},
		{"permanent inside a label value", attached(gcpTestURL(zonal)),
			map[string]gcpReply{zonal: labelled(`"keep":"shop-Permanent"`)}, []string{zonal}, zonal},
		{"sample stack label", attached(gcpTestURL(zonal)),
			map[string]gcpReply{zonal: {200, `{"labels":{"c66-stack":"sample"}}`}}, []string{zonal}, zonal},
		{"sample under any label key", attached(gcpTestURL(zonal)),
			map[string]gcpReply{zonal: labelled(`"env":"sample"`)}, []string{zonal}, zonal},
		{"permanent as a label key", attached(gcpTestURL(zonal)),
			map[string]gcpReply{zonal: labelled(`"permanent":"yes"`)}, []string{zonal}, zonal},
		{"no stack label", attached(gcpTestURL(zonal)),
			map[string]gcpReply{zonal: {200, `{"id":"2001","labels":{"team":"core"}}`}}, []string{zonal}, "no c66-stack label"},
		{"boot disk", `{"type":"PERSISTENT","boot":true,"autoDelete":true,"source":"` + gcpTestURL(zonal) + `"}`,
			map[string]gcpReply{zonal: permanent}, []string{zonal}, zonal},
		{"after disks that need no check", `{"type":"SCRATCH","autoDelete":true},{"type":"PERSISTENT","autoDelete":false},` + attached(gcpTestURL(zonal)),
			map[string]gcpReply{zonal: permanent}, []string{zonal}, zonal},
		{"marker in the name", attached(gcpTestURL(named)), map[string]gcpReply{named: unmarked}, []string{named}, named},
		{"regional disk", attached(gcpTestURL(regional)), map[string]gcpReply{regional: permanent}, []string{regional}, regional},
		{"second of two disks", attached(gcpTestURL(zonal)) + "," + attached(gcpTestURL(second)),
			map[string]gcpReply{zonal: unmarked, second: permanent}, []string{zonal, second}, second},
		{"disk not found", attached(gcpTestURL(zonal)), nil, []string{zonal}, zonal},
		{"disk not readable", attached(gcpTestURL(zonal)),
			map[string]gcpReply{zonal: {403, `{"error":{"code":403,"message":"compute.disks.get is required"}}`}}, []string{zonal}, "compute.disks.get is required"},
		{"no source", `{"type":"PERSISTENT","autoDelete":true,"deviceName":"data"}`, nil, nil, `"data"`},
		{"source in another project", attached("https://www.googleapis.com/compute/v1/projects/other-project/" + zonal), nil, nil, "other-project"},
		{"source without a zone", attached(gcpTestURL("zones//disks/disk-a")), nil, nil, "zones//disks/disk-a"},
		{"source without a name", attached(gcpTestURL(testGCPZone + "/disks/")), nil, nil, testGCPZone + "/disks/"},
		{"source in an unknown scope", attached(gcpTestURL("global/x/disks/disk-a")), nil, nil, "global/x/disks/disk-a"},
		{"source is not a disk", attached(gcpTestURL(testGCPZone + "/images/disk-a")), nil, nil, testGCPZone + "/images/disk-a"},

		{"unmarked disks", attached(gcpTestURL(zonal)) + "," + attached(gcpTestURL(regional)),
			map[string]gcpReply{zonal: unmarked, regional: unmarked}, []string{zonal, regional}, ""},
		// long has no effect on disks in main either
		{"long label", attached(gcpTestURL(zonal)),
			map[string]gcpReply{zonal: labelled(`"keep":"long"`)}, []string{zonal}, ""},
		{"marked disk that outlives the server", `{"type":"PERSISTENT","autoDelete":false,"source":"` + gcpTestURL(zonal) + `"}`,
			map[string]gcpReply{zonal: permanent}, nil, ""},
		{"local SSD", `{"type":"SCRATCH","autoDelete":true,"deviceName":"local-ssd-0"}`, nil, nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts, calls := newGCPRecordingServer(t, func(method, path string) gcpReply {
				if method == http.MethodDelete {
					return gcpReply{200, `{"name":"operation-1","status":"RUNNING"}`}
				}
				if path == project+server {
					return gcpReply{200, `{"id":"1001","labels":{"c66-stack":"shop"},"disks":[` + tc.disks + `]}`}
				}
				if reply, ok := tc.replies[strings.TrimPrefix(path, project)]; ok {
					return reply
				}
				return gcpReply{404, `{"error":{"code":404,"message":"was not found"}}`}
			})

			err := GoogleCloud{}.ServerDelete(newGCPCtx(ts), core.Server{VendorID: server + "/1001", Tags: []string{"c66-stack=shop"}})

			wantCalls := []string{"GET " + project + server}
			for _, disk := range tc.fetched {
				wantCalls = append(wantCalls, "GET "+project+disk)
			}
			if tc.wantErr == "" {
				wantCalls = append(wantCalls, "DELETE "+project+server)
				if err != nil {
					t.Errorf("want the server deleted, got %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "not deleting "+server+"/1001") || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("want a refusal naming the server and %q, got %v", tc.wantErr, err)
			}
			if got := calls(); !reflect.DeepEqual(got, wantCalls) {
				t.Errorf("want calls %v, got %v", wantCalls, got)
			}
		})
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
		"", "vm-a", "zones/us-central1-a/instances//1001", "zones//instances/vm-a/1001",
		"zones/us-central1-a/disks/disk-a/1001", "regions/us-central1/instances/vm-a/1001",
		"zones/us-central1-a/instances/vm-a/1001/extra",
		"zones/us-central1-a/instances/vm-a", "zones/us-central1-a/instances/vm-a/",
		"zones/us-central1-a/instances/vm-a/0", "zones/us-central1-a/instances/vm-a/-1",
		"zones/us-central1-a/instances/vm-a/1001x",
	} {
		if err := (GoogleCloud{}).ServerDelete(ctx, core.Server{VendorID: bad}); err == nil {
			t.Errorf("ServerDelete(%q): want an error", bad)
		}
	}
	for _, bad := range []string{
		"", "disk-a", "global/x/disks/disk-a/2001", "zones/us-central1-a/instances/vm-a/1001",
		"zones/us-central1-a/disks/disk-a", "zones/us-central1-a/disks/disk-a/0",
		"regions/us-central1/disks/disk-b/0", "regions/us-central1/disks/disk-b/abc",
	} {
		if err := (GoogleCloud{}).VolumeDelete(ctx, core.Volume{VendorID: bad}); err == nil {
			t.Errorf("VolumeDelete(%q): want an error", bad)
		}
	}
	if atomic.LoadInt32(&calls) != 0 {
		t.Errorf("malformed IDs must not reach the API, got %d calls", calls)
	}
}

func TestGoogleCloud_Delete_SurfacesRefusal(t *testing.T) {
	cases := []struct {
		name  string
		reply gcpReply
		want  string
	}{
		{"deletion protection", gcpReply{400, `{"error":{"code":400,"message":"resource is protected"}}`}, "resource is protected"},
		{"failed operation", gcpReply{200, `{"status":"DONE","error":{"errors":[{"code":"RESOURCE_IN_USE","message":"disk is busy"}]}}`}, "disk is busy"},
		{"failed operation without details", gcpReply{200, `{"name":"operation-1","status":"DONE","error":{}}`}, "operation-1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newGCPDeleteServer(t, gcpReply{200, `{"id":"1001","labels":{"c66-stack":"shop"}}`}, tc.reply)
			ctx := newGCPCtx(ts)
			tags := []string{"c66-stack=shop"}
			for call, err := range map[string]error{
				"ServerDelete":          GoogleCloud{}.ServerDelete(ctx, core.Server{VendorID: "zones/z/instances/vm-a/1001", Tags: tags}),
				"zonal VolumeDelete":    GoogleCloud{}.VolumeDelete(ctx, core.Volume{VendorID: "zones/z/disks/disk-a/1001", Tags: tags}),
				"regional VolumeDelete": GoogleCloud{}.VolumeDelete(ctx, core.Volume{VendorID: "regions/r/disks/disk-b/1001", Tags: tags}),
			} {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("%s: want an error containing %q, got %v", call, tc.want, err)
				}
			}
		})
	}
}

// covers failed listings and a failed check before a delete.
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
		"ServerDelete":       GoogleCloud{}.ServerDelete(ctx, core.Server{VendorID: "zones/z/instances/vm-a/1001"}),
		"VolumeDelete":       GoogleCloud{}.VolumeDelete(ctx, core.Volume{VendorID: "zones/z/disks/disk-a/2001"}),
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

	const secret = "fake-private-key"
	const secretKey = `{"type":"service_account","project_id":"test-project","private_key":"` + secret + `"}`
	cases := []struct {
		name, project, credentials, want string
	}{
		{"no project", "", testGCPCredentials, "no google cloud project configured"},
		{"no credentials", "test-project", "", "not a service account key"},
		{"credentials are not JSON", "test-project", "nope", "not a service account key"},
		{"credentials without a project", "test-project", `{"type":"service_account"}`, `key belongs to project ""`},
		{"key belongs to another project", "test-project", `{"type":"service_account","project_id":"other-project"}`, `key belongs to project "other-project"`},
		{"not a service account key", "test-project", `{"type":"authorized_user","project_id":"test-project"}`, "not a service account key"},
		{"key pasted as the project", secretKey, secretKey, `key belongs to project "test-project"`},
		{"key for another project", "test-project", strings.Replace(secretKey, "test-project", "other-project", 1), `key belongs to project "other-project"`},
		{"broken key", "test-project", secretKey + "}", "not a service account key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.WithValue(newGCPCtx(ts), core.GCPProjectKey, tc.project)
			ctx = context.WithValue(ctx, core.GCPCredentialsKey, tc.credentials)

			_, serversErr := GoogleCloud{}.ServersGet(ctx, nil, nil)
			_, volumesErr := GoogleCloud{}.VolumesGet(ctx)
			_, loadBalancersErr := GoogleCloud{}.LoadBalancersGet(ctx, false)
			for call, err := range map[string]error{
				"ServersGet":         serversErr,
				"VolumesGet":         volumesErr,
				"LoadBalancersGet":   loadBalancersErr,
				"ServerDelete":       GoogleCloud{}.ServerDelete(ctx, core.Server{VendorID: "zones/z/instances/vm-a/1001"}),
				"VolumeDelete":       GoogleCloud{}.VolumeDelete(ctx, core.Volume{VendorID: "zones/z/disks/disk-a/2001"}),
				"LoadBalancerDelete": GoogleCloud{}.LoadBalancerDelete(ctx, core.LoadBalancer{Name: "lb1-abc"}),
			} {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("%s: want an error containing %q, got %v", call, tc.want, err)
				}
				if err != nil && strings.Contains(err.Error(), secret) {
					t.Errorf("%s: the error prints the private key", call)
				}
			}
		})
	}
	if atomic.LoadInt32(&calls) != 0 {
		t.Errorf("a failed lock must not reach the API, got %d calls", calls)
	}
}

// newGCPServiceAccountKey returns a complete key in JSON format that asks tokenURL for its tokens.
func newGCPServiceAccountKey(t *testing.T, email, tokenURL string) []byte {
	t.Helper()
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		t.Fatalf("encode private key: %v", err)
	}
	key, err := json.Marshal(map[string]string{
		"type":         "service_account",
		"project_id":   "test-project",
		"client_email": email,
		"private_key":  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"token_uri":    tokenURL,
	})
	if err != nil {
		t.Fatalf("encode key file: %v", err)
	}
	return key
}

// every other test replaces the real client options, so this one runs without the base URL
// and stops at the token request, before anything can be sent to Google.
func TestGoogleCloud_AuthenticatesWithTheConfiguredKey(t *testing.T) {
	assertions := make(chan string, 10)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertions <- r.FormValue("assertion")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	defer ts.Close()

	// stands in for the machine's own Google login, which a client without the configured key falls back to
	ambientKey := filepath.Join(t.TempDir(), "ambient.json")
	if err := os.WriteFile(ambientKey, newGCPServiceAccountKey(t, "ambient@example.com", ts.URL), 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", ambientKey)
	// any other domain skips the token request and would go straight to the API
	t.Setenv("GOOGLE_CLOUD_UNIVERSE_DOMAIN", "googleapis.com")

	ctx := context.WithValue(context.Background(), core.GCPProjectKey, "test-project")
	ctx = context.WithValue(ctx, core.GCPCredentialsKey, string(newGCPServiceAccountKey(t, "configured@example.com", ts.URL)))
	if _, err := (GoogleCloud{}).ServersGet(ctx, nil, nil); err == nil {
		t.Errorf("want the refused token request as an error")
	}

	if len(assertions) == 0 {
		t.Fatalf("want a token request, got none")
	}
	parts := strings.Split(<-assertions, ".")
	if len(parts) != 3 {
		t.Fatalf("want a signed JWT with 3 parts, got %d", len(parts))
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode JWT payload: %v", err)
	}
	var claims struct {
		Issuer string `json:"iss"`
		Scope  string `json:"scope"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatalf("parse JWT claims: %v", err)
	}
	if claims.Issuer != "configured@example.com" {
		t.Errorf("want the configured key's identity, got %q", claims.Issuer)
	}
	if want := "https://www.googleapis.com/auth/compute"; claims.Scope != want {
		t.Errorf("want only scope %q, got %q", want, claims.Scope)
	}
}

// a marker typed by hand counts wherever it stands in a label, because missing it means a delete.
func TestGCPTags_MarkersFromLabels(t *testing.T) {
	cases := []struct {
		key, value string
		want       []string
	}{
		{"keep", "permanent", []string{"C66-STACK=permanent", "keep=permanent"}},
		{"permanent", "true", []string{"C66-STACK=permanent", "permanent=true"}},
		{"permanent", "", []string{"C66-STACK=permanent", "permanent="}},
		{"c66-stack", "mypermanentshop", []string{"C66-STACK=permanent", "c66-stack=mypermanentshop"}},
		{"env", "sample", []string{"C66-STACK=sample", "env=sample"}},
		{"c66-stack", "long-test", []string{"C66-STACK=long", "c66-stack=long-test"}},
		{"c66-stack", "shop", []string{"c66-stack=shop"}},
	}
	for _, tc := range cases {
		if got := gcpTags("vm-a", map[string]string{tc.key: tc.value}); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s=%s: want %v, got %v", tc.key, tc.value, tc.want, got)
		}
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
		// a stack named "team/my-permanent" loses everything up to the slash, the c66 prefix included
		{"my-permanentweb-abc", []string{"C66-STACK=permanent"}},
		// an accidental match only keeps a resource longer, which is accepted
		{"supermanent-vm", []string{"C66-STACK=permanent"}},
		{"c66shopweb-abc", []string{}},
		{"shopweb-abc", []string{}},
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
