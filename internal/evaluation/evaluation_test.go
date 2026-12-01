package evaluation

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/atlas-platform-tcc/atlas-api/internal/domain"
)

func TestParsePRURL(t *testing.T) {
	r, err := ParsePRURL("https://github.com/atlas-platform-tcc/atlas-infra/pull/27")
	if err != nil || r.Owner != "atlas-platform-tcc" || r.Repo != "atlas-infra" || r.Number != 27 {
		t.Fatalf("got %+v, %v", r, err)
	}
	if _, err := ParsePRURL("https://github.com/o/r/issues/1"); err == nil {
		t.Fatal("issue URL must be rejected")
	}
}

func ev(kind, typ, phase, sync, health string) watchEvent {
	var e watchEvent
	e.Type, e.Object.Kind = typ, kind
	e.Object.Status.Phase = phase
	e.Object.Status.Sync.Status, e.Object.Status.Health.Status = sync, health
	return e
}

func TestMilestonesReadyNeedsSyncedAndHealthyTogether(t *testing.T) {
	m := NewMilestones(nil)
	base := time.Unix(1000, 0)
	m.apply(ev("Application", "ADDED", "", "OutOfSync", "Missing"), base)
	m.apply(ev("Application", "MODIFIED", "", "Synced", "Progressing"), base.Add(1*time.Second))
	m.apply(ev("Application", "MODIFIED", "", "OutOfSync", "Healthy"), base.Add(2*time.Second))
	if _, ok := m.Get(AppReady); ok {
		t.Fatal("ready must not be set while Synced and Healthy were never simultaneous")
	}
	m.apply(ev("Application", "MODIFIED", "", "Synced", "Healthy"), base.Add(3*time.Second))
	m.apply(ev("Application", "MODIFIED", "", "Synced", "Healthy"), base.Add(9*time.Second))

	want := map[string]time.Duration{AppCreated: 0, AppSynced: time.Second, AppHealthy: 2 * time.Second, AppReady: 3 * time.Second}
	for k, d := range want {
		got, ok := m.Get(k)
		if !ok || !got.Equal(base.Add(d)) {
			t.Errorf("%s = %v (ok=%v), want first observation at +%v", k, got, ok, d)
		}
	}
}

func TestMilestonesNamespaceLifecycle(t *testing.T) {
	m := NewMilestones(nil)
	base := time.Unix(0, 0)
	m.apply(ev("Namespace", "ADDED", "Active", "", ""), base)
	m.apply(ev("Namespace", "MODIFIED", "Terminating", "", ""), base.Add(time.Second))
	m.apply(ev("Namespace", "DELETED", "Terminating", "", ""), base.Add(2*time.Second))
	for _, k := range []string{NamespaceCreated, NamespaceActive, NamespaceTerminating, NamespaceDeleted} {
		if _, ok := m.Get(k); !ok {
			t.Errorf("missing %s", k)
		}
	}
}

func TestFollowDecodesStreamAndReopens(t *testing.T) {
	lines := []string{
		`{"type":"ADDED","object":{"kind":"Application","metadata":{"name":"x"},"status":{"sync":{"status":"OutOfSync"},"health":{"status":"Missing"}}}}`,
		`{"type":"MODIFIED","object":{"kind":"Application","metadata":{"name":"x"},"status":{"sync":{"status":"Synced"},"health":{"status":"Healthy"}}}}`,
	}
	var opens atomic.Int32
	src := func(ctx context.Context) (io.ReadCloser, error) {
		n := opens.Add(1)
		if int(n) > len(lines) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		// One event per stream: the second only arrives after a re-open (watch expiry).
		return io.NopCloser(strings.NewReader(lines[n-1] + "\n")), nil
	}
	m := NewMilestones(nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go m.Follow(ctx, src, time.Now)
	if err := m.Wait(ctx, AppReady); err != nil {
		t.Fatalf("ready never observed: %v", err)
	}
}

// fakeAPI emulates the async contract: 202 on create, "provisioning" for a few polls.
func fakeAPI(t *testing.T, pollsBeforeDone int, final string) *httptest.Server {
	var mu sync.Mutex
	created, polls := false, 0
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		svc := domain.Service{Name: "eval", Status: domain.StatusProvisioning}
		switch {
		case r.Method == http.MethodPost && !created:
			created = true
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPost:
			svc.Status = final
		case r.Method == http.MethodGet:
			polls++
			if polls > pollsBeforeDone {
				svc.Status = final
				svc.ProvisionMs = 1234
				svc.InfraPRURL = "https://github.com/o/atlas-infra/pull/1"
				svc.GitopsPRURL = "https://github.com/o/atlas-gitops/pull/2"
				svc.Conformance = &domain.ConformanceReport{Percent: 100, Passed: 16}
			}
		}
		_ = json.NewEncoder(w).Encode(svc)
	}))
}

func TestProvisionWaitsForProvisionedAndReplayIsNoop(t *testing.T) {
	srv := fakeAPI(t, 3, domain.StatusProvisioned)
	defer srv.Close()
	h := &Harness{API: &API{Base: srv.URL}, ProvisionPoll: time.Millisecond}
	spec := domain.Service{Name: "eval", Language: "go", Replicas: 2}

	p, err := h.Provision(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if p.HTTPStatus != 202 || p.Status != domain.StatusProvisioned || p.Polls != 4 {
		t.Fatalf("unexpected result %+v", p)
	}
	if p.ServerS == nil || *p.ServerS != 1.234 {
		t.Fatalf("server-side provisionMs not captured: %v", p.ServerS)
	}
	if p.PRsReadyS < p.AckS {
		t.Fatalf("time to provisioned (%v) must include the ack (%v)", p.PRsReadyS, p.AckS)
	}
	if p.InfraPRURL == "" || p.GitopsPRURL == "" {
		t.Fatal("PR URLs missing")
	}

	r, err := h.Replay(context.Background(), spec)
	if err != nil || r.HTTPStatus != 200 {
		t.Fatalf("replay: %+v %v", r, err)
	}
}

func TestProvisionReportsGateBlocked(t *testing.T) {
	srv := fakeAPI(t, 1, domain.StatusBlocked)
	defer srv.Close()
	h := &Harness{API: &API{Base: srv.URL}, ProvisionPoll: time.Millisecond}
	p, err := h.Provision(context.Background(), domain.Service{Name: "eval"})
	if err == nil || p.Status != domain.StatusBlocked {
		t.Fatalf("want blocked error, got %+v %v", p, err)
	}
}

// fakeGitHub merges PRs and, once every PR is merged, releases the cluster events.
type fakeGitHub struct {
	mu       sync.Mutex
	merged   map[int]time.Time
	want     int
	onAll    func()
	mergedAt map[int]time.Time // manual mode: preset merge instants
}

func (f *fakeGitHub) handler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int
	switch {
	case strings.HasSuffix(r.URL.Path, "/merge") && r.Method == http.MethodPut:
		fmt.Sscanf(r.URL.Path[strings.LastIndex(r.URL.Path, "/pulls/")+7:], "%d", &n)
		f.merged[n] = time.Now()
		if len(f.merged) == f.want && f.onAll != nil {
			f.onAll()
		}
		_, _ = w.Write([]byte(`{"merged":true}`))
	case strings.Contains(r.URL.Path, "/pulls/"):
		fmt.Sscanf(r.URL.Path[strings.LastIndex(r.URL.Path, "/pulls/")+7:], "%d", &n)
		pr := PR{State: "open"}
		at, ok := f.merged[n]
		if p, preset := f.mergedAt[n]; preset {
			at, ok = p, true
		}
		if ok {
			pr.State, pr.Merged, pr.MergedAt, pr.MergeCommitSHA = "closed", true, &at, fmt.Sprintf("sha%d", n)
		}
		_ = json.NewEncoder(w).Encode(pr)
	case strings.HasSuffix(r.URL.Path, "/actions/runs"):
		_, _ = w.Write([]byte(`{"workflow_runs":[]}`))
	default:
		http.NotFound(w, r)
	}
}

// pipeSources returns namespace/app sources whose events are written by release().
func pipeSources() (ns, app func(string) Source, release func()) {
	nsR, nsW := io.Pipe()
	appR, appW := io.Pipe()
	var once sync.Once
	release = func() {
		once.Do(func() {
			go func() {
				fmt.Fprintln(nsW, `{"type":"ADDED","object":{"kind":"Namespace","status":{"phase":"Active"}}}`)
				time.Sleep(20 * time.Millisecond)
				fmt.Fprintln(appW, `{"type":"ADDED","object":{"kind":"Application","status":{"sync":{"status":"OutOfSync"},"health":{"status":"Missing"}}}}`)
				time.Sleep(20 * time.Millisecond)
				fmt.Fprintln(appW, `{"type":"MODIFIED","object":{"kind":"Application","status":{"sync":{"status":"Synced"},"health":{"status":"Healthy"}}}}`)
			}()
		})
	}
	single := func(r io.ReadCloser) func(string) Source {
		var used atomic.Bool
		return func(string) Source {
			return func(ctx context.Context) (io.ReadCloser, error) {
				if used.Swap(true) {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return r, nil
			}
		}
	}
	return single(nsR), single(appR), release
}

func TestDeployAutoMeasuresFromTheMerge(t *testing.T) {
	ns, app, release := pipeSources()
	gh := &fakeGitHub{merged: map[int]time.Time{}, want: 2, onAll: release}
	srv := httptest.NewServer(http.HandlerFunc(gh.handler))
	defer srv.Close()

	h := &Harness{
		GH: &GitHub{Base: srv.URL}, AssumeYes: true, Out: io.Discard, In: bufio.NewReader(strings.NewReader("")),
		NamespaceSource: ns, AppSource: app,
		Exists: func(context.Context, string, string) (bool, error) { return false, nil },
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d, err := h.Deploy(ctx, "eval", "https://github.com/o/atlas-infra/pull/1", "https://github.com/o/atlas-gitops/pull/2", MergeAuto)
	if err != nil {
		t.Fatal(err)
	}
	if d.ReadyS == nil || *d.ReadyS <= 0 {
		t.Fatalf("ready must be measured after t0, got %v", d.ReadyS)
	}
	if !(d.Milestones[NamespaceActive] <= d.Milestones[AppCreated] && d.Milestones[AppCreated] <= *d.ReadyS) {
		t.Fatalf("milestones out of order: %v", d.Milestones)
	}
	if len(d.MergedAt) != 2 {
		t.Fatalf("merged_at of both PRs must be recorded: %v", d.MergedAt)
	}
}

func TestDeployManualUsesLatestGitHubMergedAt(t *testing.T) {
	ns, app, release := pipeSources()
	t1 := time.Now().Add(-3 * time.Second).Truncate(time.Second)
	t2 := t1.Add(time.Second)
	gh := &fakeGitHub{merged: map[int]time.Time{}, mergedAt: map[int]time.Time{1: t1, 2: t2}}
	srv := httptest.NewServer(http.HandlerFunc(gh.handler))
	defer srv.Close()
	release()

	h := &Harness{
		GH: &GitHub{Base: srv.URL}, MergePoll: time.Millisecond, Out: io.Discard,
		NamespaceSource: ns, AppSource: app,
		Exists: func(context.Context, string, string) (bool, error) { return false, nil },
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d, err := h.Deploy(ctx, "eval", "https://github.com/o/atlas-infra/pull/1", "https://github.com/o/atlas-gitops/pull/2", MergeManual)
	if err != nil {
		t.Fatal(err)
	}
	if !d.T0.Equal(t2) {
		t.Fatalf("t0 = %v, want the last merged_at %v", d.T0, t2)
	}
	if d.DetectLagS == nil || *d.DetectLagS < 0 {
		t.Fatalf("detection lag must be recorded: %v", d.DetectLagS)
	}
}

func TestDeployRefusesDirtyCluster(t *testing.T) {
	h := &Harness{Exists: func(_ context.Context, kind, _ string) (bool, error) { return kind == "namespace", nil }}
	if _, err := h.Deploy(context.Background(), "eval", "", "", MergeAuto); err == nil {
		t.Fatal("a pre-existing namespace must abort the measurement")
	}
}

func TestSummarizeAndMetrics(t *testing.T) {
	ready := 30.0
	rec := &Record{RunID: "r1", Service: "eval",
		Provision: &ProvisionResult{Status: domain.StatusProvisioned, AckS: 0.01, PRsReadyS: 12.5},
		Replay:    &ReplayResult{HTTPStatus: 200, S: 0.02},
		Deploy:    &DeployResult{ReadyS: &ready, Milestones: map[string]float64{AppCreated: 20, AppReady: 30}},
	}
	names := map[string]bool{}
	for _, m := range rec.Metrics() {
		names[m.Name] = true
	}
	for _, want := range []string{"provision.ack_s", "provision.prs_ready_s", "replay_s", "deploy.merge_to_ready_s", "deploy.merge_to_app_created_s"} {
		if !names[want] {
			t.Errorf("metric %s missing from %v", want, names)
		}
	}

	csv := csvHeader + "\n" +
		"a,s1,deploy.merge_to_ready_s,30.000,x\n" +
		"b,s2,deploy.merge_to_ready_s,40.000,x\n" +
		"c,s3,deploy.merge_to_ready_s,20.000,x\n" +
		"a,s1,provision.prs_ready_s,10.000,x\n"
	stats, err := Summarize(strings.NewReader(csv), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(stats) != 2 || stats[0].Metric != "provision.prs_ready_s" {
		t.Fatalf("unexpected order/size: %+v", stats)
	}
	d := stats[1]
	if d.N != 3 || d.Mean != 30 || d.Median != 30 || d.Min != 20 || d.Max != 40 || d.StdDev != 10 {
		t.Fatalf("wrong stats %+v", d)
	}
	var b strings.Builder
	FormatStats(&b, stats, true, true)
	if !strings.Contains(b.String(), "30,00") {
		t.Fatalf("decimal comma not applied:\n%s", b.String())
	}
}

func TestSummarizeSeparatesArgoConfigs(t *testing.T) {
	csv := csvHeader + "\n" +
		"a,s1,provision.prs_ready_s,10.000,x\n" + // old 5-column row
		"a,s1,deploy.merge_to_ready_s,90.000,x\n" +
		"b,s2,provision.prs_ready_s,20.000,x,10s/0s\n" +
		"b,s2,deploy.merge_to_ready_s,30.000,x,10s/0s\n"

	_, err := Summarize(strings.NewReader(csv), "")
	var mixed *MixedConfigError
	if !errors.As(err, &mixed) || mixed.Counts[UnknownConfig] != 1 || mixed.Counts["10s/0s"] != 1 {
		t.Fatalf("want MixedConfigError, got %v", err)
	}

	stats, err := Summarize(strings.NewReader(csv), "10s/0s")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Stat{}
	for _, s := range stats {
		got[s.Metric] = s
	}
	if p := got["provision.prs_ready_s"]; p.N != 2 { // provision does not depend on Argo CD
		t.Errorf("provision N = %d, want 2", p.N)
	}
	if d := got["deploy.merge_to_ready_s"]; d.N != 1 || d.Mean != 30 {
		t.Errorf("deploy = %+v, want only the 10s/0s row", d)
	}
}
