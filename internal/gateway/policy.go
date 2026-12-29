package gateway

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The operator signs the COMPLETE set, including an explicit empty set to
// lift previous bans. It is independent of both the publishing DB and key.
type Blocklist struct {
	Suffix     string
	Generation int64
	Apps       []string
}

func (p Blocklist) Signed(k ed25519.PrivateKey) ([]byte, error) {
	if len(k) != ed25519.PrivateKeySize {
		return nil, badTable
	}
	b, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope{b, ed25519.Sign(k, b)})
}
func (c *Cache) blocked(name string, list []Binding) bool {
	p := c.emergency.Load()
	if p == nil {
		return false
	}
	if slices.Contains(p.Apps, name) {
		return true
	}
	for _, b := range list {
		if slices.Contains(p.Apps, b.App) || slices.Contains(p.Apps, b.Owner) {
			return true
		}
	}
	return false
}
func (c *Cache) applyPolicy(data []byte, restore bool) error {
	var msg envelope
	var p Blocklist
	if len(data) > maxTable || len(c.operator) != ed25519.PublicKeySize || json.Unmarshal(data, &msg) != nil ||
		!ed25519.Verify(c.operator, msg.Body, msg.Signature) || json.Unmarshal(msg.Body, &p) != nil ||
		p.Suffix != c.suffix || p.Generation < 1 || p.Apps == nil {
		return badTable
	}
	for _, id := range p.Apps {
		if !appID.MatchString(id) {
			return badTable
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if prior := c.emergency.Load(); prior != nil && p.Generation <= prior.Generation {
		return badTable
	}
	if !restore {
		if err := persist(c.path+".policy", data); err != nil {
			return err
		}
	}
	c.emergency.Store(&p)
	return nil
}
func (c *Cache) EnablePolicy(key ed25519.PublicKey, input string) error {
	if len(key) != ed25519.PublicKeySize || key.Equal(c.key) {
		return badTable
	}
	c.operator = key
	data, err := os.ReadFile(c.path + ".policy")
	if err == nil {
		if err = c.applyPolicy(data, true); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	data, err = os.ReadFile(input)
	if err == nil {
		err = c.applyPolicy(data, false)
	}
	if c.emergency.Load() == nil {
		return err
	}
	return nil
}
func (c *Cache) WatchPolicy(ctx context.Context, input string) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if data, err := os.ReadFile(input); err == nil {
				_ = c.applyPolicy(data, false)
			}
		}
	}
}

// This endpoint is reachable only by the local TLS terminator. It never
// initiates a lookup against the management API or authorizes a trial.
func (c *Cache) CertificatePolicy(api string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if p := c.emergency.Load(); p != nil {
			w.Header().Set("X-Deploypop-Policy-Generation", strconv.FormatInt(p.Generation, 10))
		}
		names := r.URL.Query()["domain"]
		if r.Method == "GET" && r.URL.Path == "/internal/tls" && len(names) == 1 {
			host := names[0]
			if host == api && dnsName.MatchString(api) && !strings.HasSuffix(api, "."+c.suffix) && api != c.suffix {
				w.WriteHeader(204)
				return
			}
			if name, ok := RouteKey(host, c.suffix); ok {
				if t := c.current.Load(); t != nil && !time.Now().Before(t.Issued.Add(-2*time.Second)) {
					list := t.Routes[name]
					if !c.blocked(name, list) {
						for _, b := range list {
							if b.App != "" && (b.Durable || time.Now().Before(b.Until)) && (b.Domain == nil || c.domainAllowed(name, b, time.Now())) {
								w.WriteHeader(204)
								return
							}
						}
					}
				}
			}
		}
		w.WriteHeader(http.StatusForbidden)
	})
}
