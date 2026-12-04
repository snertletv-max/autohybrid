package cache

import (
	"encoding/json"
	"os"
	"sync"
)

type Tier int

const (
	TierDirect Tier = 0
	TierDPI    Tier = 1
	TierWorker Tier = 2
	TierVless  Tier = 3
)

type Store struct {
	mu     sync.RWMutex
	path   string
	routes map[string]Tier
}

func New(path string) *Store {
	s := &Store{
		path:   path,
		routes: make(map[string]Tier),
	}
	if path != "" {
		if data, err := os.ReadFile(path); err == nil {
			_ = json.Unmarshal(data, &s.routes)
		}
	}
	return s
}

func (s *Store) Get(domain string) (Tier, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	t, ok := s.routes[domain]
	return t, ok
}

func (s *Store) Set(domain string, tier Tier) {
	s.mu.Lock()
	s.routes[domain] = tier
	data, err := json.MarshalIndent(s.routes, "", "  ")
	s.mu.Unlock()

	if err == nil && s.path != "" {
		_ = os.WriteFile(s.path, data, 0644)
	}
}
