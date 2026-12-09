package claude

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"sync"
)

// Sessions maps A2A context IDs to Claude session IDs in a JSON file.
type Sessions struct {
	mu   sync.Mutex
	path string
	ids  map[string]string
}

// OpenSessions loads the map at path; a missing file is an empty map.
func OpenSessions(path string) (*Sessions, error) {
	s := &Sessions{path: path, ids: map[string]string{}}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	return s, json.Unmarshal(raw, &s.ids)
}

// Get returns the session ID recorded for contextID, or "".
func (s *Sessions) Get(contextID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ids[contextID]
}

// Put records sessionID for contextID and writes the file atomically (temp file + rename).
func (s *Sessions) Put(contextID, sessionID string) error {
	return s.update(func(m map[string]string) { m[contextID] = sessionID })
}

// Delete forgets contextID the same way.
func (s *Sessions) Delete(contextID string) error {
	return s.update(func(m map[string]string) { delete(m, contextID) })
}

func (s *Sessions) update(change func(map[string]string)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := maps.Clone(s.ids)
	change(next)
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".sessions-*.json")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), s.path); err != nil {
		return err
	}
	s.ids = next
	return nil
}
