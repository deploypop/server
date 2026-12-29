package publish

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestSourceMirror(t *testing.T) {
	private := func() string {
		d := t.TempDir()
		if err := os.Chmod(d, 0700); err != nil {
			t.Fatal(err)
		}
		return d
	}
	s := &Service{root: private()}
	if s.WithSourceMirror(s.root) == nil {
		t.Fatal("same directory")
	}
	if err := s.WithSourceMirror(private()); err != nil {
		t.Fatal(err)
	}
	data := []byte("verified input")
	c := claim{name: "abcdefghijklmnopqrstuvwxyz.zip", Release: Release{SHA: fmt.Sprintf("%x", sha256.Sum256(data)), Bytes: int64(len(data))}}
	write := func(dir string, b []byte) {
		if err := os.WriteFile(filepath.Join(dir, c.name), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(s.root, data)
	if err := s.replicate(c); err != nil {
		t.Fatal(err)
	}
	if s.replicate(c) == nil {
		t.Fatal("overwrote immutable copy")
	}
	write(s.root, []byte("bad"))
	if b, err := s.source(c.name, c.SHA); err != nil || string(b) != string(data) {
		t.Fatal("no verified fallback", err)
	}
	write(s.mirror, []byte("bad"))
	if _, err := s.source(c.name, c.SHA); err == nil {
		t.Fatal("corrupt data accepted")
	}
	if err := os.Rename(s.mirror, s.mirror+".old"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(s.mirror + ".old") })
	if err := os.Mkdir(s.mirror, 0700); err != nil {
		t.Fatal(err)
	}
	c.name = "bcdefghijklmnopqrstuvwxyza.zip"
	write(s.root, data)
	if s.replicate(c) == nil {
		t.Fatal("replaced store accepted")
	}
}

func TestSourceObjectNameIsLiteral(t *testing.T) {
	const stem = "abcdefghijklmnopqrstuvwxyz"
	if !objectName.MatchString(stem + ".zip") {
		t.Fatal("valid source rejected")
	}
	for _, suffix := range []string{"/zip", "Xzip", ".zip.tmp", ".zip/other"} {
		if objectName.MatchString(stem + suffix) {
			t.Fatal("unexpected source or cleanup candidate", suffix)
		}
	}
}
