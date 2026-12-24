package agent

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/tdewolff/parse/v2"
	"github.com/tdewolff/parse/v2/css"
	"github.com/tdewolff/parse/v2/html"
)

// Only the supervisor sees these paths, after sanitize has accepted the file.
// Metadata and rewritten pages live outside /app, never in the site's namespace.
type assetIndex struct {
	hashes map[string]string
	text   map[string][]byte
	left   int64
}

func assetKind(name string) string {
	for _, part := range strings.Split(strings.ToLower(name), "/") {
		if strings.HasPrefix(part, ".") || slices.Contains([]string{"api", "auth", "private", "node_modules", "uploads", "data", "admin", "login"}, part) {
			return ""
		}
	}
	switch strings.ToLower(path.Ext(name)) {
	case ".html", ".htm":
		return "page"
	case ".css":
		return "css"
	case ".js", ".mjs", ".svg", ".png", ".jpg", ".jpeg", ".webp", ".gif", ".avif", ".ico", ".woff", ".woff2", ".ttf", ".otf":
		return "asset"
	}
	return ""
}

func (a *assetIndex) copy(tw *tar.Writer, tr *tar.Reader, name string, size int64) error {
	kind := assetKind(name)
	if a == nil || kind == "" {
		_, err := io.CopyN(tw, tr, size)
		return err
	}
	if kind == "asset" {
		h := sha256.New()
		if _, err := io.CopyN(io.MultiWriter(tw, h), tr, size); err != nil {
			return err
		}
		a.hashes[name] = fmt.Sprintf("%x", h.Sum(nil))
		return nil
	}
	// Limit aggregate buffering independently of the tar size limit.
	if size > a.left {
		return failure
	}
	a.left -= size
	data := make([]byte, size)
	if _, err := io.ReadFull(tr, data); err != nil {
		return err
	}
	a.text[name] = data
	if _, err := tw.Write(data); err != nil {
		return err
	}
	return nil
}

// Only add a version to a literal local URL that resolves to a listed file.
// Leave external links, tokens, data URLs and author-supplied queries alone.
func (a *assetIndex) version(file, raw string) string {
	if raw == "" || strings.ContainsAny(raw, "?&\\") || strings.HasPrefix(raw, "//") {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.IsAbs() || u.Host != "" || u.Path == "" || strings.HasSuffix(u.Path, "/") {
		return ""
	}
	base := url.URL{Path: "/" + file}
	name := strings.TrimPrefix(base.ResolveReference(u).Path, "/")
	if strings.ContainsAny(name, "\\") {
		return ""
	}
	return a.hashes[name]
}

func literal(s string) (string, int) {
	if len(s) > 1 && (s[0] == '"' || s[0] == 39) && s[0] == s[len(s)-1] {
		return s[1 : len(s)-1], 1
	}
	return s, 0
}

// Insert only ASCII query bytes. The lexer may normalize token data, so copy
// untouched ranges from the original buffer, preserving inline scripts and CSP.
func (a *assetIndex) rewrite(file string, src []byte, style bool) ([]byte, error) {
	in := parse.NewInputBytes(bytes.Clone(src))
	defer in.Restore()
	var out bytes.Buffer
	last := 0
	insert := func(s string, end int) error {
		raw, q := literal(s)
		link, _, _ := strings.Cut(raw, "#")
		if hash := a.version(file, raw); hash != "" {
			at := end - len(s) + q + len(link)
			if at < last || at > len(src) || a.left < 67 {
				return failure
			}
			a.left -= 67
			out.Write(src[last:at])
			out.WriteString("?v=" + hash)
			last = at
		}
		return nil
	}
	if style {
		l := css.NewLexer(in)
		for {
			kind, b := l.Next()
			if kind == css.ErrorToken {
				break
			}
			if kind != css.URLToken || len(b) < 6 || b[len(b)-1] != ')' || !strings.EqualFold(string(b[:4]), "url(") {
				continue
			}
			token := strings.TrimRight(string(b[4:len(b)-1]), " \t\n\r\f")
			if err := insert(strings.TrimLeft(token, " \t\n\r\f"), in.Offset()-len(b)+4+len(token)); err != nil {
				return nil, err
			}
		}
	} else {
		l := html.NewLexer(in)
		tag := ""
		var pending string
		var end int
		var integrity bool
		for {
			kind, _ := l.Next()
			if kind == html.ErrorToken {
				break
			}
			if kind == html.StartTagCloseToken || kind == html.StartTagVoidToken {
				// Never invalidate an author's subresource integrity declaration.
				if pending != "" && !integrity {
					if err := insert(pending, end); err != nil {
						return nil, err
					}
				}
				continue
			}
			if kind == html.StartTagToken {
				pending, integrity = "", false
				tag = strings.ToLower(string(l.Text()))
				if tag == "base" {
					return src, nil
				}
			}
			if kind != html.AttributeToken {
				continue
			}
			key := strings.ToLower(string(l.AttrKey()))
			if key == "integrity" {
				integrity = true
			}
			if key == "src" && slices.Contains([]string{"img", "script", "source", "input"}, tag) || key == "href" && tag == "link" || key == "poster" && tag == "video" {
				pending, end = string(l.AttrVal()), in.Offset()
			}
		}
	}
	if last == 0 {
		return src, nil
	}
	out.Write(src[last:])
	return out.Bytes(), nil
}

func writeFile(tw *tar.Writer, name string, data []byte) error {
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

func (a *assetIndex) finish(tw *tar.Writer) error {
	// CSS depends on leaf files. Do not resolve stylesheet-to-stylesheet
	// references recursively (cycles); hash the actual bytes that will be sent.
	var styles []string
	for name, b := range a.text {
		if assetKind(name) == "css" {
			styles = append(styles, name)
			content, err := a.rewrite(name, b, true)
			if err != nil {
				return err
			}
			a.text[name] = content
		}
	}
	for _, name := range styles {
		a.hashes[name] = fmt.Sprintf("%x", sha256.Sum256(a.text[name]))
	}
	var names []string
	for name := range a.text {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		b := a.text[name]
		if assetKind(name) == "page" {
			var err error
			if b, err = a.rewrite(name, b, false); err != nil {
				return err
			}
		}
		if err := writeFile(tw, "rendered/"+name, b); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(a.hashes)
	if err != nil || len(raw) > 8<<20 {
		return failure
	}
	return writeFile(tw, "assets.json", raw)
}
