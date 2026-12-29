package gateway

import "testing"

func TestSubdomains(t *testing.T) {
	for _, s := range []string{"hi", "hello", "picnic", "login", "admin", "-invalid", "ends-", "a--b", "1st", "a.b", "Aaa", "name/", "this-is-longer-than-the-length-limit", "中文地址"} {
		if ValidLabel(s) {
			t.Fatal("accepted", s)
		}
	}
	for _, s := range []string{"sunset-pace", "tea", "runner-2"} {
		if got, ok := AppID(s+".apps.example.test", "apps.example.test"); !ok || got != s {
			t.Fatal("rejected", s)
		}
	}
}

func TestCustomNames(t *testing.T) {
	for _, name := range []string{"hello.apps.deploypop.com", "deploypop.com", "api.deploypop.com", "*.example.org", "co.uk", "foo.localhost", "127.0.0.1", "a.example.org:443", "shop.example.org/path", "example.org.", "example..org", "-a.example.org", "github.io", "app.internal"} {
		if CustomName(name, "apps.deploypop.com") {
			t.Fatal(name)
		}
	}
	for _, name := range []string{"example.org", "shop.example.org", "a.b.example.co.uk"} {
		if k, ok := RouteKey(name, "apps.deploypop.com"); !ok || k != name {
			t.Fatal(name)
		}
	}
}
