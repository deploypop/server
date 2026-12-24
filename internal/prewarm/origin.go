// Package prewarm runs independently of the deployment transaction.
package prewarm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/deploypop/server/internal/gateway"
	"github.com/deploypop/server/internal/publisher"
	"github.com/tdewolff/parse/v2"
	"github.com/tdewolff/parse/v2/html"
)

const MaxBatch = 20
const maxBytes = 512 << 10

var errOrigin = errors.New("unverified public resource")
var errBudget = errors.New("prewarm budget exceeded")
var asset = regexp.MustCompile(`^(?:[a-zA-Z0-9_-][a-zA-Z0-9_.-]*/)*[a-zA-Z0-9_-][a-zA-Z0-9_.-]*\.(?:webp|css|js)\?v=[a-f0-9]{64}$`)
var reserved = regexp.MustCompile(`(?i)(^|/)(api|admin|auth|login|private|node_modules|uploads|data)(/|$)`)
var domain = regexp.MustCompile(`^([a-z0-9][a-z0-9-]{0,61}[a-z0-9]\.)+[a-z]{2,24}$`)
var id = regexp.MustCompile(`^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)

func Valid(app, site, cdn string) bool {
	u, e := url.Parse(site)
	return e == nil && id.MatchString(app) && domain.MatchString(cdn) && domain.MatchString(u.Host) && strings.HasPrefix(u.Host, app+".") && u.Host != cdn && site == "https://"+u.Host
}

// Only direct, already-versioned references on the public entry page.
// Restrict the pilot to extensions explicitly covered by the CDN policy.
func references(page []byte) (map[string]string, error) {
	in := parse.NewInputBytes(bytes.Clone(page))
	defer in.Restore()
	l := html.NewLexer(in)
	items := make(map[string]string)
	var tag string
	for {
		typ, _ := l.Next()
		switch typ {
		case html.ErrorToken:
			return items, nil
		case html.StartTagToken:
			tag = strings.ToLower(string(l.Text()))
			if tag == "base" {
				return nil, errOrigin
			}
		case html.AttributeToken:
			key := strings.ToLower(string(l.AttrKey()))
			if !(key == "src" && (tag == "img" || tag == "script" || tag == "source") || key == "href" && tag == "link" || key == "poster" && tag == "video") {
				continue
			}
			v := strings.Trim(string(l.AttrVal()), "'\"")
			v, _, _ = strings.Cut(v, "#")
			if strings.HasPrefix(v, "./") {
				v = v[2:]
			} else {
				v = strings.TrimPrefix(v, "/")
			}
			if len(v) > 512 || !asset.MatchString(v) || reserved.MatchString(v) {
				continue
			}
			name, h, _ := strings.Cut(v, "?v=")
			if prev := items[name]; prev != "" && prev != h {
				return nil, errOrigin
			}
			items[name] = h
			if len(items) > MaxBatch {
				return nil, errBudget
			}
		}
	}
}

type Target = publisher.WarmTarget
type Manifest map[string]string

func read(ctx context.Context, c *http.Client, t Target, path, hash string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", t.Site+"/"+path, nil)
	if err != nil {
		return nil, errOrigin
	}
	req.Header.Set("Accept-Encoding", "identity")
	r, err := c.Do(req)
	if err != nil {
		return nil, errOrigin
	}
	defer r.Body.Close()
	h := r.Header
	if r.StatusCode != 200 || h.Get(gateway.Version) != t.Release || h.Get(gateway.Image) != t.Digest || h.Get("X-Deploypop-Assets") != "1" || len(h.Values("Set-Cookie")) > 0 {
		return nil, errOrigin
	}
	if hash != "" && (h.Get("ETag") != "\""+hash+"\"" || h.Get("Cache-Control") != "public, max-age=31536000, immutable") {
		return nil, errOrigin
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if int64(len(b)) > limit {
		return nil, errBudget
	}
	if err != nil || hash != "" && fmt.Sprintf("%x", sha256.Sum256(b)) != hash {
		return nil, errOrigin
	}
	return b, nil
}

func Inspect(ctx context.Context, t Target, prev Manifest) (Manifest, error) {
	c := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer c.CloseIdleConnections()
	page, err := read(ctx, c, t, "", "", 1<<20)
	if err != nil {
		return nil, err
	}
	items, err := references(page)
	if err != nil {
		return nil, err
	}
	left := int64(maxBytes)
	for k, h := range items {
		if prev[k] == h {
			continue
		}
		b, err := read(ctx, c, t, k+"?v="+h, h, left)
		if err != nil {
			return nil, err
		}
		left -= int64(len(b))
	}
	return items, nil
}
