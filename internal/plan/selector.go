package plan

import (
	"fmt"
	"slices"
)

// controlPlane is the label of nodes that run the cluster itself.
const controlPlane = "node-role.kubernetes.io/control-plane"

// Selector says which nodes a policy is for. It works like a label selector in
// Kubernetes.
type Selector struct {
	MatchLabels      map[string]string `yaml:"matchLabels,omitempty"`
	MatchExpressions []Requirement     `yaml:"matchExpressions,omitempty"`
}

// Requirement is one condition of a Selector.
type Requirement struct {
	Key      string   `yaml:"key"`
	Operator string   `yaml:"operator"`
	Values   []string `yaml:"values,omitempty"`
}

// Selects reports whether the policy is for a node with these labels. Without a
// selector it is for every node outside the control plane.
func (p *Policy) Selects(labels map[string]string) bool {
	if p.Selector == nil {
		_, ok := labels[controlPlane]
		return !ok
	}
	for k, want := range p.Selector.MatchLabels {
		if got, ok := labels[k]; !ok || got != want {
			return false
		}
	}
	for _, r := range p.Selector.MatchExpressions {
		value, ok := labels[r.Key]
		var match bool
		switch r.Operator {
		case "Exists":
			match = ok
		case "DoesNotExist":
			match = !ok
		case "In":
			match = ok && slices.Contains(r.Values, value)
		case "NotIn":
			match = !ok || !slices.Contains(r.Values, value)
		}
		if !match {
			return false
		}
	}
	return true
}

func (s *Selector) validate() error {
	for _, r := range s.MatchExpressions {
		var values bool
		switch r.Operator {
		case "Exists", "DoesNotExist":
		case "In", "NotIn":
			values = true
		default:
			return fmt.Errorf("selector: operator is %q, want In, NotIn, Exists or DoesNotExist", r.Operator)
		}
		if r.Key == "" || values != (len(r.Values) > 0) {
			return fmt.Errorf("selector: %s needs a key, and values only for In and NotIn", r.Operator)
		}
	}
	return nil
}
