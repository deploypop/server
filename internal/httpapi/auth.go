package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/deploypop/server/internal/appquota"
	"github.com/deploypop/server/internal/auth"
	"github.com/deploypop/server/internal/publish"
)

type handler func(*http.Request) (any, error)

func route(m *http.ServeMux, pattern string, code int, f handler) {
	m.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.RawQuery != "" {
			status(w, 400, "invalid_input")
			return
		}
		if r.Method == "PUT" {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(5 * time.Minute))
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(6 * time.Minute))
			limit := int64(publish.MaxZIP)
			if pattern == "PUT /v1/releases/{id}/migration" {
				limit = publish.MaxMigration
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		} else if pattern == "POST /v1/apps/{app}/releases" {
			r.Body = http.MaxBytesReader(w, r.Body, 65536)
		} else {
			r.Body = http.MaxBytesReader(w, r.Body, 4096)
		}
		data, err := f(r)
		if err != nil {
			switch {
			case errors.Is(err, publish.ErrContent):
				status(w, 422, "invalid_source")
			case errors.Is(err, publish.ErrLarge):
				status(w, 413, "too_large")
			case errors.Is(err, publish.ErrTaken):
				status(w, 409, "name_taken")
			case errors.Is(err, publish.ErrConflict):
				status(w, 409, "conflict")
			case errors.Is(err, publish.ErrExpired):
				status(w, 410, "expired")
			case errors.Is(err, auth.ErrInvalid):
				status(w, 400, "invalid_input")
			case errors.Is(err, auth.ErrDenied):
				status(w, 401, "unauthorized")
			case errors.Is(err, auth.ErrRecent):
				status(w, 403, "recent_login_required")
			case errors.Is(err, auth.ErrNotFound):
				status(w, 404, "not_found")
			case errors.Is(err, appquota.ErrStatic):
				status(w, 429, "static_app_limit")
			case errors.Is(err, appquota.ErrBackend):
				status(w, 429, "backend_app_limit")
			case errors.Is(err, appquota.ErrApps):
				status(w, 429, "app_limit")
			case errors.Is(err, auth.ErrLimited):
				status(w, 429, "rate_limited")
			default:
				status(w, 503, "unavailable")
			}
			return
		}
		if code == 204 {
			w.WriteHeader(code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(data)
	})
}
func register(m *http.ServeMux, s *auth.Service) {
	route(m, "GET /v1/auth/providers", 200, func(r *http.Request) (any, error) { return s.Providers(), nil })
	route(m, "POST /v1/auth/exchange", 200, func(r *http.Request) (any, error) {
		var in auth.Exchange
		if !body(r, &in) {
			return nil, auth.ErrInvalid
		}
		return s.Exchange(r.Context(), in, source(r))
	})
	route(m, "POST /v1/auth/challenges", 202, func(r *http.Request) (any, error) {
		var in auth.Start
		if !body(r, &in) {
			return nil, auth.ErrInvalid
		}
		return s.Start(r.Context(), in, source(r))
	})
	route(m, "POST /v1/auth/challenges/{id}/resend", 202, func(r *http.Request) (any, error) {
		var in struct {
			Proof string `json:"proof"`
		}
		if !body(r, &in) {
			return nil, auth.ErrInvalid
		}
		return s.Resend(r.Context(), r.PathValue("id"), in.Proof, source(r))
	})
	route(m, "POST /v1/auth/sessions", 201, func(r *http.Request) (any, error) {
		var in auth.Verify
		if !body(r, &in) {
			return nil, auth.ErrInvalid
		}
		return s.Login(r.Context(), in, source(r))
	})
	route(m, "GET /v1/me", 200, func(r *http.Request) (any, error) { return s.Me(r.Context(), bearer(r)) })
	route(m, "GET /v1/auth/sessions", 200, func(r *http.Request) (any, error) { return s.Devices(r.Context(), bearer(r)) })
	route(m, "DELETE /v1/auth/sessions/{id}", 204, func(r *http.Request) (any, error) {
		return nil, s.Logout(r.Context(), bearer(r), r.PathValue("id"))
	})
}

func body(r *http.Request, in any) bool {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return false
	}
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	return d.Decode(in) == nil && d.Decode(new(any)) == io.EOF
}

func bearer(r *http.Request) string {
	if len(r.Header.Values("Authorization")) != 1 {
		return ""
	}
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") || len(token) != 101 {
		return ""
	}
	return token
}

func source(r *http.Request) string {
	// Do not trust forwarding headers from arbitrary clients.
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return host
}
