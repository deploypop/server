package main

import (
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/deploypop/server/internal/gateway"
)

var hostname = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)

// edgePolicy runs only on the private worker listener. Wildcard DNS alone
// must never authorize certificate issuance. Reuse the gateway's live route.
func edgePolicy(worker http.Handler, api, suffix string, lookup gateway.Lookup) (http.Handler, error) {
	if !hostname.MatchString(api) || !hostname.MatchString(suffix) || api == suffix || strings.HasSuffix(api, "."+suffix) || len(api) > 253 || len(suffix) > 216 {
		return nil, errors.New("invalid public API host or application suffix")
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/tls" {
			worker.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		names := r.URL.Query()["domain"]
		if r.Method == http.MethodGet && len(names) == 1 {
			if names[0] == api {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if id, ok := gateway.RouteKey(names[0], suffix); ok {
				if _, err := lookup(r.Context(), id, ""); err == nil {
					w.WriteHeader(http.StatusNoContent)
					return
				}
			}
		}
		w.WriteHeader(http.StatusForbidden)
	}), nil
}
