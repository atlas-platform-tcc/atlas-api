package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/atlas-platform-tcc/atlas-api/internal/argocd"
	"github.com/atlas-platform-tcc/atlas-api/internal/conformance"
	"github.com/atlas-platform-tcc/atlas-api/internal/domain"
	"github.com/atlas-platform-tcc/atlas-api/internal/provisioner"
	"github.com/atlas-platform-tcc/atlas-api/internal/store"
)

type Provisioner interface {
	Provision(ctx context.Context, svc domain.Service) (provisioner.Result, error)
	Deprovision(ctx context.Context, name string, force bool) (provisioner.DeprovisionResult, error)
}

type Observer interface {
	AppStatus(ctx context.Context, name string) (argocd.Status, error)
	AppStatuses(ctx context.Context) (map[string]argocd.Status, error)
}

type Verifier interface {
	BranchProtected(ctx context.Context, repo string) (bool, error)
	CommitStatuses(ctx context.Context, repo, sha string) (map[string]domain.CommitStatus, error)
}

type Server struct {
	store       store.Store
	provisioner Provisioner
	observer    Observer
	// spawn runs the async provisioning goroutine (ADR atlas-api/0018); tests override it
	// to run inline. inflight guards against two goroutines provisioning the same service.
	spawn               func(func())
	inflight            sync.Map
	persistTimeout      time.Duration // budget for the writes after Provision
	policy              conformance.Policy
	verifier            Verifier
	approvedImagePrefix string
}

func NewServer(s store.Store) *Server {
	return &Server{store: s, spawn: func(f func()) { go f() }, persistTimeout: 10 * time.Second}
}

func (s *Server) syncSpawn() *Server {
	s.spawn = func(f func()) { f() }
	return s
}

func (s *Server) startProvision(name string) bool {
	_, loaded := s.inflight.LoadOrStore(name, true)
	return !loaded
}

// isProvisioning reports whether a goroutine currently holds the slot for name. A
// service persisted as "provisioning" without a slot is orphaned (the process crashed
// mid-run) and must stay resumable.
func (s *Server) isProvisioning(name string) bool {
	_, ok := s.inflight.Load(name)
	return ok
}

func (s *Server) WithProvisioner(p Provisioner) *Server {
	s.provisioner = p
	return s
}

func (s *Server) WithPolicy(p conformance.Policy) *Server {
	s.policy = p
	return s
}

func (s *Server) WithVerifier(v Verifier) *Server {
	s.verifier = v
	return s
}

func (s *Server) WithApprovedRegistry(prefix string) *Server {
	s.approvedImagePrefix = prefix
	return s
}

func (s *Server) WithObserver(o Observer) *Server {
	s.observer = o
	return s
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("POST /services", s.createService)
	mux.HandleFunc("GET /services", s.listServices)
	mux.HandleFunc("GET /services/{name}", s.getService)
	mux.HandleFunc("DELETE /services/{name}", s.deleteService)
	mux.HandleFunc("GET /services/{name}/events", s.listServiceEvents)
	mux.HandleFunc("POST /services/{name}/events", s.ingestEvent)
	mux.HandleFunc("POST /services/{name}/conformance", s.checkConformance)
	mux.HandleFunc("GET /events", s.listEvents)
	return mux
}

// pinnedTag matches an immutable image tag (a commit SHA / hex digest), not :latest.
var pinnedTag = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

func imagePinned(image string) bool {
	if image == "" {
		return false
	}
	if strings.Contains(image, "@sha256:") {
		return true
	}
	i := strings.LastIndex(image, ":")
	if i < 0 {
		return false
	}
	return pinnedTag.MatchString(image[i+1:])
}

// coveragePctRe parses the first integer run in a status description ("72%" or "72").
// The CI controls that text, so the first digit run is the coverage value.
var coveragePctRe = regexp.MustCompile(`\d+`)

func imageSHA(image string) string {
	if i := strings.LastIndex(image, ":"); i >= 0 {
		return image[i+1:]
	}
	return ""
}

// checkConformance evaluates a proposed day-2 change against the deploy-phase rules of
// the same versioned policy (ADR atlas-api/0019). The pipeline sends only the image and
// replicas: the remaining facts are verified by the API in the Git provider (branch
// protection, CI-published commit statuses), trusted provenance instead of self-reported
// values. A fact it cannot gather stays unverified — best-effort in audit mode, a gate
// failure in enforce mode.
func (s *Server) checkConformance(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	actor := r.Header.Get("X-Atlas-Actor")
	if actor == "" {
		actor = "api"
	}
	var body struct {
		Image    string `json:"image"`
		Replicas *int   `json:"replicas"` // omitted by a deploy that only bumps the image
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, errorBody{Error: "invalid_json", Message: "request body is not valid JSON"})
		return
	}
	approvedPrefix := s.approvedImagePrefix
	if approvedPrefix == "" {
		approvedPrefix = provisioner.Registry + "/" // fallback when the org is unknown
	}
	facts := conformance.Facts{
		"image.pinned":           imagePinned(body.Image),
		"image.approvedRegistry": strings.HasPrefix(body.Image, approvedPrefix),
	}
	// A bare image bump would otherwise read as replicas=0 and fail replicas-in-bounds.
	if body.Replicas != nil {
		facts["replicas"] = *body.Replicas
		facts["resources.totalCpuMillis"] = *body.Replicas * provisioner.LimitCPUMillis
	}
	if s.verifier != nil {
		ctx := r.Context()
		if bp, err := s.verifier.BranchProtected(ctx, name); err != nil {
			s.recordEvent(ctx, actor, name, domain.EventConformanceUnreachable, "warn", "branch protection: "+err.Error())
		} else {
			facts["repo.branchProtected"] = bp
		}
		if sha := imageSHA(body.Image); sha != "" {
			if st, err := s.verifier.CommitStatuses(ctx, name, sha); err != nil {
				s.recordEvent(ctx, actor, name, domain.EventConformanceUnreachable, "warn", "commit status: "+err.Error())
			} else {
				if scan, ok := st["atlas/scan"]; ok {
					facts["scan.passed"] = scan.State == "success"
				}
				if lint, ok := st["atlas/lint"]; ok {
					facts["lint.passed"] = lint.State == "success"
				}
				if cov, ok := st["atlas/coverage"]; ok {
					if n := coveragePctRe.FindString(cov.Description); n != "" {
						pct, _ := strconv.Atoi(n)
						facts["tests.coveragePct"] = pct
					}
				}
			}
		}
	}

	pol := s.policy.ForPhase(conformance.PhaseDeploy)
	report := conformance.Evaluate(pol, facts)
	if unv := unverifiedRuleSummary(report); unv != "" {
		s.recordEvent(r.Context(), actor, name, domain.EventConformanceSkipped, "warn", "unverified: "+unv)
	}
	if ok, _ := pol.Gate(report); !ok {
		s.recordEvent(r.Context(), actor, name, domain.EventGateBlocked, "blocked", "day-2: "+failedRuleSummary(report))
		writeError(w, http.StatusUnprocessableEntity, errorBody{
			Error:   "conformance_gate_failed",
			Message: "day-2 change refused: it does not satisfy the conformance policy",
			Fields:  failedRuleFields(report),
		})
		return
	}
	writeJSON(w, http.StatusOK, report)
}

const eventsLimit = 100

func (s *Server) listServiceEvents(w http.ResponseWriter, r *http.Request) {
	s.writeEvents(w, r, r.PathValue("name"))
}

func (s *Server) listEvents(w http.ResponseWriter, r *http.Request) {
	s.writeEvents(w, r, "")
}

func (s *Server) writeEvents(w http.ResponseWriter, r *http.Request, service string) {
	events, err := s.store.ListEvents(r.Context(), service, eventsLimit)
	if err != nil {
		log.Printf("list events %q: %v", service, err)
		writeError(w, http.StatusInternalServerError, errorBody{Error: "internal_error", Message: "could not list events"})
		return
	}
	if events == nil {
		events = []domain.Event{}
	}
	writeJSON(w, http.StatusOK, events)
}

// ingestEvent lets an external actor report a deploy/infra event the API cannot observe
// by itself. Only allowlisted types are accepted (ADR atlas-api/0017); the endpoint is
// unauthenticated in the MVP.
func (s *Server) ingestEvent(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body struct {
		Type   string `json:"type"`
		Detail string `json:"detail"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, errorBody{Error: "invalid_json", Message: "request body is not valid JSON"})
		return
	}
	if !domain.IngestableEventTypes[body.Type] {
		writeError(w, http.StatusUnprocessableEntity, errorBody{
			Error:   "invalid_event_type",
			Message: "this endpoint only accepts deploy.* and infra.* event types",
		})
		return
	}
	s.record(r, name, body.Type, "ok", body.Detail)
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) record(r *http.Request, service, evType, outcome, detail string) {
	actor := r.Header.Get("X-Atlas-Actor")
	if actor == "" {
		actor = "api"
	}
	s.recordEvent(r.Context(), actor, service, evType, outcome, detail)
}

// recordEvent appends an audit event; a store failure never fails the caller.
func (s *Server) recordEvent(ctx context.Context, actor, service, evType, outcome, detail string) {
	ev := domain.Event{
		Service: service, Type: evType, Outcome: outcome, Actor: actor, Detail: detail,
		At: time.Now().UTC().Format(time.RFC3339),
	}
	if err := s.store.AppendEvent(ctx, ev); err != nil {
		log.Printf("append event %s/%s: %v", service, evType, err)
	}
}

type deprovisionResponse struct {
	Name                string `json:"name"`
	Status              string `json:"status"`
	GitopsTeardownPRURL string `json:"gitopsTeardownPrUrl,omitempty"`
	InfraTeardownPRURL  string `json:"infraTeardownPrUrl,omitempty"`
	RepoArchived        bool   `json:"repoArchived"`
	RepoDeleted         bool   `json:"repoDeleted"`
	PackageDeleted      bool   `json:"packageDeleted"`
	Message             string `json:"message"`
}

type errorBody struct {
	Error   string              `json:"error"`
	Message string              `json:"message"`
	Fields  []domain.FieldError `json:"fields,omitempty"`
}

func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func (s *Server) createService(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateServiceRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, errorBody{Error: "invalid_json", Message: "request body is not valid JSON"})
		return
	}

	svc, fieldErrs := req.Validate()
	if fieldErrs != nil {
		writeError(w, http.StatusUnprocessableEntity, errorBody{
			Error:   "validation_failed",
			Message: "the request has invalid fields",
			Fields:  fieldErrs,
		})
		return
	}

	// Idempotency keyed by the service name (ADR atlas-api/0009): an identical spec is a
	// safe replay, a different one under the same name is a conflict.
	existed := false
	switch existing, err := s.store.Get(r.Context(), svc.Name); {
	case err == nil:
		existed = true
		if !existing.SameSpec(svc) {
			s.record(r, svc.Name, domain.EventConflict, "error", "different spec for an existing name")
			writeError(w, http.StatusConflict, errorBody{
				Error:   "already_exists",
				Message: "a service with this name already exists with a different specification",
			})
			return
		}
		switch existing.Status {
		case domain.StatusProvisioned:
			s.record(r, svc.Name, domain.EventReplayed, "ok", "idempotent replay (service already provisioned)")
			writeJSON(w, http.StatusOK, existing)
			return
		case domain.StatusProvisioning:
			// Accept without starting a second run. With no slot held the process crashed
			// mid-provision, so fall through and resume it.
			if s.isProvisioning(svc.Name) {
				writeJSON(w, http.StatusAccepted, existing)
				return
			}
		}
		// Resume, preserving the original record and any progress.
		svc.CreatedAt = existing.CreatedAt
		svc.RepoURL, svc.InfraPRURL, svc.GitopsPRURL = existing.RepoURL, existing.InfraPRURL, existing.GitopsPRURL
	case errors.Is(err, store.ErrNotFound):
		svc.CreatedAt = time.Now().UTC().Format(time.RFC3339)
		if err := s.store.Create(r.Context(), svc); err != nil {
			if errors.Is(err, store.ErrAlreadyExists) {
				writeError(w, http.StatusConflict, errorBody{Error: "concurrent_request", Message: "the service is being created by another request; retry"})
				return
			}
			log.Printf("create service %q: %v", svc.Name, err)
			writeError(w, http.StatusInternalServerError, errorBody{Error: "internal_error", Message: "could not register the service"})
			return
		}
		s.record(r, svc.Name, domain.EventRegistered, "ok", "")
	default:
		log.Printf("get service %q: %v", svc.Name, err)
		writeError(w, http.StatusInternalServerError, errorBody{Error: "internal_error", Message: "could not read the service"})
		return
	}

	if s.provisioner == nil {
		status := http.StatusCreated
		if existed {
			status = http.StatusOK
		}
		writeJSON(w, status, svc)
		return
	}

	// Async provisioning (ADR atlas-api/0018): return 202 immediately while a goroutine
	// opens the PRs and updates the catalog, observed by polling GET /services. A gate
	// refusal in Provision ends the service in the "blocked" state.
	actor := r.Header.Get("X-Atlas-Actor")
	if actor == "" {
		actor = "api"
	}
	// The slot is shared with DELETE; re-read under it in case a run just finished.
	if !s.startProvision(svc.Name) {
		writeJSON(w, http.StatusAccepted, svc)
		return
	}
	cur, err := s.store.Get(r.Context(), svc.Name)
	switch {
	case errors.Is(err, store.ErrNotFound):
		s.inflight.Delete(svc.Name)
		writeError(w, http.StatusConflict, errorBody{Error: "concurrent_request", Message: "the service was removed by a concurrent request; retry"})
		return
	case err == nil && cur.Status == domain.StatusProvisioned:
		s.inflight.Delete(svc.Name)
		writeJSON(w, http.StatusOK, cur)
		return
	}
	svc.Status = domain.StatusProvisioning
	if err := s.store.Update(r.Context(), svc); err != nil {
		log.Printf("mark provisioning %q: %v", svc.Name, err)
	}
	s.spawn(func() { s.provisionAsync(svc, actor) })
	writeJSON(w, http.StatusAccepted, svc)
}

func (s *Server) provisionAsync(svc domain.Service, actor string) {
	defer s.inflight.Delete(svc.Name)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	t0 := time.Now()
	res, err := s.provisioner.Provision(ctx, svc)

	// Separate ctx, created only now, so the final writes still succeed after a slow or
	// timed-out Provision.
	persist, cancelPersist := context.WithTimeout(context.Background(), s.persistTimeout)
	defer cancelPersist()
	svc.RepoURL = firstNonEmpty(res.RepoURL, svc.RepoURL)
	svc.InfraPRURL = firstNonEmpty(res.InfraPRURL, svc.InfraPRURL)
	svc.GitopsPRURL = firstNonEmpty(res.GitopsPRURL, svc.GitopsPRURL)
	svc.URL = firstNonEmpty(res.URL, svc.URL)
	svc.ProvisionMs = time.Since(t0).Milliseconds()
	if res.Conformance.Max > 0 {
		report := res.Conformance
		svc.Conformance = &report
	}

	if err != nil {
		log.Printf("provision service %q: %v", svc.Name, err)
		switch {
		case errors.Is(err, provisioner.ErrConformanceGate):
			svc.Status = domain.StatusBlocked
			s.recordEvent(persist, actor, svc.Name, domain.EventGateBlocked, "blocked", "failed rules: "+failedRuleSummary(res.Conformance))
		default:
			// A failure before the repo returns the service to "registered", so a re-POST
			// resumes instead of leaving it stuck.
			if svc.RepoURL != "" {
				svc.Status = domain.StatusRepoCreated
			} else {
				svc.Status = domain.StatusRegistered
			}
			s.recordEvent(persist, actor, svc.Name, domain.EventProvisionFailed, "error", "provisioning not completed")
		}
		if uerr := s.store.Update(persist, svc); uerr != nil {
			log.Printf("update service %q after failed provisioning: %v", svc.Name, uerr)
		}
		return
	}

	// Events before the status, so clients that stop polling on "provisioned" see them.
	s.recordEvent(persist, actor, svc.Name, domain.EventConformance, "ok", fmt.Sprintf("score %d%%", res.Conformance.Percent))
	s.recordEvent(persist, actor, svc.Name, domain.EventProvisioned, "ok", "gitops PR: "+res.GitopsPRURL)
	svc.Status = domain.StatusProvisioned
	if uerr := s.store.Update(persist, svc); uerr != nil {
		log.Printf("update service %q after provisioning: %v", svc.Name, uerr)
	}
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (s *Server) listServices(w http.ResponseWriter, r *http.Request) {
	services, err := s.store.List(r.Context())
	if err != nil {
		log.Printf("list services: %v", err)
		writeError(w, http.StatusInternalServerError, errorBody{Error: "internal_error", Message: "could not list services"})
		return
	}
	if services == nil {
		services = []domain.Service{}
	}
	// One Argo CD call for the whole listing; on failure the projected state is still
	// served (ADR atlas-api/0012).
	if s.observer != nil {
		if statuses, err := s.observer.AppStatuses(r.Context()); err != nil {
			log.Printf("observe listing: %v", err)
		} else {
			for i := range services {
				if st, ok := statuses[services[i].Name]; ok {
					services[i].Sync, services[i].Health = st.Sync, st.Health
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, services)
}

func (s *Server) getService(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	svc, err := s.store.Get(r.Context(), name)
	switch {
	case err == nil:
		if s.observer != nil {
			if st, oerr := s.observer.AppStatus(r.Context(), name); oerr != nil {
				log.Printf("observe %q: %v", name, oerr)
			} else {
				svc.Sync, svc.Health = st.Sync, st.Health
			}
		}
		writeJSON(w, http.StatusOK, svc)
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, errorBody{Error: "not_found", Message: "service not found"})
	default:
		log.Printf("get service %q: %v", name, err)
		writeError(w, http.StatusInternalServerError, errorBody{Error: "internal_error", Message: "could not read the service"})
	}
}

func (s *Server) deleteService(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")

	if _, err := s.store.Get(r.Context(), name); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, errorBody{Error: "not_found", Message: "service not found"})
			return
		}
		log.Printf("get service %q: %v", name, err)
		writeError(w, http.StatusInternalServerError, errorBody{Error: "internal_error", Message: "could not read the service"})
		return
	}

	if s.provisioner == nil {
		writeError(w, http.StatusNotImplemented, errorBody{
			Error:   "provisioning_disabled",
			Message: "deprovisioning requires a configured Git provider (set GITHUB_TOKEN)",
		})
		return
	}

	// Tearing down mid-provision would orphan the provision PRs.
	if !s.startProvision(name) {
		writeError(w, http.StatusConflict, errorBody{
			Error:   "provisioning_in_progress",
			Message: "the service is still being provisioned; retry once it finishes",
		})
		return
	}
	defer s.inflight.Delete(name)

	force := r.URL.Query().Get("force") == "true"

	res, err := s.provisioner.Deprovision(r.Context(), name, force)
	if err != nil {
		log.Printf("deprovision service %q (force=%t): %v", name, force, err)
		s.record(r, name, domain.EventDeprovisionFail, "error", "incomplete teardown")
		writeError(w, http.StatusBadGateway, errorBody{
			Error:   "deprovisioning_failed",
			Message: "the teardown Pull Requests could not be fully opened",
		})
		return
	}
	disposal := "repository archived"
	if force {
		disposal = "repository and package deleted (force)"
	}
	s.record(r, name, domain.EventDeprovisioned, "ok", disposal)

	// The catalog is a projection: dropping the row frees the name for a recreate, and
	// the audit trail stays in Git (teardown PRs and the archived repo).
	if err := s.store.Delete(r.Context(), name); err != nil {
		log.Printf("delete service %q from catalog: %v", name, err)
	}

	msg := "teardown Pull Requests opened; merge them to complete the removal"
	if force {
		msg = "teardown Pull Requests opened (force: repository and package deleted); merge them to complete the removal"
	}
	writeJSON(w, http.StatusAccepted, deprovisionResponse{
		Name:                name,
		Status:              domain.StatusDeprovisioning,
		GitopsTeardownPRURL: res.GitopsPRURL,
		InfraTeardownPRURL:  res.InfraPRURL,
		RepoArchived:        res.RepoArchived,
		RepoDeleted:         res.RepoDeleted,
		PackageDeleted:      res.PackageDeleted,
		Message:             msg,
	})
}

func failedRuleFields(report domain.ConformanceReport) []domain.FieldError {
	var fields []domain.FieldError
	for _, r := range report.Results {
		if !r.Pass && !r.Unverified {
			fields = append(fields, domain.FieldError{Field: r.ID, Reason: r.Description})
		}
	}
	return fields
}

func failedRuleSummary(report domain.ConformanceReport) string {
	var ids []string
	for _, r := range report.Results {
		if !r.Pass && !r.Unverified {
			ids = append(ids, r.ID)
		}
	}
	return strings.Join(ids, ", ")
}

func unverifiedRuleSummary(report domain.ConformanceReport) string {
	var ids []string
	for _, r := range report.Results {
		if r.Unverified {
			ids = append(ids, r.ID)
		}
	}
	return strings.Join(ids, ", ")
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		log.Printf("encode response: %v", err)
	}
}

func writeError(w http.ResponseWriter, status int, body errorBody) {
	writeJSON(w, status, body)
}
