package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"strings"

	"github.com/deploypop/server/internal/auth"
)

func register(m *http.ServeMux, s *auth.Service) {
	type handler func(*http.Request) (any, error)
	route := func(pattern string, code int, f handler) {
		m.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			if r.URL.RawQuery != "" {
				status(w, 400, "invalid_input")
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 4096)
			data, err := f(r)
			if err != nil {
				switch {
				case errors.Is(err, auth.ErrInvalid):
					status(w, 400, "invalid_input")
				case errors.Is(err, auth.ErrDenied):
					status(w, 401, "unauthorized")
				case errors.Is(err, auth.ErrRecent):
					status(w, 403, "recent_login_required")
				case errors.Is(err, auth.ErrNotFound):
					status(w, 404, "not_found")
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
	route("POST /v1/auth/challenges", 202, func(r *http.Request) (any, error) {
		var in auth.Start
		if !body(r, &in) {
			return nil, auth.ErrInvalid
		}
		return s.Start(r.Context(), in, source(r))
	})
	route("POST /v1/auth/challenges/{id}/resend", 202, func(r *http.Request) (any, error) {
		var in struct {
			Proof string `json:"proof"`
		}
		if !body(r, &in) {
			return nil, auth.ErrInvalid
		}
		return s.Resend(r.Context(), r.PathValue("id"), in.Proof, source(r))
	})
	route("POST /v1/auth/sessions", 201, func(r *http.Request) (any, error) {
		var in auth.Verify
		if !body(r, &in) {
			return nil, auth.ErrInvalid
		}
		return s.Login(r.Context(), in, source(r))
	})
	route("GET /v1/me", 200, func(r *http.Request) (any, error) { return s.Me(r.Context(), bearer(r)) })
	route("GET /v1/auth/sessions", 200, func(r *http.Request) (any, error) { return s.Devices(r.Context(), bearer(r)) })
	route("DELETE /v1/auth/sessions/{id}", 204, func(r *http.Request) (any, error) {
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
