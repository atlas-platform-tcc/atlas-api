// Package evaluation is the measurement harness for the Atlas Golden Path (TCC, Fase 07).
// It drives the real flow (API → PRs → merge → Terraform/Argo CD) and timestamps each
// milestone with Go's monotonic clock, so intervals are immune to wall-clock adjustments
// and need no external clock (python3/date).
package evaluation

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/atlas-platform-tcc/atlas-api/internal/domain"
)

// API is a minimal client for the atlas-api HTTP contract.
type API struct {
	Base string
	HTTP *http.Client
}

// DeleteResult mirrors the atlas-api deprovision response.
type DeleteResult struct {
	GitopsTeardownPRURL string `json:"gitopsTeardownPrUrl"`
	InfraTeardownPRURL  string `json:"infraTeardownPrUrl"`
	RepoArchived        bool   `json:"repoArchived"`
	RepoDeleted         bool   `json:"repoDeleted"`
	PackageDeleted      bool   `json:"packageDeleted"`
	Message             string `json:"message"`
}

func (a *API) client() *http.Client {
	if a.HTTP != nil {
		return a.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (a *API) base() string { return strings.TrimRight(a.Base, "/") }

// Create sends POST /services and returns the HTTP status and the decoded service.
func (a *API) Create(ctx context.Context, spec domain.Service) (int, domain.Service, error) {
	body, err := json.Marshal(spec)
	if err != nil {
		return 0, domain.Service{}, err
	}
	var svc domain.Service
	code, err := a.do(ctx, http.MethodPost, "/services", body, &svc)
	return code, svc, err
}

// Get sends GET /services/{name}.
func (a *API) Get(ctx context.Context, name string) (int, domain.Service, error) {
	var svc domain.Service
	code, err := a.do(ctx, http.MethodGet, "/services/"+url.PathEscape(name), nil, &svc)
	return code, svc, err
}

// Delete sends DELETE /services/{name} (force=true deletes the repository instead of archiving it).
func (a *API) Delete(ctx context.Context, name string, force bool) (int, DeleteResult, error) {
	path := "/services/" + url.PathEscape(name)
	if force {
		path += "?force=true"
	}
	var res DeleteResult
	code, err := a.do(ctx, http.MethodDelete, path, nil, &res)
	return code, res, err
}

func (a *API) do(ctx context.Context, method, path string, body []byte, out any) (int, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.base()+path, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Atlas-Actor", "atlas-eval")
	resp, err := a.client().Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode >= 400 {
		return resp.StatusCode, fmt.Errorf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(data)))
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode %s %s: %w", method, path, err)
		}
	}
	return resp.StatusCode, nil
}
