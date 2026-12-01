package evaluation

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/atlas-platform-tcc/atlas-api/internal/domain"
)

// Merge modes for the human gate.
const (
	// MergeAuto: the operator confirms in the terminal and the harness merges both PRs.
	// t0 is the local instant the second merge call returns — no operator lag.
	MergeAuto = "auto"
	// MergeManual: the operator merges in GitHub; the harness detects it and uses GitHub's
	// merged_at of the last merge as t0 (1 s resolution, GitHub clock).
	MergeManual = "manual"
)

// Harness drives one service through the Golden Path and timestamps every milestone.
type Harness struct {
	API *API
	GH  *GitHub

	ProvisionPoll time.Duration // GET /services/{name} cadence while provisioning
	MergePoll     time.Duration // PR cadence in manual merge mode
	AssumeYes     bool          // skip the confirmation prompt in auto mode

	Out io.Writer
	In  *bufio.Reader

	// Cluster access; defaults run kubectl (see NewHarness), tests inject fakes.
	NamespaceSource func(name string) Source
	AppSource       func(name string) Source
	Exists          func(ctx context.Context, kind, name string) (bool, error)

	Now func() time.Time
}

// NewHarness wires the cluster access through kubectl.
func NewHarness(api *API, gh *GitHub, kubectl, argoNS string, in io.Reader, out io.Writer) *Harness {
	return &Harness{
		API: api, GH: gh,
		ProvisionPoll: 100 * time.Millisecond,
		MergePoll:     time.Second,
		Out:           out,
		In:            bufio.NewReader(in),
		NamespaceSource: func(name string) Source {
			return KubectlSource(kubectl, "get", "namespaces", "--field-selector", "metadata.name="+name)
		},
		AppSource: func(name string) Source {
			return KubectlSource(kubectl, "-n", argoNS, "get", "applications.argoproj.io", "--field-selector", "metadata.name="+name)
		},
		Exists: func(ctx context.Context, kind, name string) (bool, error) {
			args := []string{"get", "namespace", name}
			if kind == "application" {
				args = []string{"-n", argoNS, "get", "applications.argoproj.io", name}
			}
			out, err := exec.CommandContext(ctx, kubectl, append(args, "-o", "name")...).CombinedOutput()
			if err == nil {
				return true, nil
			}
			var ee *exec.ExitError
			if errors.As(err, &ee) && strings.Contains(string(out), "NotFound") {
				return false, nil
			}
			return false, fmt.Errorf("kubectl %v: %v: %s", args, err, out)
		},
		Now: time.Now,
	}
}

func (h *Harness) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func (h *Harness) logf(format string, a ...any) {
	if h.Out != nil {
		fmt.Fprintf(h.Out, format+"\n", a...)
	}
}

func secs(d time.Duration) float64 { return d.Seconds() }

func ptr(v float64) *float64 { return &v }

// ---------------------------------------------------------------------------------------
// Provision

// ProvisionResult: the async contract (ADR atlas-api/0018) answers 202 at once; the
// platform work ends when the catalog reaches "provisioned".
type ProvisionResult struct {
	HTTPStatus  int                       `json:"httpStatus"`
	AckS        float64                   `json:"ackS"`              // POST sent → 202 received
	PRsReadyS   float64                   `json:"prsReadyS"`         // POST sent → status "provisioned" observed (client clock)
	ServerS     *float64                  `json:"serverS,omitempty"` // provisionMs measured inside the API (no polling error)
	Polls       int                       `json:"polls"`
	Status      string                    `json:"status"`
	RepoURL     string                    `json:"repoUrl,omitempty"`
	InfraPRURL  string                    `json:"infraPrUrl,omitempty"`
	GitopsPRURL string                    `json:"gitopsPrUrl,omitempty"`
	Conformance *domain.ConformanceReport `json:"conformance,omitempty"`
}

// Provision posts the intent and polls until the service leaves "provisioning".
func (h *Harness) Provision(ctx context.Context, spec domain.Service) (*ProvisionResult, error) {
	t0 := h.now()
	code, svc, err := h.API.Create(ctx, spec)
	tAck := h.now()
	res := &ProvisionResult{HTTPStatus: code, AckS: secs(tAck.Sub(t0)), Status: svc.Status}
	if err != nil {
		return res, err
	}
	switch code {
	case 202:
	case 200:
		return res, fmt.Errorf("service %q already exists in the catalog (HTTP 200 replay) — use a new name", spec.Name)
	default:
		return res, fmt.Errorf("unexpected HTTP %d from POST /services (expected 202)", code)
	}
	h.logf("  POST /services → %d in %.3fs (async accept); waiting for \"provisioned\"…", code, res.AckS)

	tick := time.NewTicker(h.ProvisionPoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return res, fmt.Errorf("provision timeout (last status %q): %w", res.Status, ctx.Err())
		case <-tick.C:
		}
		_, svc, err = h.API.Get(ctx, spec.Name)
		res.Polls++
		if err != nil {
			continue // transient; the deadline bounds it
		}
		res.Status = svc.Status
		if svc.Status == domain.StatusProvisioning {
			continue
		}
		res.PRsReadyS = secs(h.now().Sub(t0))
		res.RepoURL, res.InfraPRURL, res.GitopsPRURL = svc.RepoURL, svc.InfraPRURL, svc.GitopsPRURL
		res.Conformance = svc.Conformance
		if svc.ProvisionMs > 0 {
			res.ServerS = ptr(float64(svc.ProvisionMs) / 1000)
		}
		if svc.Status != domain.StatusProvisioned {
			return res, fmt.Errorf("provisioning ended in status %q (see GET /services/%s/events)", svc.Status, spec.Name)
		}
		return res, nil
	}
}

// ReplayResult: re-posting the identical spec must be a 200 no-op (idempotency).
type ReplayResult struct {
	HTTPStatus int     `json:"httpStatus"`
	S          float64 `json:"s"`
}

func (h *Harness) Replay(ctx context.Context, spec domain.Service) (*ReplayResult, error) {
	t0 := h.now()
	code, _, err := h.API.Create(ctx, spec)
	res := &ReplayResult{HTTPStatus: code, S: secs(h.now().Sub(t0))}
	if err == nil && code != 200 {
		err = fmt.Errorf("replay returned HTTP %d (expected 200 no-op)", code)
	}
	return res, err
}

// ---------------------------------------------------------------------------------------
// Merge (the human gate)

type mergeOutcome struct {
	T0         time.Time
	T0Source   string
	MergedAt   map[string]*time.Time // by PR URL, GitHub clock
	DetectLagS *float64
	MergeSHA   map[string]string
}

// merge applies the gate on the PRs in order and returns t0 according to the mode.
func (h *Harness) merge(ctx context.Context, mode string, prURLs []string) (*mergeOutcome, error) {
	refs := make([]PRRef, len(prURLs))
	for i, u := range prURLs {
		r, err := ParsePRURL(u)
		if err != nil {
			return nil, err
		}
		refs[i] = r
	}
	out := &mergeOutcome{MergedAt: map[string]*time.Time{}, MergeSHA: map[string]string{}}

	switch mode {
	case MergeAuto:
		h.logf("  Human gate — review the PRs:")
		for _, u := range prURLs {
			h.logf("    %s", u)
		}
		if !h.AssumeYes {
			fmt.Fprint(h.Out, "  Press Enter to approve and merge (Ctrl-C aborts): ")
			if _, err := h.In.ReadString('\n'); err != nil {
				return nil, fmt.Errorf("confirmation: %w", err)
			}
		}
		for _, r := range refs {
			if err := h.mergeOne(ctx, r); err != nil {
				return nil, err
			}
			h.logf("  merged: %s", r)
		}
		out.T0 = h.now()
		out.T0Source = "local monotonic clock: instant the last merge call returned"
	case MergeManual:
		h.logf("  Merge on GitHub (any order):")
		for _, u := range prURLs {
			h.logf("    %s", u)
		}
		tick := time.NewTicker(h.MergePoll)
		defer tick.Stop()
		for {
			done := true
			for i, r := range refs {
				if out.MergedAt[prURLs[i]] != nil {
					continue
				}
				pr, err := h.GH.GetPR(ctx, r)
				if err == nil && pr.State == "closed" && !pr.Merged {
					return nil, fmt.Errorf("%s was closed without merge", r)
				}
				if err != nil || !pr.Merged || pr.MergedAt == nil {
					done = false
					continue
				}
				out.MergedAt[prURLs[i]] = pr.MergedAt
				h.logf("  merge detected: %s (merged_at %s)", r, pr.MergedAt.Format(time.RFC3339))
			}
			if done {
				break
			}
			select {
			case <-ctx.Done():
				return nil, fmt.Errorf("waiting for merges: %w", ctx.Err())
			case <-tick.C:
			}
		}
		detected := h.now()
		for _, t := range out.MergedAt {
			if t.After(out.T0) {
				out.T0 = *t
			}
		}
		out.DetectLagS = ptr(secs(detected.Sub(out.T0)))
		out.T0Source = "github merged_at of the last merge (1 s resolution, GitHub clock)"
	default:
		return nil, fmt.Errorf("unknown merge mode %q (auto|manual)", mode)
	}

	// merged_at and merge commit SHA from GitHub for both modes (audit + run lookup).
	for i, r := range refs {
		if pr, err := h.GH.GetPR(ctx, r); err == nil {
			if pr.MergedAt != nil {
				out.MergedAt[prURLs[i]] = pr.MergedAt
			}
			out.MergeSHA[prURLs[i]] = pr.MergeCommitSHA
		}
	}
	return out, nil
}

func (h *Harness) mergeOne(ctx context.Context, r PRRef) error {
	for {
		if pr, err := h.GH.GetPR(ctx, r); err == nil && pr.Merged {
			return nil
		}
		err := h.GH.MergePR(ctx, r)
		var nm ErrNotMergeable
		if !errors.As(err, &nm) {
			if err != nil {
				return fmt.Errorf("merge %s: %w", r, err)
			}
			return nil
		}
		h.logf("  %s not mergeable yet (pending checks?) — retrying in 2s", r)
		select {
		case <-ctx.Done():
			return fmt.Errorf("merge %s: %w", r, ctx.Err())
		case <-time.After(2 * time.Second):
		}
	}
}

// ---------------------------------------------------------------------------------------
// Deploy (merge → Synced+Healthy)

// RunInfo is a GitHub Actions run located for the phase breakdown (GitHub clock, 1 s).
type RunInfo struct {
	Workflow    string   `json:"workflow"`
	URL         string   `json:"url"`
	Status      string   `json:"status"`
	Conclusion  string   `json:"conclusion"`
	QueuedS     float64  `json:"queuedS"`                 // created_at → run_started_at (waiting for a runner)
	DurationS   *float64 `json:"durationS,omitempty"`     // run_started_at → updated_at, when completed
	CompletedAt *float64 `json:"completedRelS,omitempty"` // updated_at − t0; negative = before the merge
}

type DeployResult struct {
	MergeMode  string                `json:"mergeMode"`
	T0         time.Time             `json:"t0"`
	T0Source   string                `json:"t0Source"`
	MergedAt   map[string]*time.Time `json:"mergedAt"`
	DetectLagS *float64              `json:"detectLagS,omitempty"`
	Milestones map[string]float64    `json:"milestones"` // seconds after t0 (kubectl watch, event-driven)
	ReadyS     *float64              `json:"readyS,omitempty"`
	Runs       map[string]*RunInfo   `json:"githubRuns,omitempty"`
}

// Deploy applies the gate on the provisioning PRs and waits for Synced+Healthy.
func (h *Harness) Deploy(ctx context.Context, name, infraPR, gitopsPR, mode string) (*DeployResult, error) {
	for _, kind := range []string{"namespace", "application"} {
		ok, err := h.Exists(ctx, kind, name)
		if err != nil {
			return nil, err
		}
		if ok {
			return nil, fmt.Errorf("%s %q already exists in the cluster — the measurement needs a clean start", kind, name)
		}
	}

	ms, stop := h.watch(ctx, name)
	defer stop()

	mo, err := h.merge(ctx, mode, []string{infraPR, gitopsPR})
	if err != nil {
		return nil, err
	}
	res := &DeployResult{MergeMode: mode, T0: mo.T0, T0Source: mo.T0Source, MergedAt: mo.MergedAt, DetectLagS: mo.DetectLagS}
	h.logf("  waiting for Synced+Healthy (kubectl watch, event-driven)…")

	werr := ms.Wait(ctx, AppReady)
	res.Milestones = relative(ms.All(), mo.T0)
	if v, ok := res.Milestones[AppReady]; ok {
		res.ReadyS = ptr(v)
	}
	res.Runs = h.deployRuns(ctx, name, infraPR, mo)
	if werr != nil {
		return res, fmt.Errorf("waiting for Synced+Healthy: %w", werr)
	}
	return res, nil
}

// deployRuns locates the Terraform apply (push of the infra merge commit) and the
// service's first CI build (the image the base deploy pins). Best-effort.
func (h *Harness) deployRuns(ctx context.Context, name, infraPR string, mo *mergeOutcome) map[string]*RunInfo {
	runs := map[string]*RunInfo{}
	if r, err := ParsePRURL(infraPR); err == nil && mo.MergeSHA[infraPR] != "" {
		if list, err := h.GH.Runs(ctx, r.Owner, r.Repo, url.Values{"head_sha": {mo.MergeSHA[infraPR]}, "event": {"push"}}); err == nil && len(list) > 0 {
			runs["infra.terraform_apply"] = runInfo(list[0], mo.T0)
		}
		if list, err := h.GH.Runs(ctx, r.Owner, name, url.Values{"event": {"push"}, "branch": {"main"}}); err == nil && len(list) > 0 {
			sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt.Before(list[j].CreatedAt) })
			for _, run := range list {
				if run.Name == "ci" {
					runs["service.initial_ci"] = runInfo(run, mo.T0)
					break
				}
			}
		}
	}
	return runs
}

func runInfo(r WorkflowRun, t0 time.Time) *RunInfo {
	ri := &RunInfo{Workflow: r.Name, URL: r.HTMLURL, Status: r.Status, Conclusion: r.Conclusion}
	if !r.RunStartedAt.IsZero() {
		ri.QueuedS = r.RunStartedAt.Sub(r.CreatedAt).Seconds()
	}
	if r.Status == "completed" {
		ri.DurationS = ptr(r.UpdatedAt.Sub(r.RunStartedAt).Seconds())
		ri.CompletedAt = ptr(r.UpdatedAt.Sub(t0).Seconds())
	}
	return ri
}

func relative(all map[string]time.Time, t0 time.Time) map[string]float64 {
	out := make(map[string]float64, len(all))
	for k, t := range all {
		out[k] = t.Sub(t0).Seconds()
	}
	return out
}

// watch follows the service's namespace and Application until stop is called.
func (h *Harness) watch(ctx context.Context, name string) (*Milestones, func()) {
	start := h.now()
	ms := NewMilestones(func(key string, at time.Time) {
		h.logf("    [+%7.2fs since watch start] %s", at.Sub(start).Seconds(), key)
	})
	wctx, cancel := context.WithCancel(ctx)
	go ms.Follow(wctx, h.NamespaceSource(name), h.now)
	go ms.Follow(wctx, h.AppSource(name), h.now)
	return ms, cancel
}

// ---------------------------------------------------------------------------------------
// Teardown (back to the zero-service baseline)

type TeardownResult struct {
	HTTPStatus                                int     `json:"httpStatus"`
	APIS                                      float64 `json:"apiS"` // DELETE round-trip (opens teardown PRs, deletes package/repo)
	Force                                     bool    `json:"force"`
	RepoDeleted, RepoArchived, PackageDeleted bool
	MergeMode                                 string                `json:"mergeMode"`
	T0                                        time.Time             `json:"t0"`
	T0Source                                  string                `json:"t0Source"`
	MergedAt                                  map[string]*time.Time `json:"mergedAt"`
	Milestones                                map[string]float64    `json:"milestones"`
	GoneS                                     *float64              `json:"goneS,omitempty"` // merge → Application and namespace gone
}

// Teardown deprovisions through the API, applies the gate on the teardown PRs and waits
// until the cluster no longer has the Application nor the namespace.
func (h *Harness) Teardown(ctx context.Context, name string, force bool, mode string) (*TeardownResult, error) {
	var waitFor []string
	for kind, key := range map[string]string{"namespace": NamespaceDeleted, "application": AppDeleted} {
		ok, err := h.Exists(ctx, kind, name)
		if err != nil {
			return nil, err
		}
		if ok {
			waitFor = append(waitFor, key)
		}
	}
	ms, stop := h.watch(ctx, name)
	defer stop()

	t0 := h.now()
	code, del, err := h.API.Delete(ctx, name, force)
	res := &TeardownResult{HTTPStatus: code, APIS: secs(h.now().Sub(t0)), Force: force, MergeMode: mode,
		RepoDeleted: del.RepoDeleted, RepoArchived: del.RepoArchived, PackageDeleted: del.PackageDeleted}
	if err != nil {
		return res, err
	}
	h.logf("  DELETE /services/%s → %d in %.3fs (force=%t)", name, code, res.APIS, force)

	// Empty URL: nothing was merged in that repo, so there is no teardown PR.
	var prs []string
	for _, u := range []string{del.GitopsTeardownPRURL, del.InfraTeardownPRURL} {
		if u != "" {
			prs = append(prs, u)
		}
	}
	if len(prs) == 0 {
		h.logf("  no teardown PR opened (the service was never merged)")
		res.Milestones = map[string]float64{}
		return res, nil
	}
	mo, err := h.merge(ctx, mode, prs)
	if err != nil {
		return res, err
	}
	res.T0, res.T0Source, res.MergedAt = mo.T0, mo.T0Source, mo.MergedAt
	if len(waitFor) == 0 {
		// No GoneS: a 0 would skew the teardown mean.
		h.logf("  nothing to remove from the cluster (never deployed)")
		res.Milestones = map[string]float64{}
		return res, nil
	}
	h.logf("  waiting for removal of %v…", waitFor)
	werr := ms.Wait(ctx, waitFor...)
	res.Milestones = relative(ms.All(), mo.T0)
	if werr != nil {
		return res, fmt.Errorf("waiting for removal: %w", werr)
	}
	last := 0.0
	for _, k := range waitFor {
		if v := res.Milestones[k]; v > last {
			last = v
		}
	}
	res.GoneS = ptr(last)
	return res, nil
}
