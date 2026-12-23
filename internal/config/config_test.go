package config

import "testing"

func TestListenAddr(t *testing.T) {
	for _, tc := range []struct{ addr, want string }{
		{"", "127.0.0.1:8080"}, {"[::1]:9090", "[::1]:9090"}, {"127.0.0.1:0", ""}, {"broken", ""},
	} {
		t.Setenv("DEPLOYPOP_LISTEN_ADDR", tc.addr)
		got, err := ListenAddr()
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("%q: got %q, %v", tc.addr, got, err)
		}
	}
}
func TestMissingURL(t *testing.T) {
	t.Setenv("DEPLOYPOP_DATABASE_URL", "")
	if _, err := DatabaseURL(); err == nil {
		t.Fatal("missing database URL was accepted")
	}
}
