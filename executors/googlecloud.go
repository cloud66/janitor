package executors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cloud66/janitor/core"
	"google.golang.org/api/compute/v1"
	"google.golang.org/api/option"
)

// GoogleCloud encapsulates all Google Compute Engine calls. Implements
// core.ExecutorInterface directly (no embedded base) for compile-time coverage.
type GoogleCloud struct{}

// compile-time interface assertion
var _ core.ExecutorInterface = GoogleCloud{}

// resource kinds, spelled as they appear in Google resource paths
const (
	gcpKindInstance = "instances"
	gcpKindDisk     = "disks"
)

const (
	// core.TagKeyC66Stack in lowercase, because Google allows nothing else in a label
	gcpStackLabel = "c66-stack"
	// Google's limit for a label value, in characters
	gcpMaxLabelLength = 63
)

// ServersGet returns all VMs in the project, across every zone.
func (g GoogleCloud) ServersGet(ctx context.Context, vendorIDs []string, regions []string) ([]core.Server, error) {
	service, project, err := g.client(ctx)
	if err != nil {
		return nil, err
	}

	result := make([]core.Server, 0)
	err = service.Instances.AggregatedList(project).Pages(ctx, func(page *compute.InstanceAggregatedList) error {
		if page.Warning != nil {
			warnGCPScope(ctx, "instances", page.Warning.Code, page.Warning.Message)
		}
		for _, scope := range page.Unreachables {
			warnGCPScope(ctx, scope, "UNREACHABLE", "Google could not reach it")
		}
		for scope, list := range page.Items {
			if list.Warning != nil {
				warnGCPScope(ctx, scope, list.Warning.Code, list.Warning.Message)
			}
			for _, instance := range list.Instances {
				// GCE reports a stopped VM as TERMINATED, which janitor uses for one that is gone
				state := instance.Status
				if state == "TERMINATED" {
					state = "STOPPED"
				}
				result = append(result, core.Server{
					VendorID:   gcpVendorID(scope, gcpKindInstance, instance.Name, instance.Id),
					Name:       instance.Name,
					Age:        gcpAge(ctx, "server", instance.Name, instance.CreationTimestamp),
					Region:     gcpLocation(scope),
					State:      state,
					Tags:       gcpTags(instance.Name, instance.Labels),
					KeepReason: gcpKeepReason(instance.Labels),
				})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// ServerDelete removes the specified VM. A VM with deletion protection is
// refused by Google and reported as an error; the protection is left in place.
func (g GoogleCloud) ServerDelete(ctx context.Context, server core.Server) error {
	service, project, err := g.client(ctx)
	if err != nil {
		return err
	}
	listed, err := parseGCPVendorID(server.VendorID, gcpKindInstance)
	if err != nil {
		return err
	}
	if listed.scopeType != "zones" {
		return fmt.Errorf("invalid google cloud id %q: servers are always zonal", server.VendorID)
	}
	instance, err := service.Instances.Get(project, listed.location, listed.name).Context(ctx).Do()
	if err != nil {
		return fmt.Errorf("not deleting %s: %w", server.VendorID, err)
	}
	if err := checkGCPDeletable(server.VendorID, listed, server.Tags, instance.Id, instance.Labels); err != nil {
		return err
	}
	if err := checkGCPDisksDeletable(ctx, service, project, server.VendorID, instance.Disks); err != nil {
		return err
	}
	return gcpDeleteResult(service.Instances.Delete(project, listed.location, listed.name).Context(ctx).Do())
}

// ServerStop is unsupported on Google Cloud
func (g GoogleCloud) ServerStop(ctx context.Context, server core.Server) error {
	return core.ErrUnsupported
}

// ServerStart is unsupported on Google Cloud
func (g GoogleCloud) ServerStart(ctx context.Context, server core.Server) error {
	return core.ErrUnsupported
}

// SshKeysGet is unsupported: Cloud 66 puts keys in VM metadata, so they go with the VM.
func (g GoogleCloud) SshKeysGet(ctx context.Context) ([]core.SshKey, error) {
	return nil, core.ErrUnsupported
}

// SshKeyDelete is unsupported on Google Cloud
func (g GoogleCloud) SshKeyDelete(ctx context.Context, sshKey core.SshKey) error {
	return core.ErrUnsupported
}

// VolumesGet returns all zonal and regional disks with attachment status.
func (g GoogleCloud) VolumesGet(ctx context.Context) ([]core.Volume, error) {
	service, project, err := g.client(ctx)
	if err != nil {
		return nil, err
	}

	result := make([]core.Volume, 0)
	err = service.Disks.AggregatedList(project).Pages(ctx, func(page *compute.DiskAggregatedList) error {
		if page.Warning != nil {
			warnGCPScope(ctx, "disks", page.Warning.Code, page.Warning.Message)
		}
		for _, scope := range page.Unreachables {
			warnGCPScope(ctx, scope, "UNREACHABLE", "Google could not reach it")
		}
		for scope, list := range page.Items {
			if list.Warning != nil {
				warnGCPScope(ctx, scope, list.Warning.Code, list.Warning.Message)
			}
			for _, disk := range list.Disks {
				result = append(result, core.Volume{
					VendorID:   gcpVendorID(scope, gcpKindDisk, disk.Name, disk.Id),
					Name:       disk.Name,
					Age:        gcpDiskAge(ctx, disk),
					Region:     gcpLocation(scope),
					Attached:   len(disk.Users) > 0,
					Tags:       gcpTags(disk.Name, disk.Labels),
					KeepReason: gcpKeepReason(disk.Labels),
				})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// VolumeDelete removes the specified zonal or regional disk.
func (g GoogleCloud) VolumeDelete(ctx context.Context, volume core.Volume) error {
	service, project, err := g.client(ctx)
	if err != nil {
		return err
	}
	listed, err := parseGCPVendorID(volume.VendorID, gcpKindDisk)
	if err != nil {
		return err
	}
	disk, err := getGCPDisk(ctx, service, project, listed)
	if err != nil {
		return fmt.Errorf("not deleting %s: %w", volume.VendorID, err)
	}
	if err := checkGCPDeletable(volume.VendorID, listed, volume.Tags, disk.Id, disk.Labels); err != nil {
		return err
	}
	if len(disk.Users) > 0 {
		return fmt.Errorf("not deleting %s: it is attached again", volume.VendorID)
	}
	// age only grows, unless the disk was detached again or a timestamp became unusable
	if gcpDiskAge(ctx, disk) < volume.Age {
		return fmt.Errorf("not deleting %s: it was attached and detached since it was listed, or has no usable timestamp", volume.VendorID)
	}
	if listed.scopeType == "regions" {
		return gcpDeleteResult(service.RegionDisks.Delete(project, listed.location, listed.name).Context(ctx).Do())
	}
	return gcpDeleteResult(service.Disks.Delete(project, listed.location, listed.name).Context(ctx).Do())
}

// getGCPDisk fetches a zonal or regional disk.
func getGCPDisk(ctx context.Context, service *compute.Service, project string, disk gcpResource) (*compute.Disk, error) {
	if disk.scopeType == "regions" {
		return service.RegionDisks.Get(project, disk.location, disk.name).Context(ctx).Do()
	}
	return service.Disks.Get(project, disk.location, disk.name).Context(ctx).Do()
}

// checkGCPDisksDeletable refuses a server's delete when Google would delete a disk along with it
// that must stay, or that cannot be checked: main judges the server without looking at its disks.
func checkGCPDisksDeletable(ctx context.Context, service *compute.Service, project, serverID string, attached []*compute.AttachedDisk) error {
	for _, attachment := range attached {
		// a local SSD has no disk resource, so it cannot carry a marker
		if !attachment.AutoDelete || attachment.Type == "SCRATCH" {
			continue
		}
		source, err := parseGCPDiskSource(attachment.Source, project)
		if err != nil {
			return fmt.Errorf("not deleting %s: cannot check disk %q, which would be deleted with it: %w", serverID, attachment.DeviceName, err)
		}
		disk, err := getGCPDisk(ctx, service, project, source)
		if err != nil {
			return fmt.Errorf("not deleting %s: cannot check disk %s, which would be deleted with it: %w", serverID, attachment.Source, err)
		}
		if reason := gcpDiskKeepReason(source.name, disk.Labels); reason != "" {
			return fmt.Errorf("not deleting %s: disk %s would be deleted with it, but must stay: %s", serverID, attachment.Source, reason)
		}
	}
	return nil
}

// parseGCPDiskSource reads the disk URL of an attachment. The result has no id, because the URL has none.
func parseGCPDiskSource(source, project string) (gcpResource, error) {
	parts := strings.Split(gcpPath(source), "/")
	if len(parts) != 5 || parts[0] != project || (parts[1] != "zones" && parts[1] != "regions") ||
		parts[2] == "" || parts[3] != gcpKindDisk || parts[4] == "" {
		return gcpResource{}, fmt.Errorf("its source %q is not a disk in project %q", source, project)
	}
	return gcpResource{scopeType: parts[1], location: parts[2], name: parts[4]}, nil
}

// gcpDiskKeepReason says why a disk may not go along with its server, or "" when it may.
// These are the rules that main applies to a detached disk.
func gcpDiskKeepReason(name string, labels map[string]string) string {
	if reason := gcpKeepReason(labels); reason != "" {
		return reason
	}
	tags := gcpTags(name, labels)
	for _, marker := range []string{core.TagPermanent, core.TagSample} {
		if slices.Contains(tags, gcpMarkerTag(marker)) {
			return "marked " + marker
		}
	}
	return ""
}

// gcpKeepReason says why something with these labels must never be deleted, or "" when it may be.
// Only Cloud 66 sets the stack label, so without it nobody knows what the resource is for.
func gcpKeepReason(labels map[string]string) string {
	stack := labels[gcpStackLabel]
	if stack == "" {
		return "no " + gcpStackLabel + " label"
	}
	// the part that was cut off could have said permanent
	if utf8.RuneCountInString(stack) >= gcpMaxLabelLength {
		return gcpStackLabel + " label may be cut off"
	}
	return ""
}

// gcpID builds "<scope>/<kind>/<name>" from an aggregated-list key such as
// "zones/us-central1-a": names are only unique within a scope, so a delete needs both.
func gcpID(scope, kind, name string) string {
	return scope + "/" + kind + "/" + name
}

// gcpVendorID appends Google's numeric ID to gcpID: a name can be reused by a new resource, the number cannot.
func gcpVendorID(scope, kind, name string, id uint64) string {
	return gcpID(scope, kind, name) + "/" + strconv.FormatUint(id, 10)
}

// gcpResource is a parsed VendorID of a server or disk.
type gcpResource struct {
	scopeType string // "zones" or "regions"
	location  string
	name      string
	id        uint64
}

// parseGCPVendorID is the strict inverse of gcpVendorID: anything unexpected is an error,
// so a malformed ID can never delete a different resource.
func parseGCPVendorID(vendorID, kind string) (gcpResource, error) {
	parts := strings.Split(vendorID, "/")
	if len(parts) != 5 || parts[1] == "" || parts[2] != kind || parts[3] == "" {
		return gcpResource{}, fmt.Errorf("invalid google cloud id %q: want <scope>/%s/<name>/<number>", vendorID, kind)
	}
	if parts[0] != "zones" && parts[0] != "regions" {
		return gcpResource{}, fmt.Errorf("invalid google cloud id %q: unknown scope %q", vendorID, parts[0])
	}
	// 0 means that the listing had no ID, so nothing could prove what gets deleted
	id, err := strconv.ParseUint(parts[4], 10, 64)
	if err != nil || id == 0 {
		return gcpResource{}, fmt.Errorf("invalid google cloud id %q: %q is not a positive number", vendorID, parts[4])
	}
	return gcpResource{scopeType: parts[0], location: parts[1], name: parts[3], id: id}, nil
}

// checkGCPDeletable refuses a delete when the resource must stay, or is no longer the one that main judged:
// deletes go by name, and earlier ones can take long enough for a name to be reused.
func checkGCPDeletable(vendorID string, listed gcpResource, listedTags []string, currentID uint64, currentLabels map[string]string) error {
	if currentID != listed.id {
		return fmt.Errorf("not deleting %s: its name now belongs to another resource, with id %d", vendorID, currentID)
	}
	if reason := gcpKeepReason(currentLabels); reason != "" {
		return fmt.Errorf("not deleting %s: %s", vendorID, reason)
	}
	if currentTags := gcpTags(listed.name, currentLabels); !slices.Equal(currentTags, listedTags) {
		return fmt.Errorf("not deleting %s: its tags changed from %v to %v", vendorID, listedTags, currentTags)
	}
	return nil
}

// gcpLocation returns the zone or region name from an aggregated-list key.
func gcpLocation(scope string) string {
	return scope[strings.LastIndex(scope, "/")+1:]
}

// gcpAge returns the age in days, or 0 (which main never deletes) with a
// warning when the timestamp is missing or malformed.
func gcpAge(ctx context.Context, what, name, created string) float64 {
	createdAt, err := time.Parse(time.RFC3339, created)
	if err != nil {
		core.Warnf(ctx, "cannot parse creation time %q for %s %q", created, what, name)
		return 0
	}
	return time.Since(createdAt).Hours() / 24.0
}

// gcpDiskAge counts from the last detach when there was one: a disk that is being moved to another
// server is detached for a moment, however old it is.
func gcpDiskAge(ctx context.Context, disk *compute.Disk) float64 {
	age := gcpAge(ctx, "volume", disk.Name, disk.CreationTimestamp)
	if disk.LastDetachTimestamp == "" {
		return age
	}
	return math.Min(age, gcpAge(ctx, "volume", disk.Name, disk.LastDetachTimestamp))
}

// warnGCPScope surfaces a listing problem and reports whether results are missing. Every
// empty zone or region carries NO_RESULTS_ON_PAGE, which is not a problem.
func warnGCPScope(ctx context.Context, scope, code, message string) bool {
	if code == "NO_RESULTS_ON_PAGE" {
		return false
	}
	core.Warnf(ctx, "google cloud listing incomplete for %s: %s %s", scope, code, message)
	return true
}

// gcpTags converts labels to sorted "key=value" tags, plus one that main understands for every marker found.
func gcpTags(name string, labels map[string]string) []string {
	result := make([]string, 0, len(labels))
	for key, value := range labels {
		result = append(result, key+"="+value)
	}
	// main matches whole words in label values, which misses names that Cloud 66 glues together
	// (c66<stack><server>-<random>) and labels such as permanent=true
	text := strings.ToLower(name + " " + strings.Join(result, " "))
	for _, marker := range []string{core.TagPermanent, core.TagLong, core.TagSample} {
		if strings.Contains(text, marker) {
			result = append(result, gcpMarkerTag(marker))
		}
	}
	sort.Strings(result)
	return result
}

// gcpMarkerTag is the tag form in which main finds every marker, sample included.
func gcpMarkerTag(marker string) string {
	return core.TagKeyC66Stack + "=" + marker
}

// gcpDeleteResult reports a refused request or an operation that has already
// failed. It does not wait for the operation: whatever is left is retried next run.
func gcpDeleteResult(operation *compute.Operation, err error) error {
	if err != nil {
		return err
	}
	if operation.Error == nil {
		return nil
	}
	// joining an empty list gives nil, which would report the failure as a success
	if len(operation.Error.Errors) == 0 {
		return fmt.Errorf("google cloud operation %q failed without details", operation.Name)
	}
	failures := make([]error, 0, len(operation.Error.Errors))
	for _, failure := range operation.Error.Errors {
		failures = append(failures, fmt.Errorf("%s: %s", failure.Code, failure.Message))
	}
	return errors.Join(failures...)
}

// client returns a Compute Engine client and its project. The key must belong to the
// configured project, so changing only one of them cannot aim deletions somewhere else.
func (g GoogleCloud) client(ctx context.Context) (*compute.Service, string, error) {
	project, _ := ctx.Value(core.GCPProjectKey).(string)
	if project == "" {
		return nil, "", errors.New("no google cloud project configured")
	}
	credentials, _ := ctx.Value(core.GCPCredentialsKey).(string)
	var key struct {
		Type      string `json:"type"`
		ProjectID string `json:"project_id"`
	}
	// the parse error is dropped on purpose: it could quote part of the key
	if json.Unmarshal([]byte(credentials), &key) != nil || key.Type != string(option.ServiceAccount) {
		return nil, "", errors.New("google cloud credentials are not a service account key in JSON format")
	}
	if key.ProjectID != project {
		// without the configured value, because a key can end up there by mistake
		return nil, "", fmt.Errorf("google cloud key belongs to project %q, which is not the configured project", key.ProjectID)
	}

	opts := []option.ClientOption{
		option.WithAuthCredentialsJSON(option.ServiceAccount, []byte(credentials)),
		option.WithScopes(compute.ComputeScope),
	}
	// test seam: talk to a local server, without fetching a token
	if base, ok := ctx.Value(core.GCPBaseURLKey).(string); ok && base != "" {
		opts = []option.ClientOption{option.WithEndpoint(base), option.WithoutAuthentication()}
	}
	service, err := compute.NewService(ctx, opts...)
	if err != nil {
		return nil, "", err
	}
	return service, project, nil
}
