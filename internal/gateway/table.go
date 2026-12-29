package gateway

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Freshness limits delivery of new messages, never continued use of a
// previously accepted durable binding.
const Freshness = 5 * time.Minute
const FeedPath = "/internal/routes/v1"
const maxTable = 32 << 20

var badTable = errors.New("invalid routing table")
var digestPattern = regexp.MustCompile("^sha256:[a-f0-9]{64}$")

type Binding struct {
	Route
	Until   time.Time
	Owner   string     `json:",omitempty"`
	Durable bool       `json:",omitempty"`
	Domain  *Ownership `json:",omitempty"`
}
type Table struct {
	Suffix   string
	Revision int64
	Issued   time.Time
	Routes   map[string][]Binding
	Head     string `json:",omitempty"`
	Base     string `json:",omitempty"`
}
type envelope struct{ Body, Signature []byte }

func (t Table) Signed(key ed25519.PrivateKey) ([]byte, error) {
	if len(key) != ed25519.PrivateKeySize {
		return nil, badTable
	}
	b, err := json.Marshal(t)
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope{b, ed25519.Sign(key, b)})
}

// The serving path never waits for the filesystem or a controller.
type Cache struct {
	suffix, path string
	key          ed25519.PublicKey
	current      atomic.Pointer[Table]
	mu           sync.Mutex
	domains      atomic.Pointer[domainState]
	emergency    atomic.Pointer[Blocklist]
	operator     ed25519.PublicKey
}

func OpenCache(suffix, path string, key ed25519.PublicKey) (*Cache, error) {
	dir, err := os.Lstat(filepath.Dir(path))
	if err != nil || !dir.IsDir() || dir.Mode().Perm()&0077 != 0 || !filepath.IsAbs(path) || len(key) != ed25519.PublicKeySize || !dnsName.MatchString(suffix) {
		return nil, badTable
	}
	c := &Cache{suffix: suffix, path: path, key: key}
	if err := c.loadDomains(); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	// An expired table is still a durable lower bound on revisions.
	t, err := c.verify(data)
	if err != nil {
		return nil, err
	}
	c.current.Store(t)
	return c, nil
}

func (c *Cache) verify(data []byte) (*Table, error) {
	var msg envelope
	var t Table
	if len(data) > maxTable || json.Unmarshal(data, &msg) != nil || !ed25519.Verify(c.key, msg.Body, msg.Signature) ||
		json.Unmarshal(msg.Body, &t) != nil || t.Suffix != c.suffix || t.Revision <= 0 || t.Issued.IsZero() || t.Routes == nil {
		return nil, badTable
	}
	if t.Head != "" && !appID.MatchString(t.Head) || t.Base != "" && !appID.MatchString(t.Base) {
		return nil, badTable
	}
	for name, list := range t.Routes {
		if (!appID.MatchString(name) && !ValidLabel(name) && !CustomName(name, t.Suffix)) || len(list) == 0 || len(list) > 2 {
			return nil, badTable
		}
		for i, b := range list {
			ip, err := netip.ParseAddr(b.IP)
			if err != nil || !ip.Is4() || !ip.IsPrivate() || !appID.MatchString(b.Release) || !appID.MatchString(b.Operation) || !digestPattern.MatchString(b.Digest) ||
				b.Durable && (b.App == "" || t.Head == "" || !b.Until.IsZero()) ||
				!b.Durable && (!b.Until.After(t.Issued) || b.Until.After(t.Issued.Add(Freshness))) {
				return nil, badTable
			}
			if (b.Durable && strings.Contains(name, ".")) != (b.Domain != nil) || b.Domain != nil && !b.Domain.valid() {
				return nil, badTable
			}
			if b.App == "" {
				if (t.Head != "" && (!appID.MatchString(b.Owner) || appID.MatchString(name) && name != b.Owner)) || i != 0 || strings.Contains(name, ".") || b.Until.After(t.Issued.Add(16*time.Second)) {
					return nil, badTable
				}
			} else if b.Owner != "" || !appID.MatchString(b.App) || i != len(list)-1 || appID.MatchString(name) && b.App != name {
				return nil, badTable
			}
		}
	}
	return &t, nil
}

func (c *Cache) Install(data []byte, now time.Time) error {
	t, err := c.verify(data)
	if err != nil || t.Issued.After(now.Add(2*time.Second)) || !now.Before(t.Issued.Add(Freshness)) {
		return badTable
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if last := c.current.Load(); last != nil && (t.Revision <= last.Revision || last.Head != "" && (t.Head == "" || t.Base != last.Head)) {
		return badTable
	}
	if err = persist(c.path, data); err != nil {
		return err
	}
	c.current.Store(t)
	return nil
}

func persist(path string, data []byte) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	f, err := os.CreateTemp(dir.Name(), ".routes-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	return dir.Sync()
}

func (c *Cache) at(name string, now time.Time) (Route, error) {
	t := c.current.Load()
	if t != nil && !now.Before(t.Issued.Add(-2*time.Second)) {
		list := t.Routes[name]
		if c.blocked(name, list) {
			return Route{}, badTable
		}
		for _, b := range list {
			if b.Domain != nil && !c.domainAllowed(name, b, now) {
				continue
			}
			if b.Durable || now.Before(b.Until) {
				return b.Route, nil
			}
		}
	}
	return Route{}, errors.New("route unavailable")
}
func (c *Cache) Lookup(probe Lookup) Lookup {
	return func(ctx context.Context, name, key string) (Route, error) {
		if key != "" {
			if len(key) != 52 || strings.Contains(name, ".") || probe == nil {
				return Route{}, badTable
			}
			if c.blocked(name, nil) {
				return Route{}, badTable
			}
			return probe(ctx, name, key)
		}
		return c.at(name, time.Now())
	}
}

func (c *Cache) Checkpoint() string {
	if t := c.current.Load(); t != nil {
		return t.Head
	}
	return ""
}
func (c *Cache) pull(ctx context.Context, client *http.Client) error {
	req, err := http.NewRequestWithContext(ctx, "GET", "http://router"+FeedPath, nil)
	if err != nil {
		return err
	}
	if t := c.current.Load(); t != nil && t.Head != "" {
		req.Header.Set("X-Deploypop-Checkpoint", t.Head)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return badTable
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTable+1))
	if err != nil {
		return err
	}
	return c.Install(data, time.Now())
}

// Each socket is local or a private, authenticated tunnel to an API replica.
func (c *Cache) Run(ctx context.Context, paths []string) {
	clients := make([]*http.Client, len(paths))
	for i, p := range paths {
		clients[i] = socketClient(p)
		defer clients[i].CloseIdleConnections()
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for next := 0; ctx.Err() == nil; {
		for range clients {
			i := next
			next = (next + 1) % len(clients)
			if c.pull(ctx, clients[i]) == nil {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Only keyed publisher probes may consult live controllers.
func Probes(paths []string) Lookup {
	var lookups []Lookup
	for _, p := range paths {
		lookups = append(lookups, Socket(p))
	}
	return func(ctx context.Context, name, key string) (Route, error) {
		if len(key) != 52 {
			return Route{}, badTable
		}
		ctx, cancel := context.WithTimeout(ctx, 1800*time.Millisecond)
		defer cancel()
		results := make(chan Route, len(lookups))
		for _, lookup := range lookups {
			go func() {
				r, err := lookup(ctx, name, key)
				if err != nil {
					r = Route{}
				}
				results <- r
			}()
		}
		for range lookups {
			select {
			case <-ctx.Done():
				return Route{}, ctx.Err()
			case r := <-results:
				if r.IP != "" {
					return r, nil
				}
			}
		}
		return Route{}, badTable
	}
}
