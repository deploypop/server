package httpapi

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
)

type probe struct {
	err   error
	calls int
}

func (p *probe) Ready(ctx context.Context) error {
	p.calls++
	if _, ok := ctx.Deadline(); !ok {
		panic("unbounded readiness probe")
	}
	return p.err
}

func TestProbes(t *testing.T) {
	db := &probe{err: errors.New("sensitive database detail")}
	h := Handler(db, nil, nil)
	for _, tc := range []struct {
		method, path string
		code, calls  int
		body         string
	}{
		{"GET", "/healthz", 200, 0, "{\"status\":\"ok\"}\n"},
		{"GET", "/readyz", 503, 1, "{\"status\":\"not_ready\"}\n"},
		{"POST", "/readyz", 405, 1, ""},
		{"GET", "/v1/apps", 404, 1, ""},
		{"GET", "/readyz", 200, 2, "{\"status\":\"ready\"}\n"},
	} {
		if tc.calls == 2 {
			db.err = nil
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.code || db.calls != tc.calls {
			t.Errorf("%s got %d, calls %d", tc.path, w.Code, db.calls)
		}
		if tc.body != "" && (w.Body.String() != tc.body || w.Header().Get("Cache-Control") != "no-store") {
			t.Errorf("%s unexpected response %q", tc.path, w.Body.String())
		}
	}
}
