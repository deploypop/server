package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"os"
	"slices"
	"time"
)

// Ownership ties offline DNS observations to one verified claim. Reassigning
// a hostname must never inherit a previous customer's local authorization.
type Ownership struct {
	Challenge, Address string
	VerifiedUntil      time.Time
}
type Resolver interface {
	LookupTXT(context.Context, string) ([]string, error)
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}

func (o Ownership) valid() bool {
	ip, err := netip.ParseAddr(o.Address)
	return err == nil && ip.Is4() && ip.IsGlobalUnicast() && o.Challenge != "" && len(o.Challenge) <= 255 && !o.VerifiedUntil.IsZero()
}

type observation struct {
	App, Challenge, Address string
	Valid                   bool
	Checked                 time.Time
}
type domainState map[string]observation

func (c *Cache) loadDomains() error {
	var records domainState
	b, err := os.ReadFile(c.path + ".domains")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || json.Unmarshal(b, &records) != nil || records == nil {
		return badTable
	}
	c.domains.Store(&records)
	return nil
}
func (c *Cache) domainAllowed(name string, b Binding, now time.Time) bool {
	if s := c.domains.Load(); s != nil {
		if r, ok := (*s)[name]; ok && r.matches(b) {
			return r.Valid
		}
	}
	return now.Before(b.Domain.VerifiedUntil)
}
func (r observation) matches(b Binding) bool {
	return b.Domain != nil && r.App == b.App && r.Challenge == b.Domain.Challenge && r.Address == b.Domain.Address
}

// Confirmation is authoritative. A timeout or SERVFAIL says nothing about
// ownership and must not remove a previously confirmed site.
func verifyOwner(ctx context.Context, dns Resolver, name string, o Ownership) (bool, bool) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	missing := func(err error) bool { var e *net.DNSError; return errors.As(err, &e) && e.IsNotFound }
	txt, err := dns.LookupTXT(ctx, "_deploypop."+name+".")
	if err != nil {
		return false, missing(err)
	}
	if !slices.Contains(txt, o.Challenge) {
		return false, true
	}
	ips, err := dns.LookupNetIP(ctx, "ip", name+".")
	if err != nil {
		return false, missing(err)
	}
	for _, ip := range ips {
		if ip.Unmap().String() != o.Address {
			return false, true
		}
	}
	return len(ips) > 0, true
}

// Refresh never runs on the HTTP path. A new observation is durable before
// it can authorize a lookup. Negative observations survive a gateway reboot.
func (c *Cache) refreshDomains(ctx context.Context, dns Resolver, now time.Time) error {
	t := c.current.Load()
	if t == nil {
		return nil
	}
	before := c.domains.Load()
	after := domainState{}
	changed := false
	for name, list := range t.Routes {
		b := list[len(list)-1]
		if b.Domain == nil {
			continue
		}
		if before != nil {
			if r, ok := (*before)[name]; ok && r.matches(b) {
				after[name] = r
				if now.Before(r.Checked.Add(6*time.Hour)) && !r.Checked.After(now) {
					continue
				}
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		v, known := verifyOwner(ctx, dns, name, *b.Domain)
		if !known {
			continue
		}
		after[name] = observation{b.App, b.Domain.Challenge, b.Domain.Address, v, now}
		changed = true
	}
	if !changed && (before == nil || len(*before) == len(after)) {
		return nil
	}
	data, err := json.Marshal(after)
	if err != nil {
		return err
	}
	if err = persist(c.path+".domains", data); err != nil {
		return err
	}
	c.domains.Store(&after)
	return nil
}
func (c *Cache) WatchDomains(ctx context.Context, dns Resolver) error {
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		if err := c.refreshDomains(ctx, dns, time.Now()); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}
