package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/deploypop/server/internal/auth"
	"github.com/deploypop/server/internal/publish"
)

type Readiness interface{ Ready(context.Context) error }

func Handler(db Readiness, service *auth.Service, uploads *publish.Service) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		status(w, http.StatusOK, "ok")
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if db.Ready(ctx) != nil {
			status(w, http.StatusServiceUnavailable, "not_ready")
			return
		}
		status(w, http.StatusOK, "ready")
	})
	if service != nil {
		register(mux, service)
	}
	if uploads != nil {
		registerUpload(mux, uploads)
	}
	return mux
}

func status(w http.ResponseWriter, code int, value string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"status": value})
}
