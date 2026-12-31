package httpapi

import (
	"net/http"

	"github.com/deploypop/server/internal/auth"
	"github.com/deploypop/server/internal/publish"
)

func registerUpload(m *http.ServeMux, s *publish.Service) {
	route(m, "GET /v1/runtime-config", 200, func(r *http.Request) (any, error) { return s.RuntimeImport(r.Context(), bearer(r)) })
	route(m, "POST /v1/apps", 201, func(r *http.Request) (any, error) {
		var in publish.Create
		if !body(r, &in) {
			return nil, auth.ErrInvalid
		}
		return s.Create(r.Context(), bearer(r), r.Header.Get("Idempotency-Key"), in)
	})
	route(m, "POST /v1/subdomains/check", 200, func(r *http.Request) (any, error) {
		var in publish.Subdomain
		if !body(r, &in) {
			return nil, auth.ErrInvalid
		}
		return s.Available(r.Context(), bearer(r), in)
	})
	route(m, "POST /v1/apps/{app}/subdomain", 200, func(r *http.Request) (any, error) {
		var in publish.Subdomain
		if !body(r, &in) {
			return nil, auth.ErrInvalid
		}
		return s.Claim(r.Context(), bearer(r), r.PathValue("app"), in)
	})
	route(m, "GET /v1/apps", 200, func(r *http.Request) (any, error) { return s.List(r.Context(), bearer(r)) })
	route(m, "GET /v1/apps/{app}", 200, func(r *http.Request) (any, error) { return s.Get(r.Context(), bearer(r), r.PathValue("app")) })
	route(m, "GET /v1/apps/{app}/domain", 200, func(r *http.Request) (any, error) {
		return s.Domain(r.Context(), bearer(r), r.PathValue("app"), publish.DomainChange{})
	})
	route(m, "POST /v1/apps/{app}/domain", 200, func(r *http.Request) (any, error) {
		var in publish.DomainChange
		if !body(r, &in) || in.Action == "" {
			return nil, auth.ErrInvalid
		}
		return s.Domain(r.Context(), bearer(r), r.PathValue("app"), in)
	})
	route(m, "POST /v1/apps/{app}/availability", 200, func(r *http.Request) (any, error) {
		var in publish.AvailabilityChange
		if !body(r, &in) {
			return nil, auth.ErrInvalid
		}
		return s.SetAvailability(r.Context(), bearer(r), r.PathValue("app"), in)
	})
	route(m, "POST /v1/apps/{app}/delete", 200, func(r *http.Request) (any, error) {
		var in publish.DeleteRequest
		if !body(r, &in) {
			return nil, auth.ErrInvalid
		}
		return s.Delete(r.Context(), bearer(r), r.PathValue("app"), in)
	})
	route(m, "GET /v1/apps/{app}/analytics", 200, func(r *http.Request) (any, error) {
		return s.Analytics(r.Context(), bearer(r), r.PathValue("app"))
	})
	for _, name := range []string{"runtime", "logs"} {
		route(m, "GET /v1/apps/{app}/"+name, 200, func(r *http.Request) (any, error) {
			return s.Runtime(r.Context(), bearer(r), r.PathValue("app"), name == "logs")
		})
	}
	route(m, "POST /v1/apps/{app}/releases", 201, func(r *http.Request) (any, error) {
		var in publish.Register
		if !body(r, &in) {
			return nil, auth.ErrInvalid
		}
		out, err := s.Register(r.Context(), bearer(r), r.PathValue("app"), r.Header.Get("Idempotency-Key"), in)
		out.Worker = s.WorkerEnabled
		out.Publisher = s.PublisherEnabled
		return out, err
	})
	route(m, "GET /v1/apps/{app}/releases", 200, func(r *http.Request) (any, error) {
		return s.History(r.Context(), bearer(r), r.PathValue("app"))
	})
	route(m, "POST /v1/apps/{app}/rollbacks", 202, func(r *http.Request) (any, error) {
		var in publish.Rollback
		if !body(r, &in) {
			return nil, auth.ErrInvalid
		}
		out, err := s.Restore(r.Context(), bearer(r), r.PathValue("app"), r.Header.Get("Idempotency-Key"), in)
		out.Publisher = s.PublisherEnabled
		return out, err
	})
	route(m, "GET /v1/releases/{id}", 200, func(r *http.Request) (any, error) {
		out, err := s.Status(r.Context(), bearer(r), r.PathValue("id"))
		out.Worker = s.WorkerEnabled
		out.Publisher = s.PublisherEnabled
		return out, err
	})
	route(m, "PUT /v1/releases/{id}/migration", 202, func(r *http.Request) (any, error) {
		if r.Header.Get("Content-Type") != "application/octet-stream" || r.Header.Get("Content-Encoding") != "" {
			return nil, auth.ErrInvalid
		}
		return s.Migrate(r.Context(), bearer(r), r.PathValue("id"), r.ContentLength, r.Body)
	})
	route(m, "PUT /v1/releases/{id}/source", 202, func(r *http.Request) (any, error) {
		if r.Header.Get("Content-Type") != "application/zip" || r.Header.Get("Content-Encoding") != "" {
			return nil, auth.ErrInvalid
		}
		out, err := s.Upload(r.Context(), bearer(r), r.PathValue("id"), r.ContentLength, r.Body)
		out.Worker = s.WorkerEnabled
		out.Publisher = s.PublisherEnabled
		return out, err
	})
}
