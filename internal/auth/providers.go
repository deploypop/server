package auth

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type provider struct{ id, secret string }
type Providers struct {
	Origin  string            `json:"origin"`
	Clients map[string]string `json:"clients"`
}

func (s *Service) ConfigureOAuth(env func(string) string) error {
	origin := strings.TrimSpace(env("DEPLOYPOP_OAUTH_ORIGIN"))
	clients := map[string]provider{}
	for _, name := range []string{"google", "github", "wechat"} {
		prefix := "DEPLOYPOP_" + strings.ToUpper(name)
		id, secret := env(prefix+"_CLIENT_ID"), env(prefix+"_CLIENT_SECRET")
		if id == "" && secret == "" {
			continue
		}
		u, err := url.Parse(origin)
		if s.pilot != "" || err != nil || u.Scheme != "https" || u.Hostname() == "" || origin != "https://"+u.Host || id == "" || secret == "" || strings.TrimSpace(id) != id || strings.TrimSpace(secret) != secret {
			return errors.New("OAuth requires non-pilot mode, an HTTPS origin and complete client credentials")
		}
		clients[name] = provider{id, secret}
	}
	s.origin, s.providers = origin, clients
	return nil
}

func (s *Service) Providers() Providers {
	out := Providers{s.origin, map[string]string{}}
	for name, c := range s.providers {
		out.Clients[name] = c.id
	}
	return out
}

type Exchange struct {
	Provider string `json:"provider"`
	Code     string `json:"code"`
	Verifier string `json:"verifier"`
	Link     bool   `json:"link,omitempty"`
}

type external struct{ provider, client, subject, email string }

var pkcePattern = regexp.MustCompile("^[A-Za-z0-9._~-]{43,128}$")

// Fixed destinations only. Never return request URLs, provider bodies or tokens to callers.
func (s *Service) providerJSON(ctx context.Context, endpoint string, form url.Values, bearer string, out any) error {
	method := http.MethodGet
	var body io.Reader
	if form != nil {
		method = http.MethodPost
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return ErrUnavailable
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "DeployPop")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	client := http.Client{Transport: s.transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return ErrUnavailable
	}
	defer res.Body.Close()
	if res.StatusCode == 429 || res.StatusCode >= 500 {
		return ErrUnavailable
	}
	if res.StatusCode != 200 {
		return ErrDenied
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil || json.Unmarshal(b, out) != nil {
		return ErrUnavailable
	}
	return nil
}

func (s *Service) identify(ctx context.Context, in Exchange) (external, error) {
	c, ok := s.providers[in.Provider]
	if !ok || len(in.Code) == 0 || len(in.Code) > 1500 || !pkcePattern.MatchString(in.Verifier) {
		return external{}, ErrInvalid
	}
	who := external{provider: in.Provider, client: c.id}
	ctx, cancel := context.WithTimeout(ctx, 14*time.Second)
	defer cancel()
	var tok struct {
		Access string `json:"access_token"`
		OpenID string `json:"openid"`
		Err    int    `json:"errcode"`
		Error  string `json:"error"`
	}
	form := url.Values{"code": {in.Code}, "grant_type": {"authorization_code"}}
	if in.Provider == "wechat" {
		form.Set("appid", c.id)
		form.Set("secret", c.secret)
		if err := s.providerJSON(ctx, "https://api.weixin.qq.com/sns/oauth2/access_token?"+form.Encode(), nil, "", &tok); err != nil {
			return who, err
		}
		if tok.Err != 0 || tok.Access == "" || tok.OpenID == "" || len(tok.OpenID) > 255 {
			return who, ErrDenied
		}
		who.subject = tok.OpenID
		return who, nil
	}
	form.Set("client_id", c.id)
	form.Set("client_secret", c.secret)
	form.Set("redirect_uri", s.origin+"/auth/callback/"+in.Provider)
	form.Set("code_verifier", in.Verifier)
	endpoint := "https://oauth2.googleapis.com/token"
	if in.Provider == "github" {
		endpoint = "https://github.com/login/oauth/access_token"
	}
	if err := s.providerJSON(ctx, endpoint, form, "", &tok); err != nil {
		return who, err
	}
	if tok.Access == "" || tok.Error != "" {
		return who, ErrDenied
	}
	if in.Provider == "google" {
		// Read UserInfo directly with this exchange's access token. No browser-supplied claims.
		var profile struct {
			Sub, Email, HD string
			Verified       bool `json:"email_verified"`
		}
		if err := s.providerJSON(ctx, "https://openidconnect.googleapis.com/v1/userinfo", nil, tok.Access, &profile); err != nil {
			return who, err
		}
		if profile.Sub == "" || len(profile.Sub) > 255 {
			return who, ErrDenied
		}
		who.subject = profile.Sub
		if profile.Verified && (profile.HD != "" || strings.HasSuffix(strings.ToLower(profile.Email), "@gmail.com")) {
			who.email, _ = address(profile.Email)
		}
	} else {
		var user struct{ ID int64 }
		if err := s.providerJSON(ctx, "https://api.github.com/user", nil, tok.Access, &user); err != nil {
			return who, err
		}
		if user.ID <= 0 {
			return who, ErrDenied
		}
		who.subject = strconv.FormatInt(user.ID, 10)
		var emails []struct {
			Email             string
			Primary, Verified bool
		}
		if s.providerJSON(ctx, "https://api.github.com/user/emails", nil, tok.Access, &emails) == nil {
			for _, e := range emails {
				if e.Primary && e.Verified {
					who.email, _ = address(e.Email)
					break
				}
			}
		}
	}
	return who, nil
}
