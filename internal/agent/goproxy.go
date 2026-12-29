package agent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/deploypop/server/internal/build"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	"golang.org/x/mod/sumdb/dirhash"
	modzip "golang.org/x/mod/zip"
)

// The operator chooses one trusted proxy. No direct VCS, project proxy, environment
// credentials, or fallback to another proxy on a private module miss.
func validProxy(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == "" &&
		(u.Scheme == "https" || u.Scheme == "http" && build.Local(u.Host))
}

type lockedModule struct {
	module.Version
	prefix, zipSum, modSum string
}

func modulePlan(src string) ([]lockedModule, error) {
	data, err := os.ReadFile(filepath.Join(src, "go.mod"))
	if err != nil || len(data) > 2<<20 {
		return nil, failure
	}
	file, err := modfile.Parse("go.mod", data, nil)
	if err != nil || file.Module == nil || len(file.Require) > 512 || len(file.Replace) != 0 {
		return nil, failure
	}
	if len(file.Require) == 0 {
		return nil, nil
	}
	f, err := os.Open(filepath.Join(src, "go.sum"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() > 8<<20 {
		return nil, failure
	}
	sums := map[string]string{}
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		fields := strings.Fields(scan.Text())
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 3 {
			return nil, failure
		}
		key := fields[0] + " " + fields[1]
		if prev := sums[key]; prev != "" && prev != fields[2] {
			return nil, failure
		}
		sums[key] = fields[2]
	}
	if scan.Err() != nil {
		return nil, failure
	}
	var plan []lockedModule
	for _, req := range file.Require {
		m := req.Mod
		if module.Check(m.Path, m.Version) != nil || module.CanonicalVersion(m.Version) != m.Version {
			return nil, failure
		}
		p, err := module.EscapePath(m.Path)
		if err != nil {
			return nil, err
		}
		v, err := module.EscapeVersion(m.Version)
		if err != nil {
			return nil, err
		}
		key := m.Path + " " + m.Version
		item := lockedModule{m, p + "/@v/" + v, sums[key], sums[key+"/go.mod"]}
		for _, sum := range []string{item.zipSum, item.modSum} {
			raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(sum, "h1:"))
			if err != nil || !strings.HasPrefix(sum, "h1:") || len(raw) != 32 {
				return nil, failure
			}
		}
		plan = append(plan, item)
	}
	return plan, nil
}

func (m lockedModule) verify(path, ext string, remaining int64) (int64, error) {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > remaining {
		return 0, failure
	}
	if ext == ".zip" {
		if _, err := modzip.CheckZip(m.Version, path); err != nil {
			return 0, failure
		}
		sum, err := dirhash.HashZip(path, dirhash.Hash1)
		if err != nil || sum != m.zipSum {
			return 0, failure
		}
	} else {
		data, err := os.ReadFile(path)
		if err != nil {
			return 0, err
		}
		if ext == ".mod" {
			sum, err := dirhash.Hash1([]string{"go.mod"}, func(string) (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil })
			if err != nil || sum != m.modSum {
				return 0, failure
			}
		} else {
			var info struct {
				Version string
				Time    time.Time
			}
			if json.Unmarshal(data, &info) != nil || info.Version != m.Version.Version {
				return 0, failure
			}
		}
	}
	return st.Size(), nil
}

var proxyHTTP = &http.Client{Timeout: 60 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
	// The public Go proxy stores large archives on its object storage endpoint.
	if len(via) == 1 && via[0].URL.Scheme == "https" && via[0].URL.Host == "proxy.golang.org" &&
		req.URL.Scheme == "https" && req.URL.Host == "storage.googleapis.com" && req.URL.User == nil {
		return nil
	}
	return http.ErrUseLastResponse
}}

func fetchPart(ctx context.Context, endpoint, pool string, m lockedModule, ext string, limit int64) (string, int64, bool, error) {
	name := m.prefix + ext
	key := fmt.Sprintf("%x", sha512.Sum512([]byte(endpoint+"\x00"+name+"\x00"+m.zipSum+"\x00"+m.modSum)))
	path := filepath.Join(pool, key)
	if size, err := m.verify(path, ext, limit); err == nil {
		return path, size, true, nil
	}
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint+"/"+name, nil)
	if err != nil {
		return "", 0, false, failure
	}
	resp, err := proxyHTTP.Do(req)
	if err != nil {
		return "", 0, false, failure
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.ContentLength > limit {
		return "", 0, false, failure
	}
	f, err := os.CreateTemp(pool, "part-")
	if err != nil {
		return "", 0, false, err
	}
	defer os.Remove(f.Name())
	n, err := io.Copy(f, io.LimitReader(resp.Body, limit+1))
	if f.Close() != nil || err != nil || n > limit {
		return "", 0, false, failure
	}
	size, err := m.verify(f.Name(), ext, limit)
	if err != nil || os.Rename(f.Name(), path) != nil {
		return "", 0, false, failure
	}
	return path, size, false, nil
}

func (a Agent) goDependencies(ctx context.Context, src, deps string, res *build.Result) error {
	if a.GoProxy == "" {
		return stageGoModules(a.Root, src, deps, res)
	}
	if !validProxy(a.GoProxy) {
		return failure
	}
	plan, err := modulePlan(src)
	if err != nil {
		return err
	}
	pool := filepath.Join(a.Root, "go-cache")
	if err = os.MkdirAll(pool, 0700); err != nil {
		return err
	}
	defer trimPool(pool, 1<<30)
	budget := int64(256 << 20)
	for _, m := range plan {
		hit := true
		for _, part := range []struct {
			ext   string
			limit int64
		}{{".mod", 2 << 20}, {".info", 64 << 10}, {".zip", 128 << 20}} {
			path, size, cached, err := fetchPart(ctx, strings.TrimRight(a.GoProxy, "/"), pool, m, part.ext, min(budget, part.limit))
			if err != nil {
				return err
			}
			hit = hit && cached
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			_, err = copyModule(f, filepath.Join(deps, m.prefix+part.ext), size)
			f.Close()
			if err != nil {
				return err
			}
			budget -= size
		}
		if hit {
			res.Hits++
		} else {
			res.Downloads++
		}
	}
	return nil
}
