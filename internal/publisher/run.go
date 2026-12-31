package publisher

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/deploypop/server/internal/build"
	"github.com/deploypop/server/internal/gateway"
	"github.com/deploypop/server/internal/runtimecfg"
)

type Publisher struct {
	ConfigKey *runtimecfg.Key
	Queue     Queue
	Swarm     Swarm
	Suffix    string
	Client    *http.Client
}

func New(q Queue, s Swarm, suffix, dial, ca string) (*Publisher, error) {
	data, err := os.ReadFile(ca)
	roots := x509.NewCertPool()
	u, e := url.Parse("https://example." + suffix)
	if err != nil || !roots.AppendCertsFromPEM(data) || e != nil || u.Host != "example."+suffix || !strings.Contains(suffix, ".") || u.User != nil ||
		!build.Local(dial) || !build.Local(s.Registry) || !dockerID.MatchString(s.Node) || !dockerID.MatchString(s.Cluster) || s.Gateway == "" || strings.HasPrefix(s.Gateway, "-") {
		return nil, errors.New("invalid publishing settings")
	}
	c := &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", dial)
			}}}
	return &Publisher{Queue: q, Swarm: s, Suffix: suffix, Client: c}, nil
}

func (p *Publisher) probe(ctx context.Context, site string, j Job, key string) bool {
	req, err := http.NewRequestWithContext(ctx, "GET", site, nil)
	if err != nil {
		return false
	}
	if key != "" {
		req.Header.Set(gateway.Probe, key)
	}
	req.Header.Set("Cache-Control", "no-cache")
	res, err := p.Client.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	if j.AssetVersions != "" && res.Header.Get("X-Deploypop-Assets") != "1" {
		return false
	}
	if res.StatusCode < 200 || res.StatusCode >= 400 || res.Header.Get(gateway.Version) != j.Release || res.Header.Get(gateway.Image) != j.Digest {
		return false
	}
	_, err = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
	return err == nil
}

func (p *Publisher) Process(ctx context.Context, j Job) (code string, failure error) {
	ctx, cancel := context.WithTimeout(ctx, 115*time.Second)
	defer cancel()
	if err := p.prepareSettings(ctx, &j); err != nil {
		return "PUBLISH_FAILED", err
	}
	if p.Swarm.AssetApp == "*" || p.Swarm.AssetApp == j.App {
		if err := p.Queue.PlanAssets(ctx, &j); err != nil {
			return "PUBLISH_FAILED", err
		}
		if j.AssetVersions != "" {
			if err := p.Swarm.prepareAssets(ctx, j); err != nil {
				return "STORAGE_FAILED", err
			}
		}
	}
	var packet *snapshot
	if j.Migration != "" && !j.Imported {
		var err error
		if packet, err = p.beginImport(ctx, &j); err != nil {
			return "MIGRATION_FAILED", stale
		}
	} else if j.ImportID != "" && !j.Imported {
		return "MIGRATION_FAILED", stale
	}
	if j.Attach != "" && j.Imported {
		if !j.validAttachment() || p.Swarm.ensureVolume(ctx, j.attachmentVolume(), j.Service, j.ImportID, true) != nil {
			return "STORAGE_FAILED", stale
		}
	}
	if j.Engine != "" {
		if err := p.prepareDatabase(ctx, &j); err != nil {
			return "DATABASE_FAILED", err
		}
	}
	if j.SQLite != "" {
		defer func() {
			if failure != nil && j.Previous != "" && j.Volume != "" {
				if p.resume(ctx, j) != nil {
					slog.Warn("could not confirm previous writer recovery", "operation", j.Operation)
				}
			}
		}()
		if err := p.prepare(ctx, &j); err != nil {
			return "STORAGE_FAILED", err
		}
	}
	if packet != nil {
		if err := p.restore(ctx, j, packet); err != nil {
			return "MIGRATION_FAILED", err
		}
	}
	if j.portable() {
		j.Replicas = p.Swarm.StaticReplicas
	}
	t, err := p.Swarm.Start(ctx, j)
	if err != nil {
		return "PUBLISH_FAILED", err
	}
	if err = p.Queue.Accepted(ctx, j, t); err != nil {
		return "PUBLISH_FAILED", err
	}
	ready := false
	for i := 0; i < 40 && ctx.Err() == nil; i++ {
		observed, e := p.Swarm.Observe(ctx, j, t)
		if e == nil {
			ready = true
			t = observed
			break
		}
		if errors.Is(e, stale) {
			return "PUBLISH_FAILED", e
		}
		time.Sleep(time.Second)
	}
	if !ready {
		return "START_FAILED", errors.New("task startup timeout")
	}
	if err = p.Queue.Preview(ctx, j, t); err != nil {
		return "PUBLISH_FAILED", err
	}
	site := "https://" + j.App + "." + p.Suffix
	good := 0
	for i := 0; i < 16 && good < 3 && ctx.Err() == nil; i++ {
		if p.probe(ctx, site, j, j.Probe) {
			good++
		} else {
			good = 0
		}
		time.Sleep(500 * time.Millisecond)
	}
	if good != 3 {
		return "START_FAILED", errors.New("candidate did not respond")
	}
	if _, err = p.Swarm.Observe(ctx, j, t); err != nil {
		return "START_FAILED", err
	}
	if err = p.Queue.Trial(ctx, j); err != nil {
		return "PUBLISH_FAILED", err
	}
	// The first probe can arrive before a gateway installs the trial.
	// Never commit without three consecutive matching responses.
	good = 0
	for attempt := 0; attempt < 12 && ctx.Err() == nil && good < 3; attempt++ {
		if p.probe(ctx, site, j, "") {
			good++
		} else {
			good = 0
		}
		time.Sleep(500 * time.Millisecond)
	}
	if good != 3 {
		return "VERIFY_FAILED", errors.New("wrong live response")
	}
	if _, err = p.Swarm.Observe(ctx, j, t); err != nil {
		return "VERIFY_FAILED", err
	}
	host, _, _ := strings.Cut(j.App+"."+p.Suffix, ":")
	if err = p.Queue.Verified(ctx, j, t, site, host); err != nil {
		return "VERIFY_FAILED", err
	}
	return "", nil
}

func (p *Publisher) Run(ctx context.Context) {
	for ctx.Err() == nil {
		j, err := p.Queue.Claim(ctx)
		if err != nil {
			slog.Warn("deployment claim unavailable")
		} else if j.ID != "" {
			code, err := p.Process(ctx, j)
			if err != nil {
				slog.Warn("deployment failed", "operation", j.Operation, "code", code)
				if ctx.Err() == nil {
					if p.Queue.Failed(j, code) == nil {
						// Start may have created the service before validation or
						// Accepted failed. It cannot keep writing after failure.
						if id, e := p.Swarm.candidate(ctx, j); e == nil && id != "" && id != j.Previous {
							if p.Swarm.Remove(ctx, j, id) != nil {
								slog.Warn("failed writer cleanup pending", "operation", j.Operation)
							}
						}
					}
				}
			} else {
				slog.Info("verified", "operation", j.Operation)
			}
		}
		if err = p.Queue.Retire(ctx, p.Swarm); err != nil && ctx.Err() == nil {
			slog.Warn("target cleanup pending")
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}
