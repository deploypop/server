package agent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha512"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"

	"github.com/deploypop/server/internal/build"
)

// Never send a project, credential or arbitrary URL to the registry.
const npm = "https://registry.npmjs.org/"

var packageName = regexp.MustCompile(`^(@[A-Za-z0-9_-][A-Za-z0-9._-]*/)?[A-Za-z0-9_-][A-Za-z0-9._-]*$`)
var tarball = regexp.MustCompile(`^(@[A-Za-z0-9_-][A-Za-z0-9._-]*/)?[A-Za-z0-9_-][A-Za-z0-9._-]*/-/[A-Za-z0-9_-][A-Za-z0-9._+-]*\.tgz$`)

func fetch(ctx context.Context, name string, limit int64) ([]byte, error) {
	if !packageName.MatchString(name) && !tarball.MatchString(name) {
		return nil, failure
	}
	req, err := http.NewRequestWithContext(ctx, "GET", npm+name, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.npm.install-v1+json, application/json")
	res, err := build.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, failure
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || int64(len(b)) > limit {
		return nil, failure
	}
	return b, nil
}

//go:embed resolve.cjs
var relay string

// A separate networkless resolver receives a manifest only. No lifecycle
// scripts execute. The line protocol relays public package metadata only.
func resolve(ctx context.Context, src string) ([]byte, error) {
	name, args := sandbox()
	defer clean("rm", "-f", name)
	cmd := docker(ctx, append(args, "-i", "-v", src+"/package.json:/manifest:ro", base, "node", "-e", relay)...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	defer func() { in.Close(); out.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	lines := bufio.NewScanner(out)
	lines.Buffer(nil, 8<<20)
	total := int64(128 << 20)
	for count := 0; count < 1500 && lines.Scan(); count++ {
		line := lines.Text()
		if strings.HasPrefix(line, "{") {
			return []byte(line), nil
		}
		if len(line) > 214 || !packageName.MatchString(line) {
			return nil, failure
		}
		b, err := fetch(ctx, line, min(total, 16<<20))
		if err != nil {
			return nil, err
		}
		total -= int64(len(b))
		var buf bytes.Buffer
		if json.Compact(&buf, b) != nil {
			return nil, failure
		}
		if _, err = in.Write(append(buf.Bytes(), '\n')); err != nil {
			return nil, err
		}
	}
	return nil, failure
}

func supports(raw any, target string) bool {
	list, ok := raw.([]any)
	if !ok {
		return true
	}
	positive, match := false, false
	for _, v := range list {
		s, _ := v.(string)
		if s == "!"+target {
			return false
		}
		if !strings.HasPrefix(s, "!") {
			positive = true
		}
		if s == target || s == "any" {
			match = true
		}
	}
	return !positive || match
}

func verified(data []byte, key string) bool {
	sum := sha512.Sum512(data)
	return hex.EncodeToString(sum[:]) == key
}

// Cache only public, integrity-checked tarballs. Per-task copies are never
// promoted back to the pool. No npm cache or node_modules crosses builds.
func (a Agent) dependencies(ctx context.Context, src, deps string, res *build.Result) error {
	lock := filepath.Join(src, "package-lock.json")
	if st, err := os.Stat(lock); err == nil && st.Size() > 8<<20 {
		return failure
	}
	raw, err := os.ReadFile(lock)
	if os.IsNotExist(err) {
		raw, err = resolve(ctx, src)
	}
	if err != nil || len(raw) > 8<<20 {
		return failure
	}
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil {
		return failure
	}
	packages, ok := doc["packages"].(map[string]any)
	if !ok || len(packages) > 3000 {
		return failure
	}
	pool := filepath.Join(a.Root, "pool")
	if os.MkdirAll(pool, 0700) != nil {
		return failure
	}
	remaining := int64(256 << 20)
	seen := map[string]bool{}
	for name, value := range packages {
		if name == "" {
			continue
		}
		p, ok := value.(map[string]any)
		if !ok || !strings.HasPrefix(name, "node_modules/") || !filepath.IsLocal(name) || filepath.Clean(name) != name {
			return failure
		}
		if p["optional"] == true && (!supports(p["os"], "linux") || !supports(p["cpu"], npmCPU()) || !supports(p["libc"], "musl")) {
			continue
		}
		url, _ := p["resolved"].(string)
		integrity, _ := p["integrity"].(string)
		hash, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(integrity, "sha512-"))
		rel := strings.TrimPrefix(url, npm)
		if err != nil || !strings.HasPrefix(integrity, "sha512-") || len(hash) != 64 || rel == url || !tarball.MatchString(rel) {
			return failure
		}
		key := hex.EncodeToString(hash)
		p["resolved"] = "file:///deps/" + key + ".tgz"
		if seen[key] {
			continue
		}
		seen[key] = true
		path := filepath.Join(pool, key)
		data, err := os.ReadFile(path)
		if err == nil && verified(data, key) {
			res.Hits++
		} else {
			data, err = fetch(ctx, rel, min(remaining, 64<<20))
			if err != nil || !verified(data, key) {
				return failure
			}
			tmp := path + ".part"
			if os.WriteFile(tmp, data, 0600) != nil || os.Rename(tmp, path) != nil {
				return failure
			}
			res.Downloads++
		}
		remaining -= int64(len(data))
		if remaining < 0 || os.WriteFile(filepath.Join(deps, key+".tgz"), data, 0644) != nil {
			return failure
		}
	}
	// npm uses the packages map in modern locks. Keep the original project untouched.
	doc["lockfileVersion"] = 3
	delete(doc, "dependencies")
	data, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	return os.WriteFile(lock, data, 0644)
}

// The pool belongs to one serial worker. Evict oldest entries between jobs.
// Never remove other files an operator may have put in the directory.
func trimPool(pool string, budget int64) error {
	entries, err := os.ReadDir(pool)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var files []os.FileInfo
	for _, entry := range entries {
		if len(entry.Name()) != 128 || !entry.Type().IsRegular() {
			continue
		}
		if _, err := hex.DecodeString(entry.Name()); err != nil {
			continue
		}
		st, err := entry.Info()
		if err != nil {
			return err
		}
		files = append(files, st)
		budget -= st.Size()
	}
	if budget >= 0 {
		return nil
	}
	sort.Slice(files, func(i, j int) bool { return files[i].ModTime().Before(files[j].ModTime()) })
	for _, f := range files {
		if err := os.Remove(filepath.Join(pool, f.Name())); err != nil {
			return err
		}
		budget += f.Size()
		if budget >= 0 {
			break
		}
	}
	return nil
}

// The sandbox uses the builder host architecture, including native npm tools.
func npmCPU() string {
	if runtime.GOARCH == "amd64" {
		return "x64"
	}
	return runtime.GOARCH
}
