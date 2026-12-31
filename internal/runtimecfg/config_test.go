package runtimecfg

import (
	"os"
	"strings"
	"testing"
)

func TestSettings(t *testing.T) {
	for _, n := range []string{"PATH", "NODE_OPTIONS", "NPM_CONFIG_PREFIX", "LD_PRELOAD", "VITE_KEY", "PORT", "DEPLOYPOP_TOKEN", "HTTPS_PROXY", "A B", "X=Y", "1X", "BASH_ENV"} {
		if (Values{n: "demo"}).Valid() {
			t.Fatal(n)
		}
	}
	for _, v := range []string{"", "x\ny", "x\x00y", strings.Repeat("a", 4097)} {
		if (Values{"A": v}).Valid() {
			t.Fatal("invalid value accepted")
		}
	}
	path := t.TempDir() + "/k"
	if os.WriteFile(path, []byte(strings.Repeat("ab", 32)), 0600) != nil {
		t.Fatal("fixture")
	}
	k, e := Load(path)
	if e != nil {
		t.Fatal(e)
	}
	b, e := k.Seal("service", "release", Values{"YES_TOKEN": "example"})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = k.Open("service", "other", b); e == nil {
		t.Fatal("foreign release")
	}
	if _, e = k.Open("other", "release", b); e == nil {
		t.Fatal("foreign service")
	}
	if os.Chmod(path, 0644) != nil {
		t.Fatal("fixture")
	}
	if _, e = Load(path); e == nil {
		t.Fatal("loose permissions")
	}
}

func TestProfile(t *testing.T) {
	original := hosted
	defer func() { hosted = original }()
	hosted = "false"
	if k, on, e := Profile("", ""); k != nil || on || e != nil {
		t.Fatal("self-hosted default")
	}
	if _, _, e := Profile("", "yes"); e == nil {
		t.Fatal("invalid setting")
	}
	hosted = "true"
	if _, _, e := Profile("/other", ""); e == nil {
		t.Fatal("unexpected override")
	}
	if _, _, e := Profile("", "0"); e == nil {
		t.Fatal("unexpected override")
	}
	hosted = "null"
	if _, _, e := Profile("", ""); e == nil {
		t.Fatal("unknown profile")
	}
}
