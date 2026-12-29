package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/deploypop/server/internal/build"
)

func TestGoModulesStayInsideMirror(t *testing.T) {
	root, src, deps := t.TempDir(), t.TempDir(), t.TempDir()
	const module = "example.test/public"
	const prefix = module + "/@v/v1.2.3"
	write := func(path string, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	mirror := filepath.Join(root, "go-proxy")
	write(filepath.Join(src, "go.sum"), module+" v1.2.3 h1:sample\n"+module+" v1.2.3/go.mod h1:sample\n../outside v1.2.3 h1:other\n")
	for _, ext := range []string{".zip", ".info", ".mod"} {
		write(filepath.Join(mirror, prefix+ext), ext)
	}
	write(filepath.Join(mirror, "other.test/@v/v1.2.3.zip"), "not requested")
	var res build.Result
	if err := stageGoModules(root, src, deps, &res); err != nil || res.Hits != 1 {
		t.Fatal(err, res.Hits)
	}
	if _, err := os.Stat(filepath.Join(deps, "other.test")); !os.IsNotExist(err) {
		t.Fatal("unexpected module")
	}
	f := filepath.Join(mirror, prefix+".info")
	if err := os.Remove(f); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(src, "go.sum"), f); err != nil {
		t.Fatal(err)
	}
	if stageGoModules(root, src, t.TempDir(), &res) == nil {
		t.Fatal("followed symlink out of mirror")
	}
}
