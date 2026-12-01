package argocd

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

type Status struct {
	Sync   string // e.g. "Synced" / "OutOfSync"
	Health string // e.g. "Healthy" / "Progressing" / "Degraded" / "Missing"
}

type Client struct {
	addr  string
	token string
	http  *http.Client
}

func New(addr, token string, insecure bool) *Client {
	tr := &http.Transport{}
	if insecure {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return &Client{
		addr:  addr,
		token: token,
		http:  &http.Client{Timeout: 5 * time.Second, Transport: tr},
	}
}

type appPayload struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Status struct {
		Sync   struct{ Status string } `json:"sync"`
		Health struct{ Status string } `json:"health"`
	} `json:"status"`
}

func (a appPayload) status() Status {
	return Status{Sync: a.Status.Sync.Status, Health: a.Status.Health.Status}
}

func (c *Client) AppStatus(ctx context.Context, name string) (Status, error) {
	var app appPayload
	if err := c.get(ctx, "/api/v1/applications/"+name, &app); err != nil {
		// Argo CD answers 403 (not 404) for an app that doesn't exist yet, e.g. before the
		// GitOps PR is merged: report no state instead of an error.
		var se *statusError
		if errors.As(err, &se) && (se.code == http.StatusForbidden || se.code == http.StatusNotFound) {
			return Status{}, nil
		}
		return Status{}, err
	}
	return app.status(), nil
}

func (c *Client) AppStatuses(ctx context.Context) (map[string]Status, error) {
	var list struct {
		Items []appPayload `json:"items"`
	}
	if err := c.get(ctx, "/api/v1/applications", &list); err != nil {
		return nil, err
	}
	out := make(map[string]Status, len(list.Items))
	for _, a := range list.Items {
		out[a.Metadata.Name] = a.status()
	}
	return out, nil
}

func (c *Client) get(ctx context.Context, path string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.addr+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &statusError{code: resp.StatusCode, msg: fmt.Sprintf("argocd %s: %s", path, resp.Status)}
	}
	return json.NewDecoder(resp.Body).Decode(dst)
}

type statusError struct {
	code int
	msg  string
}

func (e *statusError) Error() string { return e.msg }
