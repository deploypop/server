package prewarm

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

const exampleApp = "11223344-1122-1122-1122-112233445566"
const origin = "https://" + exampleApp + ".apps.example.org"
const cdn = "assets.example.org"

func TestReferences(t *testing.T) {
	h := strings.Repeat("a", 64)
	var page strings.Builder
	for _, p := range []string{"./img/a.webp", "/img/a.webp", "/api/b.webp", "/Login/b.webp", "/.key/c.webp", "../d.webp", "https://elsewhere.invalid/e.webp", "//third.test/f.webp", "/a.html", "/x.webp?token=x", "/a.webp%00.js", "//evil.js", "data:img.webp", "/private/p.webp", "/a.js?x=1"} {
		fmt.Fprintf(&page, `<img src="%s?v=%s">`, p, h)
	}
	fmt.Fprintf(&page, `<script src="s.js?v=%s"></script><link href="./theme.css?v=%s">`, h, h)
	items, e := references([]byte(page.String()))
	if e != nil || !reflect.DeepEqual(items, map[string]string{"img/a.webp": h, "s.js": h, "theme.css": h}) {
		t.Fatal(items, e)
	}
	for i := 0; i <= MaxBatch; i++ {
		fmt.Fprintf(&page, `<img src="p%d.webp?v=%s">`, i, h)
	}
	if _, e := references([]byte(page.String())); e != errBudget {
		t.Fatal("no limit")
	}
	if Valid(exampleApp, origin, "evil.com/?") || Valid(exampleApp, "https://other.apps.example.org", cdn) {
		t.Fatal("invalid binding")
	}
}

type fake struct {
	current           Target
	files             Manifest
	pushes            [][]string
	rows              []Row
	pushErr, quotaErr error
	w                 Worker
	t                 *testing.T
}

func (f *fake) Quota(context.Context, int) error { return f.quotaErr }
func (f *fake) Push(_ context.Context, urls []string) (string, error) {
	f.pushes = append(f.pushes, urls)
	f.rows = nil
	for _, u := range urls {
		f.rows = append(f.rows, Row{"id", u, "overseas", "done"})
	}
	return "id", f.pushErr
}
func (f *fake) Poll(context.Context, string) ([]Row, error) { return f.rows, nil }
func (f *fake) tick() {
	f.t.Helper()
	if e := f.w.Tick(f.t.Context(), time.Now()); e != nil {
		f.t.Fatal(e)
	}
}
func fixture(t *testing.T) *fake {
	f := &fake{t: t, current: Target{App: exampleApp, Site: origin, Release: exampleApp, Ordinal: 1, Digest: "image"}, files: Manifest{"a.webp": "a", "b.webp": "b"}}
	f.w = Worker{App: exampleApp, Site: origin, CDN: cdn, Cloud: f, Current: func(context.Context) (Target, error) { return f.current, nil }, Inspect: func(context.Context, Target, Manifest) (Manifest, error) { return f.files, nil }, Save: func(State) error { return nil }}
	return f
}
func TestIncremental(t *testing.T) {
	f := fixture(t)
	f.tick()
	f.rows[1].Status = "process"
	f.tick()
	if f.w.State.Status != "poll" {
		t.Fatal("partial success")
	}
	f.rows[1].Status = "fail"
	f.tick()
	f.tick()
	f.tick()
	if f.w.State.Status != "done" || len(f.pushes) != 2 || len(f.pushes[1]) != 1 || f.pushes[1][0] != f.pushes[0][1] {
		t.Fatal(f.w.State)
	}
	f.current.Ordinal++
	f.files = Manifest{"a.webp": "new"}
	f.tick()
	f.tick()
	f.current.Ordinal++
	f.tick()
	f.tick()
	if f.w.State.Status != "unchanged" || len(f.pushes) != 3 || len(f.pushes[2]) != 1 {
		t.Fatal("incorrect diff")
	}
	f.current.Ordinal++
	f.files = Manifest{"a.webp": "a", "b.webp": "b"}
	f.tick()
	f.tick()
	if len(f.pushes[3]) != 2 {
		t.Fatal("rollback missing")
	}
}
func TestIndependentFailure(t *testing.T) {
	f := fixture(t)
	f.pushErr = errors.New("lost response")
	f.tick()
	f.tick()
	if len(f.pushes) != 1 || f.w.State.Status != "unknown" {
		t.Fatal("double send")
	}
	f = fixture(t)
	f.quotaErr = errBudget
	f.tick()
	if len(f.pushes) != 0 || f.w.State.Status != "budget" {
		t.Fatal("quota")
	}
	f = fixture(t)
	f.tick()
	f.current.Ordinal++
	f.files = Manifest{"x.js": "x"}
	f.tick()
	if len(f.pushes) != 2 || f.w.State.Baseline != nil {
		t.Fatal("stale success")
	}
	f.w.State.Deadline = time.Now().Add(-time.Second)
	f.tick()
	if f.w.State.Status != "timeout" {
		t.Fatal("timeout")
	}
	f = fixture(t)
	f.current.App = "other"
	if f.w.Tick(t.Context(), time.Now()) == nil || len(f.pushes) != 0 {
		t.Fatal("different app")
	}
	f = fixture(t)
	f.tick()
	f.rows[1] = f.rows[0]
	f.tick()
	if f.w.State.Status != "poll" {
		t.Fatal("duplicate row")
	}
}
