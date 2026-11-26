package evaluation

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os/exec"
	"sync"
	"time"
)

// Milestone keys observed in the cluster.
const (
	NamespaceCreated     = "namespace.created"
	NamespaceActive      = "namespace.active"
	NamespaceTerminating = "namespace.terminating"
	NamespaceDeleted     = "namespace.deleted"
	AppCreated           = "app.created"
	AppSynced            = "app.synced"
	AppHealthy           = "app.healthy"
	AppReady             = "app.ready" // Synced and Healthy at the same time: the end of a deploy
	AppDeleted           = "app.deleted"
)

// Milestones records the FIRST instant each key was observed. Times come from time.Now(),
// so they carry Go's monotonic reading and differences between them are drift-free.
type Milestones struct {
	mu      sync.Mutex
	first   map[string]time.Time
	changed chan struct{}
	onMark  func(key string, at time.Time)
}

func NewMilestones(onMark func(key string, at time.Time)) *Milestones {
	return &Milestones{first: map[string]time.Time{}, changed: make(chan struct{}), onMark: onMark}
}

// Mark records key at `at` unless it was already recorded. Reports whether it was new.
func (m *Milestones) Mark(key string, at time.Time) bool {
	m.mu.Lock()
	if _, ok := m.first[key]; ok {
		m.mu.Unlock()
		return false
	}
	m.first[key] = at
	close(m.changed)
	m.changed = make(chan struct{})
	cb := m.onMark
	m.mu.Unlock()
	if cb != nil {
		cb(key, at)
	}
	return true
}

// Get returns when key was first observed.
func (m *Milestones) Get(key string) (time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.first[key]
	return t, ok
}

// All returns a copy of every milestone.
func (m *Milestones) All() map[string]time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]time.Time, len(m.first))
	for k, v := range m.first {
		out[k] = v
	}
	return out
}

// Wait blocks until every key has been observed or ctx ends.
func (m *Milestones) Wait(ctx context.Context, keys ...string) error {
	for {
		m.mu.Lock()
		missing := false
		for _, k := range keys {
			if _, ok := m.first[k]; !ok {
				missing = true
				break
			}
		}
		ch := m.changed
		m.mu.Unlock()
		if !missing {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}

// watchEvent is one line of `kubectl get --watch --output-watch-events -o json`. The same
// shape covers a Namespace (status.phase) and an Argo CD Application (status.sync/health).
type watchEvent struct {
	Type   string `json:"type"` // ADDED | MODIFIED | DELETED
	Object struct {
		Kind     string `json:"kind"`
		Metadata struct {
			Name              string  `json:"name"`
			DeletionTimestamp *string `json:"deletionTimestamp"`
		} `json:"metadata"`
		Status struct {
			Phase string `json:"phase"`
			Sync  struct {
				Status string `json:"status"`
			} `json:"sync"`
			Health struct {
				Status string `json:"status"`
			} `json:"health"`
		} `json:"status"`
	} `json:"object"`
}

// apply turns one watch event into milestones, stamped with the instant it was decoded.
func (m *Milestones) apply(ev watchEvent, at time.Time) {
	switch ev.Object.Kind {
	case "Namespace":
		switch {
		case ev.Type == "DELETED":
			m.Mark(NamespaceDeleted, at)
		case ev.Object.Metadata.DeletionTimestamp != nil || ev.Object.Status.Phase == "Terminating":
			m.Mark(NamespaceTerminating, at)
		default:
			m.Mark(NamespaceCreated, at)
			if ev.Object.Status.Phase == "Active" {
				m.Mark(NamespaceActive, at)
			}
		}
	case "Application":
		if ev.Type == "DELETED" {
			m.Mark(AppDeleted, at)
			return
		}
		m.Mark(AppCreated, at)
		synced := ev.Object.Status.Sync.Status == "Synced"
		healthy := ev.Object.Status.Health.Status == "Healthy"
		if synced {
			m.Mark(AppSynced, at)
		}
		if healthy {
			m.Mark(AppHealthy, at)
		}
		if synced && healthy {
			m.Mark(AppReady, at)
		}
	}
}

// Source opens one watch stream. The default runs kubectl; tests inject a reader.
type Source func(ctx context.Context) (io.ReadCloser, error)

// KubectlSource watches a single named object (field selector, so it may not exist yet)
// and emits one JSON event per line, event-driven: no polling interval to bound precision.
func KubectlSource(kubectl string, args ...string) Source {
	return func(ctx context.Context) (io.ReadCloser, error) {
		full := append(append([]string{}, args...), "--watch", "--output-watch-events", "-o", "json")
		cmd := exec.CommandContext(ctx, kubectl, full...)
		out, err := cmd.StdoutPipe()
		if err != nil {
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		return &cmdReader{ReadCloser: out, cmd: cmd}, nil
	}
}

type cmdReader struct {
	io.ReadCloser
	cmd *exec.Cmd
}

func (c *cmdReader) Close() error {
	_ = c.ReadCloser.Close()
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
	_ = c.cmd.Wait()
	return nil
}

// Follow consumes src until ctx ends, re-opening it when the stream closes (the API
// server ends long watches). Each decoded event is applied with the decode instant.
func (m *Milestones) Follow(ctx context.Context, src Source, now func() time.Time) {
	for ctx.Err() == nil {
		rc, err := src(ctx)
		if err == nil {
			dec := json.NewDecoder(bufio.NewReader(rc))
			for {
				var ev watchEvent
				// EOF (stream ended) or a malformed line: re-open the stream below.
				if dec.Decode(&ev) != nil {
					break
				}
				m.apply(ev, now())
			}
			_ = rc.Close()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}
