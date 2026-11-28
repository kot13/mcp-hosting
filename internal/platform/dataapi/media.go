package dataapi

import "sync"

// MediaVisibility is the set of media ids the read service confirmed as public
// for the site. It is collected per read session: the presentation layer must
// never infer visibility from the shape of a string in the template context,
// because that context also carries visitor input (review R4).
type MediaVisibility struct {
	mu  sync.Mutex
	ids map[string]struct{}
}

func newMediaVisibility() *MediaVisibility {
	return &MediaVisibility{ids: make(map[string]struct{})}
}

func (m *MediaVisibility) add(id string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ids == nil {
		m.ids = make(map[string]struct{})
	}
	m.ids[id] = struct{}{}
}

// Contains reports whether the id was confirmed public in this session.
func (m *MediaVisibility) Contains(id string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.ids[id]
	return ok
}

// IDs returns a copy of the confirmed public ids.
func (m *MediaVisibility) IDs() map[string]struct{} {
	out := map[string]struct{}{}
	if m == nil {
		return out
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for id := range m.ids {
		out[id] = struct{}{}
	}
	return out
}
