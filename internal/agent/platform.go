package agent

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/deploypop/server/internal/build"
)

type Artifact struct {
	Source, Plugin, Image string
	Hits, Downloads       int
}

// Platform is available only on the operator's local process, never via a
// tenant lease. A build receipt is not authorization to run a platform role.
func (a Agent) Platform(ctx context.Context, role string, src io.Reader) (Artifact, error) {
	var out Artifact
	runtime := "go"
	switch role {
	case "website":
		runtime = "node"
	case "api", "gateway", "build-agent", "publisher", "migrate", "invite", "prewarm":
	default:
		return out, failure
	}
	st, err := os.Lstat(a.Root)
	if err != nil || !filepath.IsAbs(a.Root) || !st.IsDir() || st.Mode().Perm()&0077 != 0 || !build.Local(a.Config.Registry) {
		return out, failure
	}
	data, err := io.ReadAll(io.LimitReader(src, (25<<20)+1))
	if err != nil || len(data) > 25<<20 {
		return out, failure
	}
	p, _ := build.PluginFor(runtime)
	t := build.Task{App: "platform-" + role, Release: strings.ToLower(rand.Text()), Attempt: 1, Runtime: runtime, SHA: fmt.Sprintf("%x", sha256.Sum256(data))}
	var res build.Result
	if reason := a.buildSource(ctx, t, &res, data); reason != "" {
		return out, errors.New(reason)
	}
	digest, err := a.Config.Digest(ctx, t)
	if err != nil {
		return out, failure
	}
	return Artifact{t.SHA, p.Revision, a.Config.Registry + "/" + t.Repo() + "@" + digest, res.Hits, res.Downloads}, nil
}
