package httpapi

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"

	"mcp-hosting/internal/platform/integrations"
	"mcp-hosting/internal/platform/mcpapi"
	"mcp-hosting/internal/security"
)

func (s *Server) handlePortalSecretSetup(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	setup := s.deps.SecretSetup
	if setup == nil || !s.secretSetupTransportAllowed(r) {
		http.NotFound(w, r)
		return
	}
	id := r.URL.Query().Get("request_id")
	if len(id) != len("iss_")+26 {
		http.NotFound(w, r)
		return
	}
	path := mcpapi.SecretSetupPortalPath + "?" + url.Values{"request_id": {id}}.Encode()
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		if _, ok := s.portalSession(r); !ok {
			http.Redirect(w, r, "/portal/login?"+url.Values{"next": {path}}.Encode(), http.StatusFound)
			return
		}
	}
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 4*integrations.MaxSecretBytes)
	}
	session, user, ok := s.requirePortal(w, r)
	if !ok {
		return
	}
	request, siteName, err := setup.PortalRequest(r.Context(), user.ID, id)
	if err != nil {
		writeSecretSetupFailure(w, r, err)
		return
	}

	status := http.StatusOK
	var message string
	if r.Method == http.MethodPost {
		if len(r.PostForm["value"]) != 1 {
			err = integrations.ErrInvalidSecretInput
		} else {
			_, err = setup.Complete(r.Context(), user.ID, id, r.PostFormValue("value"))
			delete(r.PostForm, "value")
			delete(r.Form, "value")
		}
		// Record only metadata about a completed write.
		switch {
		case err == nil:
			if s.deps.Integrations != nil {
				s.deps.Integrations.RecordAudit(r.Context(), "integration.secret.configure", request.SiteID,
					"usr:"+user.ID, requestIDFrom(r.Context()), request.Kind, true)
			}
			http.Redirect(w, r, path, http.StatusSeeOther)
			return
		case errors.Is(err, integrations.ErrInvalidSecretInput):
			status = http.StatusBadRequest
			message = fmt.Sprintf("Введите значение длиной до %d байт без управляющих символов и пробелов по краям.", integrations.MaxSecretBytes)
		case errors.Is(err, integrations.ErrSecretSetupConflict):
			http.Error(w, "Заявка уже выполнена или это имя недоступно.", http.StatusConflict)
			return
		default:
			writeSecretSetupFailure(w, r, err)
			return
		}
	}

	label := "Ключ подписи Webhook"
	if request.Kind == integrations.TypeTelegram {
		label = "Токен бота Telegram"
	}
	s.renderPortalTemplate(w, status, portalPage{Title: "Секрет интеграции", User: user, CSRF: session.CSRF},
		"integration-secret-setup", struct {
			Request  integrations.SecretSetupRequest
			SiteName string
			Path     string
			Label    string
			CSRF     string
			Message  string
			MaxBytes int
		}{request, siteName, path, label, session.CSRF, message, integrations.MaxSecretBytes})
}

func (s *Server) secretSetupTransportAllowed(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	// An operator-owned TLS terminator is an explicit supported deployment
	// mode. The browser reaches the management origin over HTTPS even though
	// this backend request itself has no TLS state.
	if s.deps.Config.PublicScheme == "https" && s.deps.Config.AllowExternalProxy {
		return true
	}
	info := hostInfoFrom(r.Context())
	client, err := netip.ParseAddr(s.policy.ClientIP(r))
	return err == nil && client.Unmap().IsLoopback() && security.IsLoopbackHost(info.Host)
}

func writeSecretSetupFailure(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, integrations.ErrSecretSetupNotFound) {
		http.NotFound(w, r)
		return
	}
	http.Error(w, "Не удалось открыть или сохранить заявку. Повторите попытку.", http.StatusInternalServerError)
}
