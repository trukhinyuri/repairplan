package plan

import (
	"errors"
	"fmt"
	"time"

	"go.yaml.in/yaml/v3"
)

// nodeHealthCheck is the policy object of Medik8s, remediation.medik8s.io.
type nodeHealthCheck struct {
	APIVersion string    `yaml:"apiVersion"`
	Kind       string    `yaml:"kind"`
	Metadata   yaml.Node `yaml:"metadata"`
	Status     yaml.Node `yaml:"status"`
	Spec       struct {
		Selector            Selector `yaml:"selector"`
		UnhealthyConditions []struct {
			Type     string   `yaml:"type"`
			Status   string   `yaml:"status"`
			Duration Duration `yaml:"duration"`
		} `yaml:"unhealthyConditions"`
		MinHealthy              *Amount   `yaml:"minHealthy"`
		MaxUnhealthy            *Amount   `yaml:"maxUnhealthy"`
		StormCooldownDuration   Duration  `yaml:"stormCooldownDuration"`
		HealthyDelay            string    `yaml:"healthyDelay"`
		PauseRequests           []string  `yaml:"pauseRequests"`
		RemediationTemplate     yaml.Node `yaml:"remediationTemplate"`
		EscalatingRemediations  yaml.Node `yaml:"escalatingRemediations"`
		ControlPlaneRemediation yaml.Node `yaml:"controlPlaneRemediation"`
	} `yaml:"spec"`
}

// assumedRepair is used when nothing says how long a repair takes.
const assumedRepair = Duration(time.Hour)

// policy translates the object. What it cannot express becomes a note, or an
// error if the replay would tell a different story without it.
func (c *nodeHealthCheck) policy() (*Policy, error) {
	var meta struct {
		Name string `yaml:"name"`
	}
	if err := c.Metadata.Decode(&meta); err != nil {
		return nil, err
	}
	p := &Policy{Name: meta.Name, Selector: &c.Spec.Selector, guessed: true, Medik8s: true}
	note := func(format string, args ...any) { p.Notes = append(p.Notes, fmt.Sprintf(format, args...)) }

	if len(c.Spec.UnhealthyConditions) == 0 { // the defaults of the API
		for _, status := range []string{"False", "Unknown"} {
			check := "Ready=" + status
			p.Rules = append(p.Rules, Rule{Name: check, Check: check, For: Duration(5 * time.Minute), Repair: assumedRepair})
		}
	}
	for _, u := range c.Spec.UnhealthyConditions {
		check := checkName(u.Type + "=" + u.Status)
		p.Rules = append(p.Rules, Rule{Name: check, Check: check, For: u.Duration, Repair: assumedRepair})
	}

	limit := Limit{Count: "unhealthy", HealthyFor: c.Spec.StormCooldownDuration}
	switch low, high := c.Spec.MinHealthy, c.Spec.MaxUnhealthy; {
	case (low == nil) == (high == nil):
		return nil, errors.New("spec needs either minHealthy or maxUnhealthy")
	case high != nil:
		limit.Max = &Amount{high.Amount}
		limit.Max.Up = true // NodeHealthCheck rounds up
	case !low.Percent:
		return nil, errors.New("spec.minHealthy: only a percentage can be replayed, maxUnhealthy can be a number")
	default:
		// 51% healthy, rounded up, leaves 49% unhealthy, rounded down.
		limit.Max = &Amount{low.Amount}
		limit.Max.N = 100 - low.N
	}
	p.Limits = []Limit{limit}

	if limit.HealthyFor > 0 {
		note("stormCooldownDuration is replayed as healthyFor: each node counts until it has been healthy for %s. This is close, but not the same.", limit.HealthyFor)
	}
	if c.Spec.HealthyDelay != "" {
		note("healthyDelay is not replayed. Add it to -repair.")
	}
	if !c.Spec.EscalatingRemediations.IsZero() {
		note("escalatingRemediations are not replayed. Every repair works the first time.")
	}
	if !c.Spec.ControlPlaneRemediation.IsZero() {
		note("controlPlaneRemediation is not replayed.")
	}
	if len(c.Spec.PauseRequests) > 0 {
		note("The object is paused now. The replay ignores that.")
	}
	return p, nil
}
