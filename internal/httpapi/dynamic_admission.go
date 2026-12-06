package httpapi

import (
	"net/http"
	"sync"
	"time"
)

type dynamicAdmission struct {
	mu    sync.Mutex
	total int
	sites map[string]int
}

func (s *Server) admitDynamic(r *http.Request, siteID string) (*http.Request, func(), int) {
	perSite := s.deps.Config.DynamicMaxConcurrentPerSite
	if perSite <= 0 {
		perSite = 4
	}
	global := s.deps.Config.RenderWorkers
	if global <= 0 {
		global = 32
	}
	a := &s.dynamicAdmission
	a.mu.Lock()
	if a.sites[siteID] >= perSite {
		a.mu.Unlock()
		s.deps.Metrics.observeDynamic("admission", http.StatusTooManyRequests, 0, 0)
		return r, nil, http.StatusTooManyRequests
	}
	if a.total >= global {
		a.mu.Unlock()
		s.deps.Metrics.observeDynamic("admission", http.StatusServiceUnavailable, 0, 0)
		return r, nil, http.StatusServiceUnavailable
	}
	if a.sites == nil {
		a.sites = make(map[string]int)
	}
	a.sites[siteID]++
	a.total++
	a.mu.Unlock()

	ctx, cancel := contextWithTimeout(r.Context(), s.dynamicLimits().RequestTimeout)
	return r.WithContext(ctx), func() {
		cancel()
		a.mu.Lock()
		a.total--
		a.sites[siteID]--
		if a.sites[siteID] == 0 {
			delete(a.sites, siteID)
		}
		a.mu.Unlock()
	}, 0
}

func (s *Server) observeDynamicRequest(phase string, r *http.Request, start time.Time, units int) {
	if state := stateFrom(r.Context()); state != nil && state.status != 0 {
		s.deps.Metrics.observeDynamic(phase, state.status, time.Since(start), units)
	}
}
