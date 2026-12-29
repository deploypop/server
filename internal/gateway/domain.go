package gateway

import (
	"golang.org/x/net/publicsuffix"
	"regexp"
	"strings"
)

var dnsName = regexp.MustCompile("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?([.][a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$")

// Leave space for the ownership record. Exclude public suffixes, private
// network names, and the whole registrable zone containing the platform.
func CustomName(name, suffix string) bool {
	if len(name) > 241 || !dnsName.MatchString(name) {
		return false
	}
	tld := name[strings.LastIndexByte(name, '.')+1:]
	if _, icann := publicsuffix.PublicSuffix(tld); !icann {
		return false
	}
	if _, err := publicsuffix.EffectiveTLDPlusOne(name); err != nil {
		return false
	}
	root, err := publicsuffix.EffectiveTLDPlusOne(suffix)
	if err != nil {
		root = suffix
	}
	return name != root && !strings.HasSuffix(name, "."+root)
}

// Keep the full name as the lookup key. Never infer an app from its first label.
func RouteKey(name, suffix string) (string, bool) {
	if id, ok := AppID(name, suffix); ok {
		return id, true
	}
	return name, CustomName(name, suffix)
}
