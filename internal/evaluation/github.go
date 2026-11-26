package evaluation

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// GitHub is a minimal REST client for what the harness needs: read and merge PRs and
// read workflow runs (informational phase breakdown).
type GitHub struct {
	Token string
	Base  string // defaults to https://api.github.com (overridable in tests)
	HTTP  *http.Client
}

// PRRef identifies a pull request.
type PRRef struct {
	Owner, Repo string
	Number      int
}

func (p PRRef) String() string { return fmt.Sprintf("%s/%s#%d", p.Owner, p.Repo, p.Number) }

var prURL = regexp.MustCompile(`^https://github\.com/([^/]+)/([^/]+)/pull/(\d+)/?$`)

// ParsePRURL parses https://github.com/<owner>/<repo>/pull/<n>.
func ParsePRURL(u string) (PRRef, error) {
	m := prURL.FindStringSubmatch(strings.TrimSpace(u))
	if m == nil {
		return PRRef{}, fmt.Errorf("not a GitHub pull request URL: %q", u)
	}
	n, _ := strconv.Atoi(m[3])
	return PRRef{Owner: m[1], Repo: m[2], Number: n}, nil
}

// PR is the subset of a pull request the harness reads.
type PR struct {
	State          string     `json:"state"`
	Merged         bool       `json:"merged"`
	MergedAt       *time.Time `json:"merged_at"`
	MergeCommitSHA string     `json:"merge_commit_sha"`
	MergeableState string     `json:"mergeable_state"`
}

// WorkflowRun is the subset of a GitHub Actions run the harness reports.
type WorkflowRun struct {
	Name         string    `json:"name"`
	Event        string    `json:"event"`
	Status       string    `json:"status"`
	Conclusion   string    `json:"conclusion"`
	HeadSHA      string    `json:"head_sha"`
	CreatedAt    time.Time `json:"created_at"`
	RunStartedAt time.Time `json:"run_started_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	HTMLURL      string    `json:"html_url"`
}

func (g *GitHub) base() string {
	if g.Base != "" {
		return strings.TrimRight(g.Base, "/")
	}
	return "https://api.github.com"
}

func (g *GitHub) client() *http.Client {
	if g.HTTP != nil {
		return g.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// GetPR reads a pull request.
func (g *GitHub) GetPR(ctx context.Context, ref PRRef) (PR, error) {
	var pr PR
	_, err := g.do(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/pulls/%d", ref.Owner, ref.Repo, ref.Number), nil, &pr)
	return pr, err
}

// ErrNotMergeable is returned while GitHub refuses the merge (checks pending, computing).
type ErrNotMergeable struct{ Status int }

func (e ErrNotMergeable) Error() string {
	return fmt.Sprintf("pull request not mergeable yet (HTTP %d)", e.Status)
}

// MergePR merges a pull request with a merge commit (same method the operator uses in the UI).
func (g *GitHub) MergePR(ctx context.Context, ref PRRef) error {
	code, err := g.do(ctx, http.MethodPut, fmt.Sprintf("/repos/%s/%s/pulls/%d/merge", ref.Owner, ref.Repo, ref.Number),
		map[string]any{"merge_method": "merge"}, nil)
	if code == http.StatusMethodNotAllowed || code == http.StatusConflict {
		return ErrNotMergeable{Status: code}
	}
	return err
}

// Runs lists workflow runs of a repository filtered by query (e.g. head_sha, event).
func (g *GitHub) Runs(ctx context.Context, owner, repo string, query url.Values) ([]WorkflowRun, error) {
	var out struct {
		WorkflowRuns []WorkflowRun `json:"workflow_runs"`
	}
	path := fmt.Sprintf("/repos/%s/%s/actions/runs", owner, repo)
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	_, err := g.do(ctx, http.MethodGet, path, nil, &out)
	return out.WorkflowRuns, err
}

func (g *GitHub) do(ctx context.Context, method, path string, body any, out any) (int, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.base()+path, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if g.Token != "" {
		req.Header.Set("Authorization", "Bearer "+g.Token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.client().Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("github %s %s: HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode github %s: %w", path, err)
		}
	}
	return resp.StatusCode, nil
}
