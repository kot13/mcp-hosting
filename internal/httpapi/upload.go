package httpapi

import (
	"net/http"
	"strings"
)

// uploadHandler implements the scoped, streaming bundle upload. It is
// authenticated by the one-target credential in the path, not by a management
// bearer token (ADR-0013).
func (s *Server) uploadHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := hostInfoFrom(r.Context())
		if info.Origin != OriginManagement {
			s.writeError(w, r, errNotFound("resource not found"))
			return
		}
		if s.deps.Readiness != nil {
			if ready, reason := s.deps.Readiness(); !ready {
				if reason == "" {
					reason = "not_ready"
				}
				s.writeError(w, r, errUnavailable(reason))
				return
			}
		}
		if s.limiter != nil && !s.limiter.Allow("upload-ip:"+s.policy.ClientIP(r)) {
			s.deps.Metrics.ObserveRateLimited()
			s.writeError(w, r, errRateLimited())
			return
		}
		token := strings.TrimSpace(r.PathValue("token"))
		if token == "" {
			s.writeError(w, r, errUnauthorized())
			return
		}
		body := http.MaxBytesReader(w, r.Body, s.deps.Config.BundleMaxBytes+1)
		dep, err := s.deps.Deployments.Upload(r.Context(), token, body, r.ContentLength)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		s.writeJSON(w, r, http.StatusOK, deploymentEnvelope{Deployment: s.deploymentDTO(dep)})
	})
}
