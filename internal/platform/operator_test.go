package platform

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestHandoff(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	r := Request{"next", strings.Repeat("a", 64), 2, map[string]string{}, strings.Repeat("c", 64)}
	items := map[string]map[string]string{}
	for _, role := range roles {
		r.Sources[role] = strings.Repeat("b", 64)
		items[role] = map[string]string{"Source": r.Sources[role]}
	}
	body, _ := json.Marshal(r)
	t.Setenv("DEPLOYPOP_PLATFORM_DIGEST", r.Parent)
	var got bytes.Buffer
	if Plan(bytes.NewReader(body), &got) != nil {
		t.Fatal("valid plan")
	}
	t.Setenv("DEPLOYPOP_PLATFORM_DIGEST", "")
	if Plan(bytes.NewReader(body), &got) == nil {
		t.Fatal("unbound planner")
	}
	manifest, _ := json.Marshal(map[string]any{"version": r.Version, "parent": r.Parent, "generation": r.Generation, "roles": items, "config": r.Config})
	sig := ed25519.Sign(priv, manifest)
	if authorize(pub, manifest, sig, r) != nil {
		t.Fatal("signed plan")
	}
	for _, field := range []string{"version", "generation", "parent", "config", "role", "source"} {
		v := r
		v.Sources = map[string]string{}
		for k, x := range r.Sources {
			v.Sources[k] = x
		}
		switch field {
		case "version":
			v.Version = "other"
		case "generation":
			v.Generation++
		case "parent":
			v.Parent = v.Config
		case "config":
			v.Config = v.Parent
		case "role":
			delete(v.Sources, "api")
		case "source":
			v.Sources["gateway"] = v.Parent
		}
		if authorize(pub, manifest, sig, v) == nil {
			t.Fatal(field)
		}
	}
	sig[0] ^= 1
	if authorize(pub, manifest, sig, r) == nil {
		t.Fatal("forged signature")
	}
}

func TestWriterEpoch(t *testing.T) {
	dir := t.TempDir()
	epoch := strings.Repeat("a", 64)
	if err := os.WriteFile(dir+"/epoch", []byte(epoch), 0600); err != nil {
		t.Fatal(err)
	}
	release, err := fence(dir, "publisher", epoch)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fence(dir, "publisher", epoch); err == nil {
		t.Fatal("concurrent writer")
	}
	release()
	if _, err = fence(dir, "publisher", strings.Repeat("b", 64)); err == nil {
		t.Fatal("stale writer")
	}
}
