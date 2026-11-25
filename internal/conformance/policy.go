package conformance

import (
	_ "embed"
	"fmt"
	"os"
	"slices"

	"gopkg.in/yaml.v3"
)

//go:embed policy.yaml
var defaultPolicy []byte

type Check struct {
	Fact  string `yaml:"fact"`
	Op    string `yaml:"op"`
	Value any    `yaml:"value,omitempty"`
}

const (
	PhaseCreate = "create"
	PhaseDeploy = "deploy"
)

type Rule struct {
	ID          string   `yaml:"id"`
	Description string   `yaml:"description"`
	Severity    string   `yaml:"severity"`
	Required    bool     `yaml:"required,omitempty"`
	Phases      []string `yaml:"phases,omitempty"`
	When        *Check   `yaml:"when,omitempty"`
	Assert      Check    `yaml:"assert"`
}

func (r Rule) appliesTo(phase string) bool {
	if len(r.Phases) == 0 {
		return phase == PhaseCreate
	}
	return slices.Contains(r.Phases, phase)
}

// Enforcement modes: "audit" (default) skips a fact it cannot gather, "enforce" fails
// closed on it (ADR atlas-api/0016).
const (
	ModeAudit   = "audit"
	ModeEnforce = "enforce"
)

type Policy struct {
	MinScore int    `yaml:"minScore,omitempty"`
	Mode     string `yaml:"mode,omitempty"`
	Rules    []Rule `yaml:"rules"`
}

func (p Policy) enforcing() bool { return p.Mode == ModeEnforce }

func (p Policy) ForPhase(phase string) Policy {
	out := Policy{MinScore: p.MinScore, Mode: p.Mode}
	for _, r := range p.Rules {
		if r.appliesTo(phase) {
			out.Rules = append(out.Rules, r)
		}
	}
	return out
}

func Default() (Policy, error) { return parse(defaultPolicy) }

func Load(path string) (Policy, error) {
	if path == "" {
		return Default()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Policy{}, fmt.Errorf("read policy %q: %w", path, err)
	}
	return parse(data)
}

func parse(data []byte) (Policy, error) {
	var p Policy
	if err := yaml.Unmarshal(data, &p); err != nil {
		return Policy{}, fmt.Errorf("parse policy: %w", err)
	}
	return p, nil
}
