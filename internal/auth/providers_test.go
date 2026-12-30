package auth

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

type mockTransport func(*http.Request) (*http.Response, error)

func (m mockTransport) RoundTrip(r *http.Request) (*http.Response, error) { return m(r) }

func TestProviders(t *testing.T) {
	s := &Service{}
	env := map[string]string{"DEPLOYPOP_OAUTH_ORIGIN": "https://site.invalid"}
	get := func(k string) string { return env[k] }
	if err := s.ConfigureOAuth(get); err != nil || len(s.Providers().Clients) != 0 {
		t.Fatal("default must be off")
	}
	for _, name := range []string{"GOOGLE", "GITHUB", "WECHAT"} {
		env["DEPLOYPOP_"+name+"_CLIENT_ID"] = "client"
		if s.ConfigureOAuth(get) == nil {
			t.Fatal("accepted missing secret")
		}
		env["DEPLOYPOP_"+name+"_CLIENT_SECRET"] = "secret"
	}
	if err := s.ConfigureOAuth(get); err != nil {
		t.Fatal(err)
	}
	verifier := strings.Repeat("z", 64)
	responses := map[string]string{
		"oauth2.googleapis.com/token":               `{"access_token":"token"}`,
		"openidconnect.googleapis.com/v1/userinfo":  `{"sub":"sub","email":"test@gmail.com","email_verified":true}`,
		"github.com/login/oauth/access_token":       `{"access_token":"token"}`,
		"api.github.com/user":                       `{"id":123456789012345678}`,
		"api.github.com/user/emails":                `[{"email":"ignore@example.test","primary":true},{"email":"test@example.test","primary":true,"verified":true}]`,
		"api.weixin.qq.com/sns/oauth2/access_token": `{"openid":"open","access_token":"wx"}`,
	}
	s.transport = mockTransport(func(r *http.Request) (*http.Response, error) {
		path := r.URL.Host + r.URL.Path
		body, ok := responses[path]
		if !ok {
			t.Fatal("unexpected endpoint")
		}
		if r.Method == "POST" {
			if r.FormValue("code_verifier") != verifier || !strings.HasPrefix(r.FormValue("redirect_uri"), "https://site.invalid/auth/callback/") || r.FormValue("client_secret") != "secret" {
				t.Fatal("exchange form")
			}
		} else if r.URL.Host == "api.weixin.qq.com" {
			if r.URL.Query().Get("appid") != "client" || r.URL.Query().Get("code") != "code" {
				t.Fatal("wechat form")
			}
		} else if r.Header.Get("Authorization") != "Bearer token" {
			t.Fatal("missing token")
		}
		return &http.Response{Body: io.NopCloser(strings.NewReader(body)), StatusCode: 200}, nil
	})
	for _, tc := range []external{{"google", "client", "sub", "test@gmail.com"}, {"github", "client", "123456789012345678", "test@example.test"}, {"wechat", "client", "open", ""}} {
		got, err := s.identify(t.Context(), Exchange{Provider: tc.provider, Code: "code", Verifier: verifier})
		if err != nil || got != tc {
			t.Fatalf("identity for %s", tc.provider)
		}
	}
	responses["openidconnect.googleapis.com/v1/userinfo"] = `{"sub":"a","email":"old@example.test","email_verified":true}`
	responses["api.github.com/user/emails"] = `[{"email":"u@example.test","primary":true}]`
	for _, name := range []string{"google", "github"} {
		got, err := s.identify(t.Context(), Exchange{Provider: name, Code: "code", Verifier: verifier})
		if err != nil || got.email != "" {
			t.Fatal("untrusted address")
		}
	}
	responses["api.weixin.qq.com/sns/oauth2/access_token"] = `{"errcode":40029}`
	if _, err := s.identify(t.Context(), Exchange{Provider: "wechat", Code: "code", Verifier: verifier}); err == nil {
		t.Fatal("invalid code")
	}
}
