package executors

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/cloud66/janitor/core"
	"google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
)

// Google has no load balancer resource, only parts that reference each other. Cloud 66 gives
// the parts of one load balancer a shared name, which also finds what a failed delete left behind.
var gcpLBPartName = regexp.MustCompile(`^(lb\d+-[a-z]{3})-(?:httprule|httpsrule|httpproxy|httpsproxy|ssl-[a-z]{5}|reservedip|urlmap|service|healthcheck|instancegroup)$`)

// resource kinds of load balancer parts, spelled as they appear in Google resource paths
const (
	gcpKindForwardingRule = "forwardingRules"
	gcpKindHTTPSProxy     = "targetHttpsProxies"
	gcpKindHTTPProxy      = "targetHttpProxies"
	gcpKindCertificate    = "sslCertificates"
	gcpKindAddress        = "addresses"
	gcpKindURLMap         = "urlMaps"
	gcpKindBackendService = "backendServices"
	gcpKindHealthCheck    = "httpHealthChecks"
	gcpKindInstanceGroup  = "instanceGroups"
)

// gcpLBDeleteStages puts users before what they use, as Google demands. Every stage starts with a new check, which
// needs the instance group to see a server that joined, and the reserved IP for its label: those two go last.
var gcpLBDeleteStages = [][]string{
	{
		gcpKindForwardingRule,
		gcpKindHTTPSProxy,
		gcpKindHTTPProxy,
		gcpKindCertificate,
		gcpKindURLMap,
		gcpKindBackendService,
		gcpKindHealthCheck,
	},
	{gcpKindInstanceGroup},
	{gcpKindAddress},
}

const (
	// a full delete is about ten operations of a few seconds to a minute each
	gcpLBDeleteTimeout = 10 * time.Minute
	// Google may answer a wait early, so pause to avoid a busy loop
	gcpWaitPause = time.Second
	// main skips a load balancer with this instance count
	gcpUnknownCount = -1
)

// gcpLBPart is one resource of a load balancer.
type gcpLBPart struct {
	kind string
	name string
	zone string // instance groups only; every other part is global
}

// gcpLoadBalancer is a load balancer put back together from its parts.
type gcpLoadBalancer struct {
	core.LoadBalancer
	parts  []gcpLBPart
	groups map[string]bool // paths of the instance groups that hold its servers
	links  []string        // paths its parts send traffic to, other than instance groups
}

// gcpLBListing collects load balancers while their parts are being listed.
type gcpLBListing struct {
	project    string
	balancers  map[string]*gcpLoadBalancer // by shared name
	groupSizes map[string]int              // by instance group path, for the whole project
	incomplete bool
}

// LoadBalancersGet returns the load balancers Cloud 66 created, complete or partly deleted.
func (g GoogleCloud) LoadBalancersGet(ctx context.Context, flagMock bool) ([]core.LoadBalancer, error) {
	service, project, err := g.client(ctx)
	if err != nil {
		return nil, err
	}
	balancers, err := listGCPLoadBalancers(ctx, service, project)
	if err != nil {
		return nil, err
	}
	result := make([]core.LoadBalancer, 0, len(balancers))
	for _, balancer := range balancers {
		result = append(result, balancer.LoadBalancer)
	}
	return result, nil
}

// LoadBalancerDelete removes every part of the load balancer and waits for each to be gone. After a
// failure the reserved IP stays, so the next run still finds the label and can finish.
func (g GoogleCloud) LoadBalancerDelete(ctx context.Context, loadBalancer core.LoadBalancer) error {
	service, project, err := g.client(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, gcpLBDeleteTimeout)
	defer cancel()

	for stage, kinds := range gcpLBDeleteStages {
		parts, err := checkedGCPLoadBalancerParts(ctx, service, project, loadBalancer)
		if err != nil && stage == 0 {
			return err // nothing is deleted yet
		}
		if err == nil {
			err = deleteGCPLBParts(ctx, service, project, parts, kinds)
		}
		if err != nil && stage > 0 {
			return fmt.Errorf("not finished: parts of the load balancer are already deleted, so it no longer works: %w", err)
		}
		if err != nil {
			return fmt.Errorf("not finished: parts of the load balancer may already be deleted, so it may no longer work: %w", err)
		}
	}
	return nil
}

// checkedGCPLoadBalancerParts lists the load balancer again and returns its parts, or an error when it may no
// longer be deleted: what main judged can be minutes old, and a released IP cannot be taken back.
func checkedGCPLoadBalancerParts(ctx context.Context, service *compute.Service, project string, judged core.LoadBalancer) ([]gcpLBPart, error) {
	balancers, err := listGCPLoadBalancers(ctx, service, project)
	if err != nil {
		return nil, err
	}
	current, ok := balancers[judged.Name]
	if !ok {
		return nil, fmt.Errorf("google cloud load balancer %q not found", judged.Name)
	}
	if current.KeepReason != "" {
		return nil, fmt.Errorf("not deleting %s: %s", current.Name, current.KeepReason)
	}
	if current.InstanceCount == gcpUnknownCount {
		return nil, fmt.Errorf("not deleting %s: its instance count is now unknown", current.Name)
	}
	if current.InstanceCount > 0 {
		return nil, fmt.Errorf("not deleting %s: it now has %d instances", current.Name, current.InstanceCount)
	}
	// age only grows, unless a part was added or its timestamp became unusable
	if current.Age < judged.Age {
		return nil, fmt.Errorf("not deleting %s: a part is newer than when it was listed, or has no usable creation time", current.Name)
	}
	// only new tags count: a forwarding rule takes its own along, and a lost stack label is refused above
	isNew := func(tag string) bool { return !slices.Contains(judged.Tags, tag) }
	if slices.ContainsFunc(current.Tags, isNew) {
		return nil, fmt.Errorf("not deleting %s: its tags changed from %v to %v", current.Name, judged.Tags, current.Tags)
	}
	return current.parts, nil
}

// deleteGCPLBParts deletes the parts of the given kinds, in the order of the kinds.
func deleteGCPLBParts(ctx context.Context, service *compute.Service, project string, parts []gcpLBPart, kinds []string) error {
	var failures []error
	for _, kind := range kinds {
		for _, part := range parts {
			if part.kind != kind {
				continue
			}
			// without an error here, main would report a load balancer with parts left as deleted
			if ctx.Err() != nil {
				failures = append(failures, fmt.Errorf("stopped with parts left, the next one is %s/%s: %w", part.kind, part.name, ctx.Err()))
				return errors.Join(failures...)
			}
			// keep going after a failure: every part left behind can cost money
			if err := deleteGCPLBPart(ctx, service, project, part); err != nil {
				failures = append(failures, fmt.Errorf("%s/%s: %w", part.kind, part.name, err))
			}
		}
	}
	return errors.Join(failures...)
}

// listGCPLoadBalancers lists every kind of part in the project and groups them by shared name.
func listGCPLoadBalancers(ctx context.Context, service *compute.Service, project string) (map[string]*gcpLoadBalancer, error) {
	listing := &gcpLBListing{project: project, balancers: map[string]*gcpLoadBalancer{}, groupSizes: map[string]int{}}

	err := errors.Join(
		service.GlobalForwardingRules.List(project).Pages(ctx, func(page *compute.ForwardingRuleList) error {
			if page.Warning != nil {
				listing.warn(ctx, gcpKindForwardingRule, page.Warning.Code, page.Warning.Message)
			}
			for _, rule := range page.Items {
				listing.add(ctx, gcpLBPart{kind: gcpKindForwardingRule, name: rule.Name}, rule.CreationTimestamp, rule.Labels, rule.Target)
			}
			return nil
		}),
		service.TargetHttpsProxies.List(project).Pages(ctx, func(page *compute.TargetHttpsProxyList) error {
			if page.Warning != nil {
				listing.warn(ctx, gcpKindHTTPSProxy, page.Warning.Code, page.Warning.Message)
			}
			for _, proxy := range page.Items {
				listing.add(ctx, gcpLBPart{kind: gcpKindHTTPSProxy, name: proxy.Name}, proxy.CreationTimestamp, nil, proxy.UrlMap)
			}
			return nil
		}),
		service.TargetHttpProxies.List(project).Pages(ctx, func(page *compute.TargetHttpProxyList) error {
			if page.Warning != nil {
				listing.warn(ctx, gcpKindHTTPProxy, page.Warning.Code, page.Warning.Message)
			}
			for _, proxy := range page.Items {
				listing.add(ctx, gcpLBPart{kind: gcpKindHTTPProxy, name: proxy.Name}, proxy.CreationTimestamp, nil, proxy.UrlMap)
			}
			return nil
		}),
		service.SslCertificates.List(project).Pages(ctx, func(page *compute.SslCertificateList) error {
			if page.Warning != nil {
				listing.warn(ctx, gcpKindCertificate, page.Warning.Code, page.Warning.Message)
			}
			for _, certificate := range page.Items {
				listing.add(ctx, gcpLBPart{kind: gcpKindCertificate, name: certificate.Name}, certificate.CreationTimestamp, nil)
			}
			return nil
		}),
		service.GlobalAddresses.List(project).Pages(ctx, func(page *compute.AddressList) error {
			if page.Warning != nil {
				listing.warn(ctx, gcpKindAddress, page.Warning.Code, page.Warning.Message)
			}
			for _, address := range page.Items {
				balancer := listing.add(ctx, gcpLBPart{kind: gcpKindAddress, name: address.Name}, address.CreationTimestamp, address.Labels)
				if balancer != nil {
					balancer.KeepReason = gcpKeepReason(address.Labels)
				}
			}
			return nil
		}),
		service.UrlMaps.List(project).Pages(ctx, func(page *compute.UrlMapList) error {
			if page.Warning != nil {
				listing.warn(ctx, gcpKindURLMap, page.Warning.Code, page.Warning.Message)
			}
			for _, urlMap := range page.Items {
				link := urlMap.DefaultService
				// Cloud 66 creates none of these, and they can send traffic anywhere
				if len(urlMap.HostRules) > 0 || len(urlMap.PathMatchers) > 0 || urlMap.DefaultRouteAction != nil ||
					urlMap.DefaultUrlRedirect != nil || urlMap.DefaultCustomErrorResponsePolicy != nil {
					link = ""
				}
				listing.add(ctx, gcpLBPart{kind: gcpKindURLMap, name: urlMap.Name}, urlMap.CreationTimestamp, nil, link)
			}
			return nil
		}),
		service.BackendServices.List(project).Pages(ctx, func(page *compute.BackendServiceList) error {
			if page.Warning != nil {
				listing.warn(ctx, gcpKindBackendService, page.Warning.Code, page.Warning.Message)
			}
			for _, backendService := range page.Items {
				var links []string
				// Cloud 66 sets none of these, and they can answer visitors without any server
				if backendService.EnableCDN || backendService.SecurityPolicy != "" ||
					backendService.EdgeSecurityPolicy != "" || backendService.DynamicForwarding != nil {
					links = []string{""}
				}
				balancer := listing.add(ctx, gcpLBPart{kind: gcpKindBackendService, name: backendService.Name}, backendService.CreationTimestamp, nil, links...)
				if balancer == nil {
					continue
				}
				for _, backend := range backendService.Backends {
					balancer.groups[gcpPath(backend.Group)] = true
				}
			}
			return nil
		}),
		service.HttpHealthChecks.List(project).Pages(ctx, func(page *compute.HttpHealthCheckList) error {
			if page.Warning != nil {
				listing.warn(ctx, gcpKindHealthCheck, page.Warning.Code, page.Warning.Message)
			}
			for _, healthCheck := range page.Items {
				listing.add(ctx, gcpLBPart{kind: gcpKindHealthCheck, name: healthCheck.Name}, healthCheck.CreationTimestamp, nil)
			}
			return nil
		}),
		service.InstanceGroups.AggregatedList(project).Pages(ctx, func(page *compute.InstanceGroupAggregatedList) error {
			if page.Warning != nil {
				listing.warn(ctx, gcpKindInstanceGroup, page.Warning.Code, page.Warning.Message)
			}
			for _, scope := range page.Unreachables {
				listing.warn(ctx, scope, "UNREACHABLE", "Google could not reach it")
			}
			for scope, list := range page.Items {
				if list.Warning != nil {
					listing.warn(ctx, scope, list.Warning.Code, list.Warning.Message)
				}
				for _, group := range list.InstanceGroups {
					path := project + "/" + gcpID(scope, gcpKindInstanceGroup, group.Name)
					listing.groupSizes[path] = int(group.Size)
					balancer := listing.add(ctx, gcpLBPart{kind: gcpKindInstanceGroup, name: group.Name, zone: gcpLocation(scope)}, group.CreationTimestamp, nil)
					if balancer != nil {
						balancer.groups[path] = true
					}
				}
			}
			return nil
		}),
	)
	if err != nil {
		return nil, err
	}

	for _, balancer := range listing.balancers {
		balancer.InstanceCount = listing.instanceCount(balancer)
		// tags follow the order of the parts, which Google does not promise, and a delete compares them
		slices.Sort(balancer.Tags)
	}
	return listing.balancers, nil
}

// gcpPath cuts a resource URL down to a path that must match the "<project>/<scope>/<kind>/<name>" keys.
func gcpPath(url string) string {
	_, path, _ := strings.Cut(url, "/projects/")
	return path
}

// add files a part under its load balancer, or returns nil when Cloud 66 did not name it.
// links are the URLs of the parts it sends traffic to; an empty one makes the instance count unknown.
func (l *gcpLBListing) add(ctx context.Context, part gcpLBPart, created string, labels map[string]string, links ...string) *gcpLoadBalancer {
	match := gcpLBPartName.FindStringSubmatch(part.name)
	if match == nil {
		return nil
	}
	name := match[1]
	age := gcpAge(ctx, "load balancer part", part.name, created)

	balancer, ok := l.balancers[name]
	if !ok {
		balancer = &gcpLoadBalancer{
			LoadBalancer: core.LoadBalancer{
				Name: name, Age: age, Region: "global", Type: "googlecloud",
				// only its reserved IP can lift this: Cloud 66 replaces forwarding rules when SSL changes
				KeepReason: gcpKeepReason(nil),
			},
			groups: map[string]bool{},
		}
		l.balancers[name] = balancer
	}
	// the newest part decides, so one with an unknown age (0) keeps the whole load balancer
	balancer.Age = math.Min(balancer.Age, age)
	balancer.Tags = append(balancer.Tags, gcpTags(part.name, labels)...)
	balancer.parts = append(balancer.parts, part)
	for _, link := range links {
		balancer.links = append(balancer.links, gcpPath(link))
	}
	return balancer
}

// warn surfaces a listing problem. With anything missing, no instance count can be trusted.
func (l *gcpLBListing) warn(ctx context.Context, scope, code, message string) {
	if warnGCPScope(ctx, scope, code, message) {
		l.incomplete = true
	}
}

// instanceCount adds up the balancer's instance groups. A group that was not listed, or traffic that
// leaves the balancer's own parts, makes the count unknown, never zero, because zero means "delete".
func (l *gcpLBListing) instanceCount(balancer *gcpLoadBalancer) int {
	if l.incomplete {
		return gcpUnknownCount
	}
	own := map[string]bool{}
	for _, part := range balancer.parts {
		own[l.project+"/"+gcpID("global", part.kind, part.name)] = true
	}
	for _, path := range balancer.links {
		if !own[path] {
			return gcpUnknownCount
		}
	}
	count := 0
	for path := range balancer.groups {
		size, ok := l.groupSizes[path]
		if !ok {
			return gcpUnknownCount
		}
		count += size
	}
	return count
}

// deleteGCPLBPart deletes one part and waits until it is gone, as the next part may be in use by it.
func deleteGCPLBPart(ctx context.Context, service *compute.Service, project string, part gcpLBPart) error {
	operation, err := startGCPLBPartDelete(ctx, service, project, part)
	// a part may already be gone, as Cloud 66 deletes its own load balancers too
	var apiErr *googleapi.Error
	if errors.As(err, &apiErr) && apiErr.Code == http.StatusNotFound {
		return nil
	}
	if err != nil {
		return err
	}

	name := operation.Name
	for {
		if part.kind == gcpKindInstanceGroup {
			operation, err = service.ZoneOperations.Wait(project, part.zone, name).Context(ctx).Do()
		} else {
			operation, err = service.GlobalOperations.Wait(project, name).Context(ctx).Do()
		}
		if err != nil {
			return err
		}
		if operation.Status == "DONE" {
			return gcpDeleteResult(operation, nil)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(gcpWaitPause):
		}
	}
}

// startGCPLBPartDelete sends the delete request that matches the part's kind.
func startGCPLBPartDelete(ctx context.Context, service *compute.Service, project string, part gcpLBPart) (*compute.Operation, error) {
	switch part.kind {
	case gcpKindForwardingRule:
		return service.GlobalForwardingRules.Delete(project, part.name).Context(ctx).Do()
	case gcpKindHTTPSProxy:
		return service.TargetHttpsProxies.Delete(project, part.name).Context(ctx).Do()
	case gcpKindHTTPProxy:
		return service.TargetHttpProxies.Delete(project, part.name).Context(ctx).Do()
	case gcpKindCertificate:
		return service.SslCertificates.Delete(project, part.name).Context(ctx).Do()
	case gcpKindAddress:
		return service.GlobalAddresses.Delete(project, part.name).Context(ctx).Do()
	case gcpKindURLMap:
		return service.UrlMaps.Delete(project, part.name).Context(ctx).Do()
	case gcpKindBackendService:
		return service.BackendServices.Delete(project, part.name).Context(ctx).Do()
	case gcpKindHealthCheck:
		return service.HttpHealthChecks.Delete(project, part.name).Context(ctx).Do()
	case gcpKindInstanceGroup:
		return service.InstanceGroups.Delete(project, part.zone, part.name).Context(ctx).Do()
	}
	return nil, fmt.Errorf("unknown load balancer part %q", part.kind)
}
