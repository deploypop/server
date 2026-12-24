package agent

import (
	"archive/tar"
	"bufio"
	"context"
	"crypto/rand"
	_ "embed"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/deploypop/server/internal/build"
)

const base = build.NodeImage

func docker(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "docker", args...)
}

func clean(args ...string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = docker(ctx, args...).Run()
}

func sandbox() (string, []string) {
	name := "dp-build-" + strings.ToLower(rand.Text())
	return name, []string{"run", "--name", name, "--pull=never", "--runtime=runsc", "--network=none", "--read-only",
		"--cap-drop=ALL", "--security-opt=no-new-privileges", "--user=1000:1000", "--pids-limit=256", "--cpus=1.5", "--memory=4g", "--memory-swap=4g",
		"--log-driver=none", "--tmpfs", "/work:rw,exec,nosuid,nodev,size=1536m,uid=1000,gid=1000", "--tmpfs", "/tmp:rw,nosuid,nodev,size=256m",
		"-e", "HOME=/work", "-e", "npm_config_cache=/work/cache", "-w", "/work"}
}

// Only the tar stream leaves the build. Script output never becomes a log or
// a Docker command. The trusted supervisor recreates headers and image config.
const script = `set -eu
mkdir app
cp -R /input/. app/
cd app
if [ "$1" != static ]; then
 npm ci --offline --no-audit --no-fund >/dev/null 2>&1
 npm run build --if-present >/dev/null 2>&1
fi
if [ "$1" = vite ]; then
 test -f dist/index.html
 cd dist
elif [ "$1" = node ]; then
 npm prune --offline --omit=dev --ignore-scripts --no-audit --no-fund >/dev/null 2>&1
 # Only npm command links are translated inside the untrusted sandbox.
 # The supervisor still rejects every symlink in the output archive.
 node <<'BINLINKS'
const fs = require("node:fs"), path = require("node:path");
const modules = path.resolve("node_modules");
function visit(dir) {
 for (const e of fs.readdirSync(dir, {withFileTypes:true})) {
  const file = path.join(dir, e.name);
  if (e.isDirectory()) { visit(file); continue; }
  if (!e.isSymbolicLink() || path.basename(dir) !== ".bin") continue;
  const dest = fs.readlinkSync(file);
  if (!/^\.\.\/(?:@[a-zA-Z0-9_.-]+\/)?[a-zA-Z0-9_-][a-zA-Z0-9_.-]*(?:\/[a-zA-Z0-9_-][a-zA-Z0-9_.-]*)+$/.test(dest)) continue;
  const target = path.resolve(dir, dest);
  if (!target.startsWith(modules + "/") || fs.realpathSync(target) !== target || !fs.statSync(target).isFile()) continue;
  fs.unlinkSync(file);
  fs.writeFileSync(file, '#!/bin/sh\nexec "$(dirname "$0")/' + dest + '" "$@"\n', {flag:"wx",mode:0o755});
 }
}
if (fs.existsSync(modules) && fs.lstatSync(modules).isDirectory()) visit(modules);
BINLINKS
 rm -f package-lock.json
fi
tar cf - .`

//go:embed static.cjs
var staticServer []byte

func sanitize(input io.Reader, output io.Writer, runtime string, versions bool) error {
	var assets *assetIndex
	if versions && (runtime == "static" || runtime == "vite") {
		assets = &assetIndex{hashes: map[string]string{}, text: map[string][]byte{}, left: 32 << 20}
	}
	tr := tar.NewReader(io.LimitReader(input, 320<<20))
	tw := tar.NewWriter(output)
	remaining := int64(256 << 20)
	seen := map[string]bool{}
	entry := "index.html"
	if runtime == "node" {
		entry = "package.json"
	}
	for count := 0; ; count++ {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil || count >= 40000 {
			return failure
		}
		n := strings.TrimPrefix(h.Name, "./")
		if h.Typeflag == tar.TypeDir {
			continue
		}
		if h.Typeflag != tar.TypeReg || !utf8.ValidString(n) || len(n) > 4096 || !filepath.IsLocal(n) || path.Clean(n) != n || n == "." || strings.ContainsAny(n, "\\:") || strings.IndexFunc(n, unicode.IsControl) >= 0 || seen[n] || h.Size > remaining {
			return failure
		}
		if strings.Count(n, "/") > 64 {
			return failure
		}
		seen[n] = true
		remaining -= h.Size
		mode := int64(0644)
		if h.Mode&0111 != 0 {
			mode = 0755
		}
		safe := &tar.Header{Name: "app/" + n, Size: h.Size, Mode: mode, Typeflag: tar.TypeReg}
		if tw.WriteHeader(safe) != nil {
			return failure
		}
		if err = assets.copy(tw, tr, n, h.Size); err != nil {
			return err
		}
	}
	if !seen[entry] {
		return failure
	}
	if runtime != "node" {
		if assets != nil {
			if err := assets.finish(tw); err != nil {
				return err
			}
		}
		if err := writeFile(tw, "serve.cjs", staticServer); err != nil {
			return err
		}
	}
	return tw.Close()
}

func compile(ctx context.Context, dir, runtime string, versions bool) string {
	name, args := sandbox()
	defer clean("rm", "-f", name)
	cmd := docker(ctx, append(args, "-v", dir+"/src:/input:ro", "-v", dir+"/deps:/deps:ro", base, "sh", "-c", script, "build", runtime)...)
	output, err := cmd.StdoutPipe()
	if err != nil {
		return "BUILD_FAILED"
	}
	f, err := os.Create(filepath.Join(dir, "app.tar"))
	if err != nil {
		return "OUTPUT_INVALID"
	}
	defer f.Close()
	if cmd.Start() != nil {
		return "BUILD_FAILED"
	}
	err = sanitize(bufio.NewReaderSize(output, 65536), f, runtime, versions)
	output.Close()
	if cmd.Wait() != nil {
		return "BUILD_FAILED"
	}
	if err != nil {
		return "OUTPUT_INVALID"
	}
	return ""
}

func (a Agent) image(ctx context.Context, t build.Task, dir string) string {
	if reason := compile(ctx, dir, t.Runtime, a.AssetApp == t.App || a.AssetApp == "*"); reason != "" {
		return reason
	}
	// Create, populate and commit a stopped container. No Dockerfile or
	// project-supplied instruction is interpreted on the host.
	name := "dp-pack-" + strings.ToLower(rand.Text())
	defer clean("rm", "-f", name)
	command := []string{"node", "/serve.cjs"}
	if t.Runtime == "node" {
		command = []string{"npm", "start"}
	}
	args := []string{"create", "--name", name, "--pull=never", "--user=1000:1000", "--workdir=/app", "-e", "PORT=8080", "-e", "HOME=/tmp", "-e", "NODE_ENV=production", base}
	if docker(ctx, append(args, command...)...).Run() != nil {
		return "OUTPUT_INVALID"
	}
	f, err := os.Open(filepath.Join(dir, "app.tar"))
	if err != nil {
		return "OUTPUT_INVALID"
	}
	defer f.Close()
	cp := docker(ctx, "cp", "-", name+":/")
	cp.Stdin = f
	if cp.Run() != nil {
		return "OUTPUT_INVALID"
	}
	tag := a.Config.Registry + "/" + t.Repo() + ":" + t.Tag()
	defer clean("image", "rm", tag)
	if docker(ctx, "commit", name, tag).Run() != nil {
		return "OUTPUT_INVALID"
	}
	for i := 0; i < 2 && ctx.Err() == nil; i++ {
		if docker(ctx, "push", tag).Run() == nil {
			return ""
		}
	}
	return "PUSH_FAILED"
}
