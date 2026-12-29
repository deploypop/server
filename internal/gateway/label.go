package gateway

import (
	"regexp"
	"strings"
)

var label = regexp.MustCompile("^[a-z][a-z0-9-]{1,30}[a-z0-9]$")

// ValidLabel is shared by reservation, TLS approval and request routing.
func ValidLabel(s string) bool {
	if !label.MatchString(s) || strings.Contains(s, "--") {
		return false
	}
	switch s {
	case "www", "hello", "picnic", "api", "app", "apps", "admin", "console", "dashboard", "account", "accounts", "mail", "email", "smtp", "auth", "login", "signin", "signup", "support", "help", "status", "assets", "static", "cdn", "dev", "test", "stage", "staging", "prod", "gateway", "public", "private", "internal", "docs", "blog", "billing", "deploypop", "security", "localhost", "abuse", "root", "system", "manage", "checkout", "payments", "ftp", "webmail":
		return false
	}
	return !strings.HasPrefix(s, "deploypop-")
}
