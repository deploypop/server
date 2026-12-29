package build

import (
	"archive/zip"
	"errors"
	"io"
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

var ErrContent = errors.New("invalid archive")
var unsafeName = regexp.MustCompile(`(?i)^(\.git|\.deploypop|\.npmrc|\.env(\..*)?|node_modules|uploads|storage|id_rsa|id_ed25519|id_ecdsa|id_dsa|__proto__|.*\.(db|db3|sqlite[23]?)-(wal|shm|journal)|.*\.(key|pem|ppk|p8|der|p12|pfx|db|sqlite[23]?|env))$`)

// Validate metadata and bounded decompression without extracting to disk.
// The future builder must independently verify the archive before extraction.
func ValidateZIP(f io.ReaderAt, size int64, runtime string) error {
	z, err := zip.NewReader(f, size)
	if err != nil || len(z.File) == 0 || len(z.File) > 10000 {
		return ErrContent
	}
	files := map[string]bool{}
	dirs := map[string]bool{}
	remaining := int64(150 << 20)
	plugin, ok := PluginFor(runtime)
	if !ok {
		return ErrContent
	}
	exact := map[string]bool{}
	var target []byte
	for _, entry := range z.File {
		name := entry.Name
		if strings.IndexFunc(name, unicode.IsControl) >= 0 || !utf8.ValidString(name) || strings.ContainsAny(name, "\\:\x00") || strings.HasPrefix(name, "/") ||
			path.Clean(name) != name || !entry.Mode().IsRegular() || entry.Flags&1 != 0 || entry.UncompressedSize64 > uint64(remaining) {
			return ErrContent
		}
		key := strings.ToLower(norm.NFC.String(name))
		parts := strings.Split(key, "/")
		if len(parts) > 33 || files[key] || dirs[key] {
			return ErrContent
		}
		for i, part := range parts {
			if strings.HasPrefix(part, ".") && part != ".well-known" && part != ".nvmrc" && part != ".node-version" || part == "" || unsafeName.MatchString(part) {
				return ErrContent
			}
			if i > 0 {
				parent := strings.Join(parts[:i], "/")
				if files[parent] {
					return ErrContent
				}
				dirs[parent] = true
			}
		}
		files[key] = true
		exact[name] = true
		r, err := entry.Open()
		if err != nil {
			return ErrContent
		}
		var n int64
		if plugin.Dependencies == "gomod" && name == GoTarget {
			target, err = io.ReadAll(io.LimitReader(r, 129))
			n = int64(len(target))
			if n > 128 {
				err = ErrContent
			}
		} else {
			n, err = io.Copy(io.Discard, io.LimitReader(r, remaining+1))
		}
		r.Close()
		if err != nil || n > remaining || uint64(n) != entry.UncompressedSize64 {
			return ErrContent
		}
		remaining -= n
	}
	if plugin.Dependencies == "gomod" {
		entry, err := GoEntry(target, exact[GoTarget])
		if err != nil || !exact[path.Join(entry, "main.go")] {
			return ErrContent
		}
	}
	for _, name := range plugin.Requires {
		if !exact[name] {
			return ErrContent
		}
	}
	return nil
}
