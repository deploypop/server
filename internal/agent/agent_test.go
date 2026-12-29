package agent

import (
	"archive/tar"
	"bytes"
	"crypto/sha512"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSandbox(t *testing.T) {
	_, args := sandbox()
	cmd := strings.Join(args, " ")
	for _, flag := range []string{"--runtime=runsc", "--network=none", "--read-only", "--cap-drop=ALL", "--user=1000:1000", "--security-opt=no-new-privileges", "--memory=4g", "--pids-limit=256", "--cpus=1.5"} {
		if !strings.Contains(cmd, flag) {
			t.Error(flag)
		}
	}
	if strings.Contains(cmd, "docker.sock") || strings.Contains(cmd, "--privileged") {
		t.Fatal("unexpected supervisor access")
	}
}

func TestSanitize(t *testing.T) {
	for _, test := range []struct {
		name string
		typ  byte
		ok   bool
	}{
		{"./assets/app.js", tar.TypeReg, true}, {"../outside", tar.TypeReg, false},
		{"/absolute", tar.TypeReg, false}, {"index.html", tar.TypeReg, false},
		{"link", tar.TypeSymlink, false}, {"device", tar.TypeChar, false}, {"pipe", tar.TypeFifo, false},
	} {
		var in, out bytes.Buffer
		w := tar.NewWriter(&in)
		for _, h := range []*tar.Header{{Name: "index.html", Typeflag: tar.TypeReg, Uid: 42, Mode: 07777}, {Name: test.name, Typeflag: test.typ}} {
			if err := w.WriteHeader(h); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		err := sanitize(&in, &out, "static", true)
		if (err == nil) != test.ok {
			t.Errorf("%q: %v", test.name, err)
		}
		if test.ok {
			h, err := tar.NewReader(&out).Next()
			if err != nil || h.Name != "app/index.html" || h.Uid != 0 || h.Mode != 0755 {
				t.Fatal("unsafe output metadata")
			}
		}
	}
}

func TestPublicPackages(t *testing.T) {
	for _, p := range []string{"@vitejs/plugin-react/-/plugin-react-1.0.0.tgz", "react/-/react-18.3.1.tgz"} {
		if !tarball.MatchString(p) {
			t.Fatal(p)
		}
	}
	for _, p := range []string{"https://example.invalid/x.tgz", "../pkg/-/x.tgz", "x/-/x.tgz?token=bad", "//example.invalid", "file:../x"} {
		if tarball.MatchString(p) || packageName.MatchString(p) {
			t.Fatal(p)
		}
	}
	data := []byte("test tarball")
	sum := sha512.Sum512(data)
	key := hex.EncodeToString(sum[:])
	if !verified(data, key) || verified([]byte("different"), key) {
		t.Fatal("cache integrity")
	}
	if supports([]any{"darwin"}, "linux") || supports([]any{"!linux"}, "linux") || !supports([]any{"x64"}, "x64") {
		t.Fatal("platform selection")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "package-lock.json"), []byte(`{"packages":{"node_modules/test":{"resolved":"file:../test"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if (Agent{Root: root}).dependencies(t.Context(), root, root, nil) == nil {
		t.Fatal("local dependency accepted")
	}
}

func TestTrimPool(t *testing.T) {
	pool := t.TempDir()
	for _, name := range []string{strings.Repeat("a", 128), strings.Repeat("b", 128), "README"} {
		if err := os.WriteFile(filepath.Join(pool, name), []byte("abc"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := trimPool(pool, 3); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(pool)
	if err != nil || len(entries) != 2 {
		t.Fatal("wrong eviction count")
	}
	if _, err := os.Stat(filepath.Join(pool, "README")); err != nil {
		t.Fatal(err)
	}
}

func TestGoOnlyExecutable(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode int64
		ok   bool
	}{{"server", 0755, true}, {"server", 0644, false}, {"other", 0755, false}} {
		var in, out bytes.Buffer
		w := tar.NewWriter(&in)
		if err := w.WriteHeader(&tar.Header{Name: tc.name, Size: 1, Mode: tc.mode}); err != nil {
			t.Fatal(err)
		}
		w.Write([]byte("x"))
		w.Close()
		err := sanitize(&in, &out, "go", true)
		if (err == nil) != tc.ok {
			t.Fatal(tc, err)
		}
		if tc.ok {
			r := tar.NewReader(&out)
			h, err := r.Next()
			if err != nil || h.Name != "app/server" || h.Mode != 0755 {
				t.Fatal("missing binary")
			}
			if h, _ = r.Next(); h != nil {
				t.Fatal("unexpected files")
			}
		}
	}
}
