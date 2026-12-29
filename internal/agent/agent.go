// Package agent runs one leased build at a time. Only the supervisor can reach
// the private API, Docker daemon, public npm registry and image registry.
package agent

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/deploypop/server/internal/build"
)

type Agent struct {
	Config                           build.Config
	Address, Root, AssetApp, GoProxy string
}

var uuid = regexp.MustCompile("^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$")
var failure = errors.New("build step rejected")

func (a Agent) call(ctx context.Context, path string, in build.Result, limit int64) ([]byte, error) {
	data, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(ctx, "POST", "http://"+a.Address+"/"+path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if path == "claim" {
		req.Header.Set("X-Deploypop-Plugins", strings.Join(build.Revisions(), ","))
	}
	req.Header.Set("Authorization", "Bearer "+a.Config.Token)
	res, err := build.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 && res.StatusCode != 204 {
		return nil, failure
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || int64(len(b)) > limit {
		return nil, failure
	}
	return b, nil
}

func (a Agent) Run(ctx context.Context) error {
	info, err := os.Lstat(a.Root)
	if err != nil || !info.IsDir() || !filepath.IsAbs(a.Root) || info.Mode().Perm()&0077 != 0 || !build.Local(a.Address) {
		return failure
	}
	for ctx.Err() == nil {
		b, err := a.call(ctx, "claim", build.Result{}, 4096)
		if err == nil && len(b) > 0 {
			var t build.Task
			if json.Unmarshal(b, &t) != nil || !uuid.MatchString(t.Release) || !uuid.MatchString(t.App) || t.Attempt < 1 || len(t.Lease) != 52 {
				return failure
			}
			a.work(ctx, t)
			if err := trimPool(filepath.Join(a.Root, "pool"), 1<<30); err != nil {
				slog.Warn("dependency cache cleanup failed")
			}
			continue
		}
		if err != nil && ctx.Err() == nil {
			slog.Warn("claim unavailable")
		}
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
		}
	}
	return nil
}

func (a Agent) work(parent context.Context, t build.Task) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				renew, stop := context.WithTimeout(ctx, 12*time.Second)
				_, err := a.call(renew, "renew", build.Result{Lease: t.Lease}, 128)
				stop()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()
	started := time.Now()
	result := build.Result{Lease: t.Lease}
	task, stop := context.WithTimeout(ctx, 10*time.Minute)
	result.Error = a.execute(task, t, &result)
	if task.Err() == context.DeadlineExceeded {
		result.Error = "BUILD_TIMEOUT"
	}
	stop()
	result.Millis = time.Since(started).Milliseconds()
	for i := 0; i < 3 && ctx.Err() == nil; i++ {
		if _, err := a.call(ctx, "finish", result, 256); err == nil {
			slog.Info("finished", "release", t.Release, "attempt", t.Attempt, "error", result.Error, "hits", result.Hits, "downloads", result.Downloads, "ms", result.Millis)
			return
		}
		time.Sleep(time.Second)
	}
	slog.Warn("lease or receipt lost", "release", t.Release)
}

func (a Agent) execute(ctx context.Context, t build.Task, result *build.Result) string {
	b, err := a.call(ctx, "source", build.Result{Lease: t.Lease}, 25<<20)
	if err != nil {
		return "SOURCE_INVALID"
	}
	return a.buildSource(ctx, t, result, b)
}

func (a Agent) buildSource(ctx context.Context, t build.Task, result *build.Result, b []byte) string {
	dir, err := os.MkdirTemp(a.Root, "task-")
	if err != nil {
		return "BUILD_FAILED"
	}
	defer os.RemoveAll(dir)
	src := filepath.Join(dir, "src")
	deps := filepath.Join(dir, "deps")
	if os.Mkdir(src, 0755) != nil || os.Mkdir(deps, 0755) != nil {
		return "BUILD_FAILED"
	}
	if unpack(b, t, src) != nil {
		return "SOURCE_INVALID"
	}
	plugin, ok := build.PluginFor(t.Runtime)
	if !ok {
		return "SOURCE_INVALID"
	}
	if plugin.Dependencies == "gomod" {
		if err := a.goDependencies(ctx, src, deps, result); err != nil {
			return "DEPENDENCY_FAILED"
		}
	}
	if plugin.Dependencies == "npm" {
		if err := a.dependencies(ctx, src, deps, result); err != nil {
			return "DEPENDENCY_FAILED"
		}
	}
	return a.image(ctx, t, dir)
}

func unpack(b []byte, t build.Task, src string) error {
	sum := sha256.Sum256(b)
	reader := bytes.NewReader(b)
	if hex.EncodeToString(sum[:]) != t.SHA || build.ValidateZIP(reader, int64(len(b)), t.Runtime) != nil {
		return failure
	}
	z, err := zip.NewReader(reader, int64(len(b)))
	if err != nil {
		return err
	}
	for _, item := range z.File {
		dest := filepath.Join(src, item.Name)
		if err = os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
			return err
		}
		f, err := item.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
		if err != nil {
			f.Close()
			return err
		}
		_, err = io.Copy(out, f)
		f.Close()
		if out.Close() != nil || err != nil {
			return failure
		}
	}
	return nil
}
