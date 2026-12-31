//go:build integration

package postgres

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/deploypop/server/internal/auth"

	"github.com/deploypop/server/internal/httpapi"
	"github.com/deploypop/server/internal/publish"
)

func publishTests(t *testing.T, db *Store) {
	ctx := t.Context()
	inbox := &testInbox{}
	sessions := auth.New(db, [32]byte{1}, inbox)
	login := func(email string) auth.Login {
		proof := make([]byte, 32)
		sum := sha256.Sum256(proof)
		challenge, err := sessions.Start(ctx, auth.Start{Email: email, RequestHash: hex.EncodeToString(sum[:])}, "test")
		if err != nil {
			t.Fatal(err)
		}
		user, err := sessions.Login(ctx, auth.Verify{Proof: hex.EncodeToString(proof), ID: challenge.ID, Device: "test", Code: inbox.code}, "test")
		if err != nil {
			t.Fatal(err)
		}
		return user
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	p, err := publish.New(db, sessions, dir)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(httpapi.Handler(db, sessions, p))
	defer s.Close()
	request := func(method, path, token, key string, in any, want int, out any) {
		t.Helper()
		data, bin := in.([]byte)
		if !bin {
			data, _ = json.Marshal(in)
		}
		r, err := http.NewRequest(method, s.URL+path, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Idempotency-Key", key)
		r.Header.Set("Content-Type", "application/json")
		if bin {
			r.Header.Set("Content-Type", "application/zip")
			if strings.HasSuffix(path, "/migration") {
				r.Header.Set("Content-Type", "application/octet-stream")
			}
		}
		res, err := s.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != want {
			t.Fatalf("%s %s got %d, want %d", method, path, res.StatusCode, want)
		}
		if bytes.Contains(raw, []byte("source_ref")) || bytes.Contains(raw, []byte(dir)) {
			t.Fatal("private source location in response")
		}
		if out != nil {
			if err = json.Unmarshal(raw, out); err != nil {
				t.Fatal(err)
			}
		}
	}
	a, b := login("publisher@example.test"), login("reader@example.test")
	const key = "test-key-000000001"
	const apps = "/v1/apps"
	var capability map[string]bool
	request("GET", "/v1/runtime-config", "", "", nil, 401, nil)
	request("GET", "/v1/runtime-config", a.Token, "", nil, 200, &capability)
	if enabled, ok := capability["runtime_import"]; !ok || enabled {
		t.Fatal("invalid disabled capability")
	}
	var app, again publish.App
	create := publish.Create{Name: "报价"}
	request("POST", apps, "", key, create, 401, nil)
	request("POST", apps, a.Token, key, create, 201, &app)
	request("POST", apps, a.Token, key, create, 201, &again)
	if app.ID == "" || again.ID != app.ID {
		t.Fatal("duplicate application")
	}
	request("POST", apps, a.Token, key, publish.Create{Name: "different"}, 409, nil)
	appPath := apps + "/" + app.ID
	request("GET", appPath, b.Token, "", nil, 404, nil)
	request("GET", appPath+"/analytics", "", "", nil, 401, nil)
	request("GET", appPath+"/domain", b.Token, "", nil, 404, nil)
	request("POST", appPath+"/domain", b.Token, "", publish.DomainChange{Action: "add", Host: "example.org"}, 404, nil)
	request("GET", appPath+"/analytics", b.Token, "", nil, 404, nil)
	var empty publish.Traffic
	request("GET", appPath+"/analytics", a.Token, "", nil, 200, &empty)
	if empty.Total != 0 || len(empty.Days) != 7 || empty.Since != empty.Days[6].Day {
		t.Fatal("invalid empty analytics", empty)
	}
	for _, suffix := range []string{"/runtime", "/logs"} {
		request("GET", appPath+suffix, "", "", nil, 401, nil)
		request("GET", appPath+suffix, b.Token, "", nil, 404, nil)
		var data publish.Runtime
		request("GET", appPath+suffix, a.Token, "", nil, 200, &data)
		if data.State != "unpublished" || data.Lines != nil {
			t.Fatal("unexpected prior observation")
		}
	}
	var other []publish.App
	request("GET", apps, b.Token, "", nil, 200, &other)
	if len(other) != 0 {
		t.Fatal("cross-workspace list")
	}
	var avail publish.Availability
	label := publish.Subdomain{Label: "sunset-pace"}
	request("POST", "/v1/subdomains/check", a.Token, "", label, 200, &avail)
	if !avail.Available {
		t.Fatal("unused label should be available")
	}
	request("POST", appPath+"/subdomain", b.Token, "", label, 404, nil)
	request("POST", appPath+"/subdomain", a.Token, "", label, 409, nil)
	named := publish.Create{Name: "日落", Subdomain: label.Label}
	request("POST", apps, b.Token, key+"-reserved", publish.Create{Name: "reserved", Subdomain: "hello"}, 400, nil)
	var example publish.App
	request("POST", apps, b.Token, key+"-alias", named, 201, &example)
	request("POST", apps, b.Token, key+"-alias", named, 201, &again)
	if example.Subdomain != label.Label || example.ID != again.ID {
		t.Fatal("alias replay")
	}
	request("POST", apps, a.Token, key+"-duplicate", named, 409, nil)
	request("POST", "/v1/subdomains/check", a.Token, "", label, 200, &avail)
	if avail.Available {
		t.Fatal("duplicate allowed")
	}
	t.Run("concurrent subdomain reservation", func(t *testing.T) {
		start := make(chan struct{})
		results := make(chan error, 2)
		for i, token := range []string{a.Token, b.Token} {
			go func() {
				<-start
				_, err := p.Create(ctx, token, fmt.Sprintf("%s-race-%d", key, i), publish.Create{Name: "Race", Subdomain: "one-name"})
				results <- err
			}()
		}
		close(start)
		x, y := <-results, <-results
		if !((x == nil && errors.Is(y, publish.ErrTaken)) || (y == nil && errors.Is(x, publish.ErrTaken))) {
			t.Fatalf("want one winner and one conflict, got %v / %v", x, y)
		}
	})
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	w, err := z.Create("index.html")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = w.Write([]byte("test")); err != nil {
		t.Fatal(err)
	}
	if err = z.Close(); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()
	sum := sha256.Sum256(data)
	in := publish.Register{Runtime: "static", SHA: hex.EncodeToString(sum[:]), Bytes: int64(len(data))}
	t.Run("private migration", func(t *testing.T) {
		var target publish.App
		const key = "test-migration-0001"
		request("POST", apps, a.Token, key, create, 201, &target)
		reg := in
		payload := []byte("private binary snapshot")
		reg.Migration = fmt.Sprintf("%x", sha256.Sum256(payload))
		path := apps + "/" + target.ID + "/releases"
		request("POST", path, a.Token, key, reg, 400, nil)
		reg.Runtime = "node"
		reg.Engine = "mysql"
		request("POST", path, a.Token, key, reg, 400, nil)
		p.PublisherEnabled = true
		defer func() { p.PublisherEnabled = false }()
		var release publish.Release
		request("POST", path, a.Token, key, reg, 201, &release)
		endpoint := "/v1/releases/" + release.ID + "/migration"
		request("PUT", release.Path, a.Token, "", data, 409, nil)
		request("PUT", endpoint, b.Token, "", payload, 404, nil)
		request("PUT", endpoint, a.Token, "", payload[1:], 422, nil)
		for i := 0; i < 2; i++ {
			var receipt publish.Release
			request("PUT", endpoint, a.Token, "", payload, 202, &receipt)
			if !receipt.Received || receipt.Migration != reg.Migration {
				t.Fatal("missing migration receipt")
			}
		}
		if err := p.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		if got, e := os.ReadFile(dir + "/" + release.ID + ".import"); e != nil || !bytes.Equal(payload, got) {
			t.Fatal("snapshot lost")
		}
		if _, err := db.pool.Exec(ctx, "UPDATE releases SET upload_expires_at=now()-interval '1 minute' WHERE id=$1", release.ID); err != nil {
			t.Fatal(err)
		}
		request("PUT", endpoint, a.Token, "", payload, 410, nil)
		if err := p.Sweep(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(dir + "/" + release.ID + ".import"); !os.IsNotExist(err) {
			t.Fatal("expired snapshot retained")
		}
	})
	var r, r2 publish.Release
	path := appPath + "/releases"
	request("POST", path, b.Token, key, in, 404, nil)
	request("POST", path, a.Token, key, in, 201, &r)
	request("POST", path, a.Token, key, in, 201, &r2)
	if r.ID == "" || r.ID != r2.ID || r.Status != "waiting_upload" || r.Ordinal != 1 {
		t.Fatal("incorrect registration")
	}
	changed := in
	changed.SHA = strings.Repeat("f", 64)
	request("POST", path, a.Token, key, changed, 409, nil)
	changed.Bytes = publish.MaxZIP + 1
	request("POST", path, a.Token, key, changed, 413, nil)
	request("GET", "/v1/releases/"+r.ID, b.Token, "", nil, 404, nil)
	request("PUT", r.Path, b.Token, "", data, 404, nil)
	request("PUT", r.Path, a.Token, "", data[:10], 422, nil)
	request("PUT", r.Path, a.Token, "", make([]byte, len(data)), 422, nil)
	// Disconnect mid-body, then retry the same registration.
	if _, err = p.Upload(ctx, a.Token, r.ID, in.Bytes, bytes.NewReader(data[:10])); !errors.Is(err, publish.ErrContent) {
		t.Fatal(err)
	}
	request("PUT", r.Path, a.Token, "", data, 202, &r2)
	if r2.Status != "queued" {
		t.Fatal("not queued")
	}
	request("PUT", r.Path, a.Token, "", data, 202, nil)
	request("PUT", r.Path, a.Token, "", make([]byte, len(data)), 422, nil)
	var jobs, events int
	if err = db.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM jobs WHERE release_id=$1),(SELECT count(*) FROM events WHERE release_id=$1)`, r.ID).Scan(&jobs, &events); err != nil || jobs != 1 || events != 1 {
		t.Fatal("duplicate queue", err)
	}
	request("POST", path, a.Token, key+"2", in, 409, nil)
	// A claimed job is no longer replaceable, even when release status lags.
	in.Replace = r.ID
	if _, err = db.pool.Exec(ctx, "UPDATE jobs SET state='leased',attempt=1,lease_owner='test',lease_until=now()+interval '1 minute' WHERE release_id=$1", r.ID); err != nil {
		t.Fatal(err)
	}
	request("POST", path, a.Token, key+"2", in, 409, nil)
	if _, err = db.pool.Exec(ctx, "UPDATE jobs SET state='queued',attempt=0,lease_owner=NULL,lease_until=NULL WHERE release_id=$1", r.ID); err != nil {
		t.Fatal(err)
	}
	// Fill remaining capacity with unstarted uploads. Exact replacement must
	// still work, and rejection must happen before any source transfer.
	for i := 0; i < 10; i++ {
		var extra publish.App
		request("POST", apps, b.Token, fmt.Sprintf("%s-%d", key, i), create, 201, &extra)
		want := 201
		if i == 9 {
			want = 429
		}
		data := in
		data.Replace = ""
		request("POST", apps+"/"+extra.ID+"/releases", b.Token, key, data, want, nil)
	}
	request("POST", path, a.Token, key+"2", in, 201, &r2)
	if r2.Ordinal != 2 || r2.AppID != app.ID {
		t.Fatal("update changed target")
	}
	request("PUT", r.Path, a.Token, "", data, 409, nil)
	// Block a transfer after admission. No second writer, and logout before
	// commit must prevent the first writer from enqueuing work.
	rd, wr := io.Pipe()
	done := make(chan error, 1)
	go func() { _, err := p.Upload(ctx, a.Token, r2.ID, in.Bytes, rd); rd.Close(); done <- err }()
	defer wr.Close()
	for i := 0; ; i++ {
		status, err := p.Status(ctx, a.Token, r2.ID)
		if err != nil {
			t.Fatal(err)
		}
		if status.Status == "uploading" {
			break
		}
		if i > 100 {
			t.Fatal("no upload lease")
		}
		time.Sleep(10 * time.Millisecond)
	}
	request("PUT", r2.Path, a.Token, "", data, 409, nil)
	if err = sessions.Logout(ctx, a.Token, "current"); err != nil {
		t.Fatal(err)
	}
	if _, err = wr.Write(data); err != nil {
		t.Fatal(err)
	}
	wr.Close()
	if err = <-done; !errors.Is(err, auth.ErrDenied) {
		t.Fatal("revocation ignored", err)
	}
	if err = db.pool.QueryRow(ctx, "SELECT count(*) FROM jobs WHERE release_id=$1", r2.ID).Scan(&jobs); err != nil || jobs != 0 {
		t.Fatal("unauthorized job")
	}
	_, err = db.pool.Exec(ctx, `UPDATE releases SET upload_expires_at=now()-interval '1 minute' WHERE id=$1 AND candidate_ref IS NULL`, r2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal("abandoned files not collected", len(entries), err)
	}

	t.Run("worker", func(t *testing.T) {
		workerTests(t, db, p, b.Token, in, data)
	})
}
