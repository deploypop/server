package main

import "testing"

func TestModuleProxy(t *testing.T) {
	const mirror = "https://mirror.example.invalid"
	for _, tc := range []struct {
		profile, configured string
		platform            bool
		want                string
	}{
		{hostedProfile, "", false, ""},
		{"false", "", false, ""},
		{"true", "", false, "https://proxy.golang.org"},
		{"true", "", true, ""},
		{"true", mirror, true, mirror},
		{"true", mirror, false, mirror},
		{"false", mirror, false, mirror},
	} {
		got, err := moduleProxy(tc.profile, tc.configured, tc.platform)
		if err != nil || got != tc.want {
			t.Fatalf("%+v: got %q, %v", tc, got, err)
		}
	}
	for _, bad := range []string{"", "null", "1", "{}", "true false"} {
		if _, err := moduleProxy(bad, "", false); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}
