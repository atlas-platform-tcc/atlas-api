package store

import (
	"context"
	"errors"
	"sort"
	"sync"

	"github.com/atlas-platform-tcc/atlas-api/internal/domain"
)

var (
	ErrAlreadyExists = errors.New("service already exists")
	ErrNotFound      = errors.New("service not found")
)

type Store interface {
	Create(ctx context.Context, s domain.Service) error
	Update(ctx context.Context, s domain.Service) error
	Get(ctx context.Context, name string) (domain.Service, error)
	List(ctx context.Context) ([]domain.Service, error)
	Delete(ctx context.Context, name string) error

	AppendEvent(ctx context.Context, e domain.Event) error
	ListEvents(ctx context.Context, service string, limit int) ([]domain.Event, error)
}

type Memory struct {
	mu     sync.RWMutex
	data   map[string]domain.Service
	events []domain.Event
}

func NewMemory() *Memory {
	return &Memory{data: make(map[string]domain.Service)}
}

func (m *Memory) AppendEvent(_ context.Context, e domain.Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	e.ID = int64(len(m.events) + 1)
	m.events = append(m.events, e)
	return nil
}

func (m *Memory) ListEvents(_ context.Context, service string, limit int) ([]domain.Event, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]domain.Event, 0, limit)
	for i := len(m.events) - 1; i >= 0 && len(out) < limit; i-- {
		if service == "" || m.events[i].Service == service {
			out = append(out, m.events[i])
		}
	}
	return out, nil
}

func (m *Memory) Create(_ context.Context, s domain.Service) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.data[s.Name]; ok {
		return ErrAlreadyExists
	}
	m.data[s.Name] = s
	return nil
}

func (m *Memory) Update(_ context.Context, s domain.Service) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.data[s.Name]; !ok {
		return ErrNotFound
	}
	m.data[s.Name] = s
	return nil
}

func (m *Memory) Delete(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.data[name]; !ok {
		return ErrNotFound
	}
	delete(m.data, name)
	return nil
}

func (m *Memory) Get(_ context.Context, name string) (domain.Service, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.data[name]
	if !ok {
		return domain.Service{}, ErrNotFound
	}
	return s, nil
}

func (m *Memory) List(_ context.Context) ([]domain.Service, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]domain.Service, 0, len(m.data))
	for _, s := range m.data {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
