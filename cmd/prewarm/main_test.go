package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/deploypop/server/internal/prewarm"
)

func TestRecovery(t *testing.T) {
	p := filepath.Join(t.TempDir(), "worker.json")
	for _, step := range []string{"submitting", "poll"} {
		s := prewarm.State{Status: step, Task: "example", Used: 16}
		if err := persist(p, s); err != nil {
			t.Fatal(err)
		}
		b, e := os.ReadFile(p)
		st, statErr := os.Stat(p)
		var got prewarm.State
		if e != nil || statErr != nil || st.Mode().Perm() != 0600 || json.Unmarshal(b, &got) != nil || got.Status != step || got.Used != 16 || got.Task != s.Task {
			t.Fatal("cannot resume")
		}
	}
}
