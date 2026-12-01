package evaluation

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/atlas-platform-tcc/atlas-api/internal/domain"
)

// Record is everything measured in one run; written as <out>/<runId>.json.
type Record struct {
	RunID      string           `json:"runId"`
	Service    string           `json:"service"`
	Spec       *domain.Service  `json:"spec,omitempty"`
	Harness    HarnessInfo      `json:"harness"`
	StartedAt  time.Time        `json:"startedAt"`
	FinishedAt *time.Time       `json:"finishedAt,omitempty"`
	Provision  *ProvisionResult `json:"provision,omitempty"`
	Replay     *ReplayResult    `json:"replay,omitempty"`
	Deploy     *DeployResult    `json:"deploy,omitempty"`
	Teardown   *TeardownResult  `json:"teardown,omitempty"`
	Error      string           `json:"error,omitempty"`
}

// HarnessInfo pins how the numbers were produced, for the threats-to-validity section.
type HarnessInfo struct {
	Version         string `json:"version"` // git revision of atlas-api where the harness ran
	APIURL          string `json:"apiUrl"`
	ProvisionPollMs int64  `json:"provisionPollMs"`
	MergePollMs     int64  `json:"mergePollMs"`
	Clock           string `json:"clock"`
	// ArgoReconcile is the Argo CD polling setting of the run, e.g. "10s/0s" (interval/jitter).
	ArgoReconcile string `json:"argoReconcile"`
}

// UnknownConfig labels rows recorded before ArgoReconcile existed.
const UnknownConfig = "unknown"

// Metric is one row of results.csv.
type Metric struct {
	Name  string
	Value float64 // seconds
}

// Metrics flattens the record into the rows summarized across runs.
func (r *Record) Metrics() []Metric {
	var out []Metric
	add := func(name string, v *float64) {
		if v != nil {
			out = append(out, Metric{name, *v})
		}
	}
	if p := r.Provision; p != nil && p.Status == domain.StatusProvisioned {
		add("provision.ack_s", &p.AckS)
		add("provision.prs_ready_s", &p.PRsReadyS)
		add("provision.server_s", p.ServerS)
	}
	if r.Replay != nil && r.Replay.HTTPStatus == 200 {
		add("replay_s", &r.Replay.S)
	}
	if d := r.Deploy; d != nil && d.ReadyS != nil {
		add("deploy.merge_to_ready_s", d.ReadyS)
		for _, k := range []string{NamespaceActive, AppCreated, AppSynced, AppHealthy} {
			if v, ok := d.Milestones[k]; ok {
				v := v
				add("deploy.merge_to_"+strings.ReplaceAll(k, ".", "_")+"_s", &v)
			}
		}
	}
	if t := r.Teardown; t != nil && t.GoneS != nil {
		add("teardown.merge_to_gone_s", t.GoneS)
	}
	return out
}

// Save writes the JSON record (overwriting: it is saved after every phase so a failure
// keeps partial data).
func (r *Record) Save(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, r.RunID+".json")
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return "", err
	}
	return path, os.WriteFile(path, append(data, '\n'), 0o644)
}

const csvHeader = "run_id,service,metric,value_s,recorded_at,argocd_reconcile"

// AppendCSV appends the record's metrics to <dir>/results.csv (creating it with a header).
func (r *Record) AppendCSV(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "results.csv")
	_, statErr := os.Stat(path)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return "", err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	if errors.Is(statErr, os.ErrNotExist) {
		_ = w.Write(strings.Split(csvHeader, ","))
	}
	at := time.Now().UTC().Format(time.RFC3339)
	for _, m := range r.Metrics() {
		_ = w.Write([]string{r.RunID, r.Service, m.Name, strconv.FormatFloat(m.Value, 'f', 3, 64), at, r.Harness.ArgoReconcile})
	}
	w.Flush()
	return path, w.Error()
}

// Stat summarizes one metric across runs.
type Stat struct {
	Metric                         string
	N                              int
	Mean, Median, Min, Max, StdDev float64
}

// dependsOnArgo: provision and replay only involve the API and GitHub.
func dependsOnArgo(metric string) bool {
	return strings.HasPrefix(metric, "deploy.") || strings.HasPrefix(metric, "teardown.")
}

// MixedConfigError: deploy/teardown rows span several Argo CD settings and none was chosen.
type MixedConfigError struct{ Counts map[string]int }

func (e *MixedConfigError) Error() string {
	keys := make([]string, 0, len(e.Counts))
	for k := range e.Counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s (%d rows)", k, e.Counts[k])
	}
	return "deploy/teardown rows come from more than one Argo CD setting: " + strings.Join(parts, ", ") +
		"; choose one with --argocd-config"
}

// Summarize reads results.csv rows and computes per-metric statistics (sample std dev).
// Deploy/teardown rows are filtered by argoConfig ("" fails on a mix).
func Summarize(r io.Reader, argoConfig string) ([]Stat, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1 // older rows lack argocd_reconcile
	rows, err := cr.ReadAll()
	if err != nil {
		return nil, err
	}
	values := map[string][]float64{}
	configs := map[string]int{}
	for i, row := range rows {
		if i == 0 && len(row) > 0 && row[0] == "run_id" {
			continue
		}
		if len(row) < 4 {
			continue
		}
		v, err := strconv.ParseFloat(row[3], 64)
		if err != nil {
			continue
		}
		if dependsOnArgo(row[2]) {
			cfg := UnknownConfig
			if len(row) >= 6 && row[5] != "" {
				cfg = row[5]
			}
			configs[cfg]++
			if argoConfig != "" && cfg != argoConfig {
				continue
			}
		}
		values[row[2]] = append(values[row[2]], v)
	}
	if argoConfig == "" && len(configs) > 1 {
		return nil, &MixedConfigError{Counts: configs}
	}
	var out []Stat
	for name, vs := range values {
		sort.Float64s(vs)
		s := Stat{Metric: name, N: len(vs), Min: vs[0], Max: vs[len(vs)-1]}
		sum := 0.0
		for _, v := range vs {
			sum += v
		}
		s.Mean = sum / float64(len(vs))
		if len(vs)%2 == 1 {
			s.Median = vs[len(vs)/2]
		} else {
			s.Median = (vs[len(vs)/2-1] + vs[len(vs)/2]) / 2
		}
		if len(vs) > 1 {
			ss := 0.0
			for _, v := range vs {
				ss += (v - s.Mean) * (v - s.Mean)
			}
			s.StdDev = math.Sqrt(ss / float64(len(vs)-1))
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return metricOrder(out[i].Metric) < metricOrder(out[j].Metric) })
	return out, nil
}

var order = []string{
	"provision.ack_s", "provision.prs_ready_s", "provision.server_s", "replay_s",
	"deploy.merge_to_namespace_active_s", "deploy.merge_to_app_created_s",
	"deploy.merge_to_app_synced_s", "deploy.merge_to_app_healthy_s", "deploy.merge_to_ready_s",
	"teardown.merge_to_gone_s",
}

func metricOrder(m string) string {
	for i, o := range order {
		if o == m {
			return fmt.Sprintf("%03d", i)
		}
	}
	return "999" + m
}

// FormatStats renders the summary as an aligned table or a Markdown table. decimalComma
// writes "18,57" (ABNT/pt-BR) instead of "18.57".
func FormatStats(w io.Writer, stats []Stat, markdown, decimalComma bool) {
	f := func(v float64) string {
		s := strconv.FormatFloat(v, 'f', 2, 64)
		if decimalComma {
			s = strings.Replace(s, ".", ",", 1)
		}
		return s
	}
	if markdown {
		header := "| Metric | N | Mean (s) | Median (s) | Min (s) | Max (s) | Std dev (s) |"
		if decimalComma { // pt-BR output, ready to paste into the thesis
			header = "| Métrica | N | Média (s) | Mediana (s) | Mín (s) | Máx (s) | Desvio-padrão (s) |"
		}
		fmt.Fprintln(w, header)
		fmt.Fprintln(w, "| --- | --- | --- | --- | --- | --- | --- |")
		for _, s := range stats {
			sd := "—"
			if s.N > 1 {
				sd = f(s.StdDev)
			}
			fmt.Fprintf(w, "| `%s` | %d | %s | %s | %s | %s | %s |\n", s.Metric, s.N, f(s.Mean), f(s.Median), f(s.Min), f(s.Max), sd)
		}
		return
	}
	fmt.Fprintf(w, "%-38s %3s %9s %9s %9s %9s %9s\n", "metric", "n", "mean", "median", "min", "max", "stddev")
	for _, s := range stats {
		fmt.Fprintf(w, "%-38s %3d %9s %9s %9s %9s %9s\n", s.Metric, s.N, f(s.Mean), f(s.Median), f(s.Min), f(s.Max), f(s.StdDev))
	}
}
