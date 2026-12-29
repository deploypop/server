// Package platform implements local operator commands. Nothing is registered on
// the HTTP mux, and the binaries never take executable paths from requests.
package platform

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"syscall"
)

var invalid = errors.New("platform request rejected")
var hex = regexp.MustCompile("^[a-f0-9]{64}$")
var roles = []string{"website", "api", "build-agent", "gateway", "publisher", "invite", "prewarm", "migrate"}

type Request struct {
	Version    string
	Parent     string
	Generation int
	Sources    map[string]string
	Config     string
}

func (r Request) valid() bool {
	if !regexp.MustCompile("^[A-Za-z0-9_-]{1,48}$").MatchString(r.Version) || r.Generation < 2 || !hex.MatchString(r.Parent) || !hex.MatchString(r.Config) || len(r.Sources) != len(roles) {
		return false
	}
	for _, role := range roles {
		if !hex.MatchString(r.Sources[role]) {
			return false
		}
	}
	return true
}

// Plan runs inside the current API container, on its private operator stdin.
func Plan(input io.Reader, output io.Writer) error {
	var r Request
	if json.NewDecoder(io.LimitReader(input, 8192)).Decode(&r) != nil || !r.valid() || r.Parent != os.Getenv("DEPLOYPOP_PLATFORM_DIGEST") {
		return invalid
	}
	return json.NewEncoder(output).Encode(r)
}

func authorize(key ed25519.PublicKey, manifest, signature []byte, request Request) error {
	var m struct {
		Parent          string
		Generation      int
		Version, Config string
		Roles           map[string]struct{ Source string }
		Recovery        string `json:"recovery_for"`
	}
	if !request.valid() || !ed25519.Verify(key, manifest, signature) || json.Unmarshal(manifest, &m) != nil || m.Recovery != "" || m.Parent != request.Parent || m.Generation != request.Generation || m.Config != request.Config || m.Version != request.Version || len(m.Roles) != len(roles) {
		return invalid
	}
	for role, source := range request.Sources {
		if m.Roles[role].Source != source {
			return invalid
		}
	}
	return nil
}

// Dispatch verifies the approved plan again in the current publisher before
// handing its digest to the independent supervisor.
func Dispatch(input io.Reader, output io.Writer) error {
	var data struct {
		Request             Request
		Manifest, Signature []byte
	}
	if json.NewDecoder(io.LimitReader(input, 1<<20)).Decode(&data) != nil {
		return invalid
	}
	b, err := os.ReadFile("/opt/test/platform.pub")
	if err != nil {
		return invalid
	}
	p, _ := pem.Decode(b)
	if p == nil {
		return invalid
	}
	k, err := x509.ParsePKIXPublicKey(p.Bytes)
	key, ok := k.(ed25519.PublicKey)
	if err != nil || !ok || authorize(key, data.Manifest, data.Signature, data.Request) != nil {
		return invalid
	}
	_, err = fmt.Fprintf(output, "%x\n", sha256.Sum256(data.Manifest))
	return err
}

// Fence holds a per-role lock for the lifetime of the writer. A restarted
// process must also have the current epoch, even when the lock is free.
func Fence(role string) (func(), error) {
	epoch := os.Getenv("DEPLOYPOP_WRITER_EPOCH")
	if epoch == "" {
		return func() {}, nil
	}
	return fence("/opt/test/state", role, epoch)
}
func fence(dir, role, epoch string) (func(), error) {
	f, err := os.OpenFile(dir+"/"+role+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		f.Close()
		return nil, invalid
	}
	b, err := os.ReadFile(dir + "/epoch")
	if err != nil || !hex.MatchString(epoch) || strings.TrimSpace(string(b)) != epoch {
		f.Close()
		return nil, invalid
	}
	return func() { f.Close() }, nil
}
