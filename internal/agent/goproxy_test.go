package agent

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/deploypop/server/internal/build"
	"golang.org/x/mod/sumdb/dirhash"
)

func TestGoProxy(t *testing.T) {
	src := t.TempDir()
	write := func(name, data string) {
		if err := os.WriteFile(filepath.Join(src, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const dep = "example.org/Test"
	const ver = "v1.2.3"
	const project = "module example.org/demo\n\ngo 1.26\nrequire " + dep + " " + ver + "\n"
	mod := "module " + dep + "\n"
	file := dep + "@" + ver + "/main.go"
	data := "package hello\n"
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	w, _ := z.Create(file)
	io.WriteString(w, data)
	if z.Close() != nil {
		t.Fatal("zip")
	}
	sum := func(name, text string) string {
		hash, err := dirhash.Hash1([]string{name}, func(string) (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(text)), nil })
		if err != nil {
			t.Fatal(err)
		}
		return hash
	}
	lock := fmt.Sprintf("%s %s %s\n%s %s/go.mod %s\n", dep, ver, sum(file, data), dep, ver, sum("go.mod", mod))
	write("go.mod", project)
	write("go.sum", lock)
	var requests atomic.Int32
	var mode atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != "GET" || !strings.HasPrefix(r.URL.Path, "/mirror/example.org/!test/@v/v1.2.3.") {
			t.Error(r.URL.Path)
			w.WriteHeader(400)
			return
		}
		switch mode.Load() {
		case 1:
			http.Redirect(w, r, "/other", 302)
			return
		case 2:
			w.Header().Set("Content-Length", "300000000")
			return
		}
		switch filepath.Ext(r.URL.Path) {
		case ".info":
			fmt.Fprint(w, `{"Version":"v1.2.3"}`)
		case ".mod":
			io.WriteString(w, mod)
		case ".zip":
			w.Write(buf.Bytes())
		}
	}))
	defer proxy.Close()
	a := Agent{Root: t.TempDir(), GoProxy: proxy.URL + "/mirror"}
	var result build.Result
	stage := func() error { return a.goDependencies(t.Context(), src, t.TempDir(), &result) }
	if err := stage(); err != nil || result.Downloads != 1 || requests.Load() != 3 {
		t.Fatal("cold", err, result)
	}
	entries, err := os.ReadDir(filepath.Join(a.Root, "go-cache"))
	if err != nil || len(entries) != 3 {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(a.Root, "go-cache", entries[0].Name()), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = stage(); err != nil || requests.Load() != 4 {
		t.Fatal("repair", err)
	}
	root := a.Root
	a.Root = t.TempDir()
	write("go.sum", strings.Replace(lock, sum(file, data), sum(file, "wrong"), 1))
	if stage() == nil {
		t.Fatal("mismatched zip")
	}
	write("go.sum", strings.Replace(lock, sum("go.mod", mod), sum("go.mod", "wrong"), 1))
	if stage() == nil {
		t.Fatal("mismatched mod")
	}
	write("go.sum", lock)
	for _, v := range []int32{1, 2} {
		mode.Store(v)
		before := requests.Load()
		if stage() == nil || requests.Load() != before+1 {
			t.Fatal("redirect or size", v)
		}
	}
	before := requests.Load()
	write("go.sum", "")
	if stage() == nil || requests.Load() != before {
		t.Fatal("missing lock")
	}
	write("go.sum", lock)
	write("go.mod", project+"replace "+dep+" => ../private\n")
	if stage() == nil || requests.Load() != before {
		t.Fatal("local replacement")
	}
	write("go.mod", project)
	proxy.Close()
	if stage() == nil {
		t.Fatal("cold cache without proxy")
	}
	a.Root = root
	if err = stage(); err != nil || result.Hits != 1 {
		t.Fatal("warm offline", err)
	}
}

func TestOperatorControls(t *testing.T) {
	for _, value := range []string{"direct", "http://example.org", "https://x@proxy.example", "https://example.org?proxy=bad", "file:///tmp"} {
		if validProxy(value) {
			t.Fatal("unsafe proxy")
		}
	}
	if _, err := (Agent{}).Platform(t.Context(), "other", strings.NewReader("")); err == nil {
		t.Fatal("unknown role")
	}
}
