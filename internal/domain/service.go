package domain

import (
	"fmt"
	"regexp"
)

const (
	SupportedLanguage = "go"
	SupportedDatabase = "postgres"
	MinReplicas       = 1
	MaxReplicas       = 10
	DefaultReplicas   = 1
	MaxNameLen        = 63

	StatusRegistered     = "registered"
	StatusProvisioning   = "provisioning"
	StatusRepoCreated    = "repo_created"
	StatusProvisioned    = "provisioned"
	StatusBlocked        = "blocked"
	StatusDeprovisioning = "deprovisioning"
)

// DNS-1035 label: the name is also a Terraform module name, which can't start with a digit.
var serviceName = regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type EnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type ConformanceResult struct {
	ID          string `json:"id"`
	Description string `json:"description"`
	Severity    string `json:"severity"` // high | medium | low
	Pass        bool   `json:"pass"`
	Unverified  bool   `json:"unverified,omitempty"`
}

type CommitStatus struct {
	State       string // success | failure | pending | error
	Description string
}

type ConformanceReport struct {
	Score   int                 `json:"score"`
	Max     int                 `json:"max"`
	Percent int                 `json:"percent"`
	Passed  int                 `json:"passed"`
	Failed  int                 `json:"failed"`
	Results []ConformanceResult `json:"results"`
}

type Database struct {
	Enabled bool   `json:"enabled"`
	Type    string `json:"type,omitempty"`
}

type Service struct {
	Name        string   `json:"name"`
	Language    string   `json:"language"`
	Replicas    int      `json:"replicas"`
	Database    Database `json:"database"`
	Env         []EnvVar `json:"env,omitempty"`
	Status      string   `json:"status,omitempty"`
	RepoURL     string   `json:"repoUrl,omitempty"`
	InfraPRURL  string   `json:"infraPrUrl,omitempty"`
	GitopsPRURL string   `json:"gitopsPrUrl,omitempty"`
	URL         string   `json:"url,omitempty"`
	CreatedAt   string   `json:"createdAt,omitempty"`

	// Read from Argo CD at request time and never persisted: the catalog stays a
	// projection of the desired (git) state (ADR atlas-api/0012).
	Sync   string `json:"sync,omitempty"`
	Health string `json:"health,omitempty"`

	Conformance *ConformanceReport `json:"conformance,omitempty"`
	ProvisionMs int64              `json:"provisionMs,omitempty"`
}

func (s Service) SameSpec(o Service) bool {
	if s.Name != o.Name || s.Language != o.Language || s.Replicas != o.Replicas ||
		s.Database != o.Database || len(s.Env) != len(o.Env) {
		return false
	}
	for i := range s.Env {
		if s.Env[i] != o.Env[i] {
			return false
		}
	}
	return true
}

type Event struct {
	ID      int64  `json:"id"`
	Service string `json:"service"`
	Type    string `json:"type"`
	Outcome string `json:"outcome"`         // ok | error | blocked
	Actor   string `json:"actor,omitempty"` // X-Atlas-Actor header; "api" by default
	Detail  string `json:"detail,omitempty"`
	At      string `json:"at"`
}

const (
	EventRegistered      = "service.registered"
	EventConformance     = "conformance.evaluated"
	EventProvisioned     = "provision.succeeded"
	EventGateBlocked     = "gate.blocked"
	EventProvisionFailed = "provision.failed"
	EventReplayed        = "create.replayed"
	EventConflict        = "create.conflict"
	EventDeprovisioned   = "deprovision.succeeded"
	EventDeprovisionFail = "deprovision.failed"

	// Ingested from the day-2 pipeline: the deploy runs in CI, not through the API.
	EventDeployPromoted = "deploy.promoted"
	EventDeployRollback = "deploy.rolled_back"

	// Ingested from the Terraform runner after apply.
	EventInfraApplied   = "infra.applied"
	EventInfraDestroyed = "infra.destroyed"

	// Derived by the observer poller on a status transition.
	EventArgoHealthy     = "argocd.healthy"
	EventArgoProgressing = "argocd.progressing"
	EventArgoDegraded    = "argocd.degraded"

	// Transparency (ADR atlas-api/0016): an unverifiable fact is recorded, not silent.
	EventConformanceSkipped     = "conformance.skipped"
	EventConformanceUnreachable = "conformance.unreachable"
)

var IngestableEventTypes = map[string]bool{
	EventDeployPromoted: true,
	EventDeployRollback: true,
	EventInfraApplied:   true,
	EventInfraDestroyed: true,
}

type CreateServiceRequest struct {
	Name     string    `json:"name"`
	Language string    `json:"language"`
	Replicas *int      `json:"replicas"`
	Database *Database `json:"database"`
	Env      []EnvVar  `json:"env"`
}

type FieldError struct {
	Field  string `json:"field"`
	Reason string `json:"reason"`
}

func (r CreateServiceRequest) Validate() (Service, []FieldError) {
	var errs []FieldError

	switch {
	case r.Name == "":
		errs = append(errs, FieldError{"name", "is required"})
	case len(r.Name) > MaxNameLen:
		errs = append(errs, FieldError{"name", "must be at most 63 characters"})
	case !serviceName.MatchString(r.Name):
		errs = append(errs, FieldError{"name", "must start with a lowercase letter and contain only lowercase alphanumerics and '-'"})
	}

	switch {
	case r.Language == "":
		errs = append(errs, FieldError{"language", "is required"})
	case r.Language != SupportedLanguage:
		errs = append(errs, FieldError{"language", `must be "` + SupportedLanguage + `"`})
	}

	replicas := DefaultReplicas
	if r.Replicas != nil {
		replicas = *r.Replicas
		if replicas < MinReplicas || replicas > MaxReplicas {
			errs = append(errs, FieldError{"replicas", "must be between 1 and 10"})
		}
	}

	var db Database
	if r.Database != nil {
		db.Enabled = r.Database.Enabled
		if db.Enabled {
			switch r.Database.Type {
			case "":
				errs = append(errs, FieldError{"database.type", "is required when database.enabled is true"})
			case SupportedDatabase:
				db.Type = r.Database.Type
			default:
				errs = append(errs, FieldError{"database.type", `must be "` + SupportedDatabase + `"`})
			}
		}
	}

	seen := make(map[string]bool, len(r.Env))
	for i, e := range r.Env {
		field := fmt.Sprintf("env[%d].name", i)
		switch {
		case e.Name == "":
			errs = append(errs, FieldError{field, "is required"})
		case !envName.MatchString(e.Name):
			errs = append(errs, FieldError{field, "must be a valid environment variable name"})
		case seen[e.Name]:
			errs = append(errs, FieldError{field, "is duplicated"})
		default:
			seen[e.Name] = true
		}
	}

	if len(errs) > 0 {
		return Service{}, errs
	}

	return Service{
		Name:     r.Name,
		Language: r.Language,
		Replicas: replicas,
		Database: db,
		Env:      r.Env,
		Status:   StatusRegistered,
	}, nil
}
