package publisher

import (
	"bytes"
	"context"
	"os/exec"
	"regexp"
	"strings"
	"time"
	"unicode"
)

var sensitive = regexp.MustCompile("(?i)(authorization|bearer|cookie|password|passwd|secret|token|session[ _-]?id|access[ _-]?key|database[ _-]?url|验证码|密码|密钥|令牌|api[ _-]?key|private[ _-]?key|credential|://[^ /]+@|[a-z0-9_+/=-]{32,}|[?&][^ ]+=|[a-z0-9_.+-]+@[a-z0-9.-]+)")
var escape = regexp.MustCompile("\x1b\\[[0-9;?]*[ -/]*[@-~]")

func logLines(raw []byte) []string {
	lines := []string{}
	for _, b := range bytes.Split(raw, []byte{'\n'}) {
		timestamp, msg, ok := strings.Cut(string(b), " ")
		if !ok {
			continue
		}
		if _, err := time.Parse(time.RFC3339Nano, timestamp); err != nil {
			continue
		}
		msg = strings.Map(func(r rune) rune {
			if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
				return -1
			}
			return r
		}, escape.ReplaceAllString(msg, ""))
		if strings.TrimSpace(msg) == "" {
			continue
		}
		if sensitive.MatchString(msg) {
			msg = "[redacted]"
		}
		if runes := []rune(msg); len(runes) > 400 {
			msg = string(runes[:400]) + "…"
		}
		lines = append(lines, timestamp+" "+msg)
	}
	if len(lines) > 50 {
		lines = lines[len(lines)-50:]
	}
	return lines
}

type boundedOutput struct{ buf bytes.Buffer }

func (b *boundedOutput) Write(p []byte) (int, error) {
	n := len(p)
	if n > 128<<10 {
		p = p[n-(128<<10):]
	}
	if drop := b.buf.Len() + len(p) - (128 << 10); drop > 0 {
		b.buf.Next(drop)
	}
	b.buf.Write(p)
	return n, nil
}

func readLogs(ctx context.Context, id string) []string {
	if !dockerID.MatchString(id) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "service", "logs", "--tail", "50", "--since", "24h", "--timestamps", "--raw", id)
	var buf boundedOutput
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if cmd.Run() != nil {
		return nil
	}
	return logLines(buf.buf.Bytes())
}
