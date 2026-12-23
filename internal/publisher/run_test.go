package publisher

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/deploypop/server/internal/gateway"
)

func TestProbeChecksIdentityAndResponse(t *testing.T) {
	j := Job{Release: "new", Digest: "expected"}
	for _, tc := range []struct {
		version, image, key string
		status              int
		ok                  bool
	}{
		{"new", "expected", "probe", 200, true},
		{"new", "expected", "", 200, true},
		{"old", "expected", "", 200, false},
		{"new", "other", "", 200, false},
		{"new", "expected", "", 503, false},
	} {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get(gateway.Probe) != tc.key || r.URL.Path != "/" || r.Method != "GET" {
				t.Error("unexpected probe")
			}
			w.Header().Set(gateway.Version, tc.version)
			w.Header().Set(gateway.Image, tc.image)
			w.WriteHeader(tc.status)
		}))
		p := Publisher{Client: srv.Client()}
		ok := p.probe(context.Background(), srv.URL, j, tc.key)
		srv.Close()
		if ok != tc.ok {
			t.Errorf("probe %+v returned %v", tc, ok)
		}
	}
}
