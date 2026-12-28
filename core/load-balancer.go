package core

// LoadBalancer main server model
type LoadBalancer struct {
	Name            string
	Age             float64
	InstanceCount   int
	Region          string
	Type            string
	Tags            []string // normalized as "key=value" strings across all clouds
	LoadBalancerArn string
	TargetGroupArns []string
	ListenerArns    []string
	// why it must never be deleted, set by an executor whose cloud has such a rule; empty when only main's rules count
	KeepReason string
}

// LoadBalancerSorter sorts load balancers by age (descending — oldest first).
// B1: previous doc said "by name"; the Less implementation sorts by Age desc.
type LoadBalancerSorter []LoadBalancer

func (s LoadBalancerSorter) Len() int           { return len(s) }
func (s LoadBalancerSorter) Swap(i, j int)      { s[i], s[j] = s[j], s[i] }
func (s LoadBalancerSorter) Less(i, j int) bool { return s[i].Age > s[j].Age }
