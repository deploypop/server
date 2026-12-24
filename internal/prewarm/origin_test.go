package prewarm

import (
	"crypto/sha256"
	"fmt"
	"github.com/deploypop/server/internal/gateway"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPublicContent(t *testing.T) {
	h := fmt.Sprintf("%x", sha256.Sum256([]byte("plant")))
	target := Target{Release: exampleApp, Digest: "img"}
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(gateway.Version, target.Release)
		w.Header().Set(gateway.Image, target.Digest)
		w.Header().Set("X-Deploypop-Assets", "1")
		w.Header().Set("ETag", `"`+h+`"`)
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		switch r.URL.Path {
		case "/private":
			w.Header().Set("Cache-Control", "no-store")
		case "/cookie":
			w.Header().Set("Set-Cookie", "session=sample")
		case "/other":
			w.Header().Set(gateway.Version, "old")
		case "/wrong":
			fmt.Fprint(w, "wrong")
			return
		}
		fmt.Fprint(w, "plant")
	}))
	defer s.Close()
	target.Site = s.URL
	for _, p := range []string{"ok", "private", "other", "cookie", "wrong"} {
		_, e := read(t.Context(), s.Client(), target, p, h, 5)
		if (e == nil) != (p == "ok") {
			t.Fatal(p, e)
		}
	}
	if _, e := read(t.Context(), s.Client(), target, "ok", h, 4); e != errBudget {
		t.Fatal("byte limit")
	}
}
