package publisher

import (
	"bytes"
	"strings"
	"testing"
)

func TestLogWindow(t *testing.T) {
	const prefix = "2026-01-02T03:04:05.100Z "
	raw := strings.Repeat(prefix+"old\n", 60) + "internal diagnostic\n" + prefix + "\x1b[31mquote\x1b[0m\u202e ready\r\n"
	for _, v := range []string{"password=example", "Authorization: Bearer example", "api_key=test", "someone@example.invalid", "https://demo:user@example.invalid", "GET /?code=test"} {
		raw += prefix + v + "\n"
	}
	raw += prefix + strings.Repeat("好", 401)
	lines := logLines([]byte(raw))
	if len(lines) != 50 || lines[42] != prefix+"quote ready" || strings.Join(lines[43:49], "") != strings.Repeat(prefix+"[redacted]", 6) || lines[49] != prefix+strings.Repeat("好", 400)+"…" {
		t.Fatal("log filtering or limit")
	}
	var b boundedOutput
	for _, n := range []int{256 << 10, 500, 128 << 10, 10000} {
		if k, err := b.Write(bytes.Repeat([]byte("x"), n)); err != nil || k != n || b.buf.Len() != 128<<10 {
			t.Fatal("unbounded output")
		}
	}
}

func TestUnavailable(t *testing.T) {
	p := Publisher{}
	for _, v := range []struct{ node, gateway, reason string }{
		{"down", "started", "NODE_UNAVAILABLE"},
		{"ready", "", "GATEWAY_UNAVAILABLE"},
		{"ready", "started", "BINDING_CHANGED"},
	} {
		s := p.sample(t.Context(), Watch{}, v.node, v.gateway)
		if s.Healthy || s.Reason != v.reason || s.Lines != nil {
			t.Fatal("unsafe observation")
		}
	}
}
