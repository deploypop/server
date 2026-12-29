package build

import (
	"archive/zip"
	"bytes"
	"testing"
)

func TestEmbeddedPlugins(t *testing.T) {
	seen := map[string]bool{}
	for _, item := range []struct{ runtime, kind, entry string }{
		{"static", "static", "index.html"}, {"vite", "static", "index.html"}, {"node", "web", "package.json"}, {"go", "web", "server"},
	} {
		p, ok := PluginFor(item.runtime)
		if !ok || p.Kind != item.kind || p.Entry != item.entry || len(p.Revision) != 64 || seen[p.Revision] || p.Storage != (item.runtime == "node") {
			t.Fatal(item.runtime)
		}
		seen[p.Revision] = true
		p.Start[0] = "changed"
		other, _ := PluginFor(item.runtime)
		if other.Start[0] == "changed" {
			t.Fatal("mutable catalog")
		}
	}
	if _, ok := PluginFor("unknown"); ok {
		t.Fatal("unexpected fallback")
	}
}
func TestGoSources(t *testing.T) {
	for _, v := range []struct {
		entry, file string
		ok          bool
	}{
		{"", "main.go", true}, {"", "cmd/api/main.go", false}, {"cmd/api\n", "cmd/api/main.go", true},
		{"cmd/../api", "api/main.go", false}, {"-o", "main.go", false}, {"cmd/api;ls", "main.go", false},
		{"cmd/api", "cmd/other/main.go", false},
	} {
		var data bytes.Buffer
		z := zip.NewWriter(&data)
		for _, name := range []string{"go.mod", v.file} {
			if _, err := z.Create(name); err != nil {
				t.Fatal(err)
			}
		}
		if v.entry != "" {
			f, err := z.Create(GoTarget)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = f.Write([]byte(v.entry)); err != nil {
				t.Fatal(err)
			}
		}
		if err := z.Close(); err != nil {
			t.Fatal(err)
		}
		if err := ValidateZIP(bytes.NewReader(data.Bytes()), int64(data.Len()), "go"); (err == nil) != v.ok {
			t.Error(v, err)
		}
	}
}
