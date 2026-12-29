package gateway

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"log"
	"net/http"
	"net/netip"
	"strings"
	"sync/atomic"
	"time"
)

// Only the trusted route socket receives these samples, never the app or the browser.
type View struct {
	App     string `json:"app"`
	Release string `json:"release"`
	Day     string `json:"day"`
	Device  string `json:"device"`
	Slot    uint16 `json:"slot"`
}

const MaxViews = 128

var hongKong = time.FixedZone("HKT", 8*3600)

type Counter struct {
	key     [32]byte
	queue   chan View
	dropped atomic.Uint64
}

func NewCounter() *Counter {
	c := &Counter{queue: make(chan View, 1024)}
	rand.Read(c.key[:])
	return c
}

func navigation(r *http.Request, res *http.Response) bool {
	if r.Method != "GET" || res.StatusCode != 200 || res.ContentLength == 0 || res.Header.Get("Content-Disposition") != "" {
		return false
	}
	mime, _, _ := strings.Cut(res.Header.Get("Content-Type"), ";")
	if !strings.EqualFold(strings.TrimSpace(mime), "text/html") {
		return false
	}
	// Only top-level browser navigation. Platform checks use anonymous server-side
	// GETs, not the browser's request headers. Exclude resource fetches and previews.
	if r.Header.Get("Sec-Fetch-Dest") != "document" || r.Header.Get("Sec-Fetch-Mode") != "navigate" {
		return false
	}
	if r.Header.Get("Purpose") != "" || r.Header.Get("Sec-Purpose") != "" || r.Header.Get("X-Moz") != "" {
		return false
	}
	ua := strings.ToLower(r.UserAgent())
	if ua == "node" || ua == "" || len(ua) > 1024 {
		return false
	}
	for _, s := range []string{"bot", "spider", "crawler", "preview", "headless", "facebookexternalhit", "slurp", "lighthouse", "curl/", "wget/", "node-fetch", "undici"} {
		if strings.Contains(ua, s) {
			return false
		}
	}
	return true
}

func (c *Counter) record(r *http.Request, dest Route, now time.Time) {
	ua := strings.ToLower(r.UserAgent())
	device := "other"
	switch {
	case strings.Contains(ua, "mobile"), strings.Contains(ua, "android"), strings.Contains(ua, "ipad"), strings.Contains(ua, "iphone"), strings.Contains(ua, "tablet"):
		device = "mobile"
	case strings.Contains(ua, "windows"), strings.Contains(ua, "macintosh"), strings.Contains(ua, "linux"), strings.Contains(ua, "cros"):
		device = "desktop"
	}
	// Caddy owns X-Forwarded-For on the private listener. Ignore any earlier hops.
	hops := r.Header.Get("X-Forwarded-For")
	addr, err := netip.ParseAddr(strings.TrimSpace(hops[strings.LastIndexByte(hops, ',')+1:]))
	if err != nil {
		remote, _ := netip.ParseAddrPort(r.RemoteAddr)
		addr = remote.Addr()
	}
	day := now.In(hongKong).Format(time.DateOnly)
	h := hmac.New(sha256.New, c.key[:])
	h.Write([]byte(dest.App + "|" + day + "|" + addr.Unmap().String() + "|" + ua))
	// A single bit position, scoped to one app and local day. No individual log.
	v := View{App: dest.App, Release: dest.Release, Day: day, Device: device, Slot: binary.BigEndian.Uint16(h.Sum(nil))}
	select {
	case c.queue <- v:
	default:
		c.dropped.Add(1)
	}
}

// Run uses one bounded worker. Never retry an ambiguous write or delay a visitor.
func (c *Counter) Run(ctx context.Context, path string) {
	client := socketClient(path)
	defer client.CloseIdleConnections()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	batch := make([]View, 0, MaxViews)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		data, _ := json.Marshal(batch)
		resp, err := client.Post("http://router/views", "application/json", bytes.NewReader(data))
		if err != nil || resp.StatusCode != http.StatusNoContent {
			c.dropped.Add(uint64(len(batch)))
		}
		if resp != nil {
			resp.Body.Close()
		}
		batch = batch[:0]
	}
	for {
		select {
		case <-ctx.Done():
			// The HTTP server has drained. Give the final queued batches a
			// bounded chance to reach the socket without retrying failed writes.
			until := time.Now().Add(2 * time.Second)
			for len(c.queue) > 0 && time.Now().Before(until) {
				batch = append(batch, <-c.queue)
				if len(batch) == MaxViews {
					flush()
				}
			}
			flush()
			if n := c.dropped.Load() + uint64(len(c.queue)); n > 0 {
				log.Printf("analytics: dropped %d views at shutdown", n)
			}
			return
		case v := <-c.queue:
			batch = append(batch, v)
			if len(batch) == MaxViews {
				flush()
			}
		case <-tick.C:
			flush()
			if n := c.dropped.Swap(0); n > 0 {
				log.Printf("analytics: dropped %d views", n)
			}
		}
	}
}
