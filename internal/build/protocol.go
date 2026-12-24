// Package build contains the private build protocol, independent of CLI credentials.
package build

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"
)

const NodeImage = "node@sha256:83d923b3c7447fd998cbada9d918d67f64efc7375a104f4ce681f0e8cd496400"

type Config struct {
	Token         string
	Registry      string
	Authorization string
}

func Load(file string) (Config, error) {
	var c Config
	st, err := os.Lstat(file)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 {
		return c, errors.New("private agent config required")
	}
	data, err := os.ReadFile(file)
	if err != nil || json.Unmarshal(data, &c) != nil || len(c.Token) != 64 || !Local(c.Registry) {
		return c, errors.New("invalid agent config")
	}
	if _, err := hex.DecodeString(c.Token); err != nil {
		return c, errors.New("invalid agent key")
	}
	return c, nil
}

func Local(addr string) bool {
	a, err := netip.ParseAddrPort(addr)
	return err == nil && a.Addr().IsLoopback() && a.Port() != 0
}

type Task struct {
	ID, Release, App, Runtime, SHA, Lease string
	Attempt                               int
}

func (t Task) Repo() string { return "apps/" + t.App }

func (t Task) Tag() string { return fmt.Sprintf("%s-%d", t.Release, t.Attempt) }

type Result struct {
	Lease           string
	Error           string
	Hits, Downloads int
	Millis          int64
}

var Client = &http.Client{Timeout: 90 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// Read the manifest from the server-selected repository and attempt tag.
// The worker cannot supply a registry URL or choose a digest in its report.
func (c Config) Digest(ctx context.Context, t Task) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", "http://"+c.Registry+"/v2/"+t.Repo()+"/manifests/"+t.Tag(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json")
	req.Header.Set("Authorization", c.Authorization)
	res, err := Client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	var m struct {
		SchemaVersion int
		Config        struct{ Digest string }
		Layers        []json.RawMessage
	}
	sum := sha256.Sum256(b)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	if err != nil || res.StatusCode != 200 || len(b) >= 1<<20 || res.Header.Get("Docker-Content-Digest") != digest ||
		json.Unmarshal(b, &m) != nil || m.SchemaVersion != 2 || !strings.HasPrefix(m.Config.Digest, "sha256:") || len(m.Layers) == 0 {
		return "", errors.New("manifest not verified")
	}
	return digest, nil
}
