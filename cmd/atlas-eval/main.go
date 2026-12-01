// Command atlas-eval is the measurement harness for the Atlas Golden Path (TCC, Fase 07).
//
// It replaces the old measure.sh for the async API (ADR atlas-api/0018): provisioning is
// timed until the catalog reaches "provisioned" (not until the 202), the deploy is timed
// from the merge itself (not from when the operator runs a command) and the cluster is
// observed through kubectl watch events (no 3 s polling interval).
//
//	atlas-eval run       --name eval02 [--db] [--merge auto|manual] [--teardown]
//	atlas-eval provision --name eval02 [--db]
//	atlas-eval deploy    --name eval02 [--merge auto|manual]
//	atlas-eval teardown  --name eval02 [--merge auto|manual] [--archive]
//	atlas-eval summary   [--markdown] [--comma]
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"github.com/atlas-platform-tcc/atlas-api/internal/config"
	"github.com/atlas-platform-tcc/atlas-api/internal/domain"
	"github.com/atlas-platform-tcc/atlas-api/internal/evaluation"
)

const usage = `atlas-eval — measurement harness for the Atlas Golden Path

Usage:
  atlas-eval run       --name <svc> [--db] [--replicas N] [--merge auto|manual] [--yes] [--teardown] [--archive]
      full cycle: provision → replay → merge → Synced+Healthy (→ teardown)
  atlas-eval provision --name <svc> [--db] [--replicas N]
      provisioning only (POST → "provisioned") plus the idempotent replay
  atlas-eval deploy    --name <svc> [--merge auto|manual] [--yes]
      merge the PRs of an already provisioned service → Synced+Healthy
  atlas-eval teardown  --name <svc> [--merge auto|manual] [--yes] [--archive]
      DELETE (force by default) → merge the teardown PRs → Application and namespace gone
  atlas-eval summary   [--markdown] [--comma] [--argocd-config 10s/0s]
      per-metric statistics from <out>/results.csv (n, mean, median, min, max, std dev).
      Deploy/teardown rows are aggregated within one Argo CD polling setting only
      (recorded per run as interval/jitter; "unknown" for rows from before it was recorded).

Common flags: --api (ATLAS_API_URL | http://localhost:8081), --out (eval-results),
  --kubectl (kubectl), --argocd-namespace (argocd), --timeout (15m per phase)
GITHUB_TOKEN is read from the environment or .env (same as atlas-api).
`

type opts struct {
	name, api, out, kubectl, argoNS, merge string
	argoConfig                             string
	db, yes, teardown, archive             bool
	markdown, comma                        bool
	replicas                               int
	timeout, poll                          time.Duration
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	_ = config.LoadDotenv(getenv("ATLAS_ENV_FILE", ".env"))

	cmd := os.Args[1]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	var o opts
	fs.StringVar(&o.name, "name", "", "service name (a new one per run)")
	fs.StringVar(&o.api, "api", getenv("ATLAS_API_URL", "http://localhost:8081"), "atlas-api URL")
	fs.StringVar(&o.out, "out", "eval-results", "results directory (one JSON per run + results.csv)")
	fs.StringVar(&o.kubectl, "kubectl", "kubectl", "kubectl binary")
	fs.StringVar(&o.argoNS, "argocd-namespace", "argocd", "Argo CD namespace")
	fs.StringVar(&o.merge, "merge", evaluation.MergeAuto, "human gate: auto (confirm in the terminal, the harness merges) | manual (merge on GitHub)")
	fs.BoolVar(&o.db, "db", false, "request PostgreSQL (database.enabled)")
	fs.IntVar(&o.replicas, "replicas", 2, "service replicas")
	fs.BoolVar(&o.yes, "yes", false, "skip the confirmation before merging (auto mode)")
	fs.BoolVar(&o.teardown, "teardown", false, "run: tear the service down at the end (back to the zero-service baseline)")
	fs.BoolVar(&o.archive, "archive", false, "teardown: archive the repository instead of deleting it")
	fs.BoolVar(&o.markdown, "markdown", false, "summary: Markdown table")
	fs.BoolVar(&o.comma, "comma", false, "summary: pt-BR output (decimal comma, Portuguese header)")
	fs.StringVar(&o.argoConfig, "argocd-config", "", "summary: Argo CD polling setting to aggregate deploy/teardown metrics for (e.g. 10s/0s)")
	fs.DurationVar(&o.timeout, "timeout", 15*time.Minute, "maximum time per phase")
	fs.DurationVar(&o.poll, "poll", 100*time.Millisecond, "catalog polling interval while provisioning")
	_ = fs.Parse(os.Args[2:])

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	var err error
	switch cmd {
	case "summary":
		err = summary(o)
	case "run", "provision", "deploy", "teardown":
		if o.name == "" {
			fmt.Fprintln(os.Stderr, "--name is required")
			os.Exit(2)
		}
		err = measure(ctx, cmd, o)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "erro:", err)
		os.Exit(1)
	}
}

func measure(ctx context.Context, cmd string, o opts) error {
	token := os.Getenv("GITHUB_TOKEN")
	// Every phase with a merge talks to GitHub: auto mode merges, manual mode polls the PRs
	// every second (the 60 req/h anonymous limit would run out in a minute).
	if token == "" && cmd != "provision" {
		return errors.New("GITHUB_TOKEN is not set (needed to merge and follow the PRs)")
	}
	h := evaluation.NewHarness(&evaluation.API{Base: o.api}, &evaluation.GitHub{Token: token},
		o.kubectl, o.argoNS, os.Stdin, os.Stdout)
	h.ProvisionPoll = o.poll
	h.AssumeYes = o.yes

	rec := &evaluation.Record{
		RunID:     time.Now().UTC().Format("20060102T150405Z") + "-" + cmd + "-" + o.name,
		Service:   o.name,
		StartedAt: time.Now().UTC(),
		Harness: evaluation.HarnessInfo{
			Version: gitVersion(), APIURL: o.api,
			ProvisionPollMs: o.poll.Milliseconds(), MergePollMs: h.MergePoll.Milliseconds(),
			Clock:         "Go monotonic clock (time.Now/Sub); cluster milestones from kubectl watch events",
			ArgoReconcile: argoReconcile(ctx, o.kubectl, o.argoNS),
		},
	}
	spec := domain.Service{Name: o.name, Language: domain.SupportedLanguage, Replicas: o.replicas}
	if o.db {
		spec.Database = domain.Database{Enabled: true, Type: domain.SupportedDatabase}
	}

	err := runPhases(ctx, cmd, o, h, rec, spec)
	if err != nil {
		rec.Error = err.Error()
	}
	now := time.Now().UTC()
	rec.FinishedAt = &now
	jsonPath, serr := rec.Save(o.out)
	csvPath, cerr := rec.AppendCSV(o.out)
	fmt.Println()
	fmt.Println("== Result", rec.RunID)
	for _, m := range rec.Metrics() {
		fmt.Printf("  %-38s %9.3f s\n", m.Name, m.Value)
	}
	if serr == nil {
		fmt.Println("  record: ", jsonPath)
	}
	if cerr == nil {
		fmt.Println("  metrics:", csvPath)
	}
	return errors.Join(err, serr, cerr)
}

func runPhases(ctx context.Context, cmd string, o opts, h *evaluation.Harness, rec *evaluation.Record, spec domain.Service) error {
	phase := func(title string) (context.Context, context.CancelFunc) {
		fmt.Println("==", title)
		return context.WithTimeout(ctx, o.timeout)
	}
	save := func() { _, _ = rec.Save(o.out) }

	var infraPR, gitopsPR string
	if cmd == "run" || cmd == "provision" {
		rec.Spec = &spec
		pctx, cancel := phase("Provision (POST /services → \"provisioned\")")
		p, err := h.Provision(pctx, spec)
		cancel()
		rec.Provision = p
		save()
		if err != nil {
			return err
		}
		fmt.Printf("  provisioned: %.3fs (client) · %s (server) · conformance %s\n",
			p.PRsReadyS, fmtPtr(p.ServerS), conformance(p.Conformance))
		fmt.Printf("  PRs: %s\n       %s\n", p.InfraPRURL, p.GitopsPRURL)
		infraPR, gitopsPR = p.InfraPRURL, p.GitopsPRURL

		rctx, cancel := phase("Idempotent replay (same POST)")
		r, err := h.Replay(rctx, spec)
		cancel()
		rec.Replay = r
		save()
		if err != nil {
			return err
		}
		fmt.Printf("  HTTP %d in %.3fs\n", r.HTTPStatus, r.S)
		if cmd == "provision" {
			return nil
		}
	}

	if cmd == "run" || cmd == "deploy" {
		if infraPR == "" {
			_, svc, err := h.API.Get(ctx, o.name)
			if err != nil {
				return err
			}
			if svc.Status != domain.StatusProvisioned {
				return fmt.Errorf("service %q is %q (expected provisioned)", o.name, svc.Status)
			}
			infraPR, gitopsPR = svc.InfraPRURL, svc.GitopsPRURL
		}
		dctx, cancel := phase("Deploy (merge the PRs → Synced+Healthy)")
		d, err := h.Deploy(dctx, o.name, infraPR, gitopsPR, o.merge)
		cancel()
		rec.Deploy = d
		save()
		if err != nil {
			return err
		}
		fmt.Printf("  merge → Synced+Healthy: %.3fs (t0: %s)\n", *d.ReadyS, d.T0Source)
		if cmd == "deploy" {
			return nil
		}
	}

	if cmd == "teardown" || o.teardown {
		tctx, cancel := phase("Teardown (DELETE → merge → Application and namespace gone)")
		t, err := h.Teardown(tctx, o.name, !o.archive, o.merge)
		cancel()
		rec.Teardown = t
		save()
		if err != nil {
			return err
		}
		fmt.Printf("  merge → gone: %.3fs\n", *t.GoneS)
	}
	return nil
}

func summary(o opts) error {
	path := filepath.Join(o.out, "results.csv")
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Printf("(no runs recorded yet in %s)\n", path)
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	stats, err := evaluation.Summarize(f, o.argoConfig)
	if err != nil {
		return err
	}
	if len(stats) == 0 {
		fmt.Println("(no metrics recorded yet)")
		return nil
	}
	evaluation.FormatStats(os.Stdout, stats, o.markdown, o.comma)
	return nil
}

func conformance(c *domain.ConformanceReport) string {
	if c == nil {
		return "—"
	}
	return fmt.Sprintf("%d%% (%d passed, %d failed)", c.Percent, c.Passed, c.Failed)
}

func fmtPtr(v *float64) string {
	if v == nil {
		return "—"
	}
	return fmt.Sprintf("%.3fs", *v)
}

// gitVersion identifies the atlas-api revision of the harness: the VCS stamp of a
// `go build` binary, else the git checkout it runs from (`go run` is not stamped).
func gitVersion() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		rev, dirty := "", false
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				dirty = s.Value == "true"
			}
		}
		if len(rev) >= 7 {
			if dirty {
				return rev[:7] + "-dirty"
			}
			return rev[:7]
		}
	}
	out, err := exec.Command("git", "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return "unknown"
	}
	v := strings.TrimSpace(string(out))
	if st, err := exec.Command("git", "status", "--porcelain").Output(); err == nil && len(st) > 0 {
		v += "-dirty"
	}
	return v
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// argoReconcile returns argocd-cm's "interval/jitter" (unset keys: defaults 120s/60s).
func argoReconcile(ctx context.Context, kubectl, ns string) string {
	out, err := exec.CommandContext(ctx, kubectl, "-n", ns, "get", "configmap", "argocd-cm", "-o",
		`jsonpath={.data.timeout\.reconciliation}|{.data.timeout\.reconciliation\.jitter}`).Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not read argocd-cm (%v); recording the Argo CD setting as %q\n", err, evaluation.UnknownConfig)
		return evaluation.UnknownConfig
	}
	interval, jitter, _ := strings.Cut(strings.TrimSpace(string(out)), "|")
	if interval == "" {
		interval = "120s"
	}
	if jitter == "" {
		jitter = "60s"
	}
	return interval + "/" + jitter
}
