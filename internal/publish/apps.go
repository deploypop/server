// Package publish registers applications and delivers verified source to the build queue.
package publish

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/deploypop/server/internal/appquota"
	"github.com/deploypop/server/internal/auth"
	"github.com/deploypop/server/internal/build"
	"github.com/deploypop/server/internal/gateway"
	"github.com/deploypop/server/internal/runtimecfg"
	"github.com/jackc/pgx/v5"
)

const MaxZIP = 25 << 20

var (
	ErrConflict = errors.New("request conflict")
	ErrLarge    = errors.New("upload too large")
	ErrContent  = errors.New("invalid source")
	ErrExpired  = errors.New("upload expired")
	validID     = regexp.MustCompile("^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$")
	validKey    = regexp.MustCompile("^[A-Za-z0-9_-]{16,128}$")
	sqliteFile  = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9_-]{0,62}[.](db|sqlite|sqlite3)$")
	validDigest = regexp.MustCompile("^[a-f0-9]{64}$")
)

type Service struct {
	ConfigKey        *runtimecfg.Key
	Domains          *DomainConfig
	sessions         *auth.Service
	db               auth.DB
	root             string
	mirror           string
	sourceIDs        map[string]os.FileInfo
	slots            chan struct{}
	WorkerEnabled    bool
	PublisherEnabled bool
}

type App struct {
	RuntimeNames  []string `json:"runtime_names,omitempty"`
	Generation    int64    `json:"generation"`
	Availability  string   `json:"availability"`
	Persistent    bool     `json:"has_data"`
	TodayViews    int64    `json:"today_views"`
	Subdomain     string   `json:"subdomain,omitempty"`
	ImportBlocked bool     `json:"migration_blocked,omitempty"`
	AttachmentDir string   `json:"attachment_dir,omitempty"`
	Engine        string   `json:"database_engine,omitempty"`
	SQLite        string   `json:"sqlite_file,omitempty"`
	Latest        string   `json:"latest_release_id,omitempty"`
	ID            string   `json:"app_id"`
	Name          string   `json:"name"`
	Hostname      string   `json:"hostname"`
	Active        string   `json:"active_release_id,omitempty"`
	ActiveStatus  string   `json:"active_status,omitempty"`
	Verified      string   `json:"verified_release_id,omitempty"`
}
type Create struct {
	Runtime   string `json:"runtime,omitempty"`
	Subdomain string `json:"subdomain,omitempty"`
	Name      string `json:"name"`
}
type Register struct {
	Config    *RuntimeConfig `json:"runtime_config,omitempty"`
	Migration string         `json:"migration_sha256,omitempty"`
	Engine    string         `json:"database_engine,omitempty"`
	SQLite    string         `json:"sqlite_file,omitempty"`
	Runtime   string         `json:"runtime"`
	SHA       string         `json:"source_sha256"`
	Bytes     int64          `json:"size_bytes"`
	Replace   string         `json:"replace_release_id,omitempty"`
}
type Release struct {
	Configured bool       `json:"runtime_configured,omitempty"`
	Migration  string     `json:"migration_sha256,omitempty"`
	Received   bool       `json:"migration_received,omitempty"`
	Engine     string     `json:"database_engine,omitempty"`
	SQLite     string     `json:"sqlite_file,omitempty"`
	Publisher  bool       `json:"publisher_enabled,omitempty"`
	URL        string     `json:"url,omitempty"`
	Current    int64      `json:"verified_ordinal,omitempty"`
	Restored   int64      `json:"restored_from,omitempty"`
	Image      string     `json:"image_digest,omitempty"`
	Error      string     `json:"error_code,omitempty"`
	Worker     bool       `json:"build_enabled,omitempty"`
	Hits       int        `json:"cache_hits"`
	Downloads  int        `json:"downloads"`
	Millis     int64      `json:"build_ms"`
	ID         string     `json:"release_id"`
	AppID      string     `json:"app_id"`
	Ordinal    int64      `json:"ordinal"`
	Status     string     `json:"status"`
	Runtime    string     `json:"runtime"`
	SHA        string     `json:"source_sha256,omitempty"`
	Bytes      int64      `json:"size_bytes,omitempty"`
	Expires    *time.Time `json:"upload_expires_at,omitempty"`
	Path       string     `json:"upload_path,omitempty"`
	Verified   string     `json:"verified_release_id,omitempty"`
}

func fingerprint(v any) []byte {
	data, _ := json.Marshal(v)
	sum := sha256.Sum256(data)
	return sum[:]
}

func (s *Service) Create(ctx context.Context, token, key string, in Create) (App, error) {
	if _, ok := build.PluginFor(in.Runtime); in.Runtime != "" && !ok {
		return App{}, auth.ErrInvalid
	}
	in.Name = strings.TrimSpace(in.Name)
	if (in.Subdomain != "" && !gateway.ValidLabel(in.Subdomain)) || !validKey.MatchString(key) || in.Name == "" || utf8.RuneCountInString(in.Name) > 128 || strings.IndexFunc(in.Name, unicode.IsControl) >= 0 {
		return App{}, auth.ErrInvalid
	}
	var out App
	err := s.sessions.WithIdentity(ctx, token, func(tx pgx.Tx, me auth.Identity) error {
		var id string
		hash := fingerprint(in)
		err := tx.QueryRow(ctx, `INSERT INTO apps(workspace_id,created_by,name,create_key,request_hash,subdomain)
    VALUES($1,$2,$3,$4,$5,nullif($6,'')) ON CONFLICT (workspace_id,created_by,create_key) DO NOTHING RETURNING id::text`,
			me.WorkspaceID, me.UserID, in.Name, key, hash, in.Subdomain).Scan(&id)
		err = labelConflict(err)
		if errors.Is(err, pgx.ErrNoRows) {
			var prev []byte
			err = tx.QueryRow(ctx, `SELECT id::text,request_hash FROM apps WHERE workspace_id=$1 AND created_by=$2 AND create_key=$3 AND status='active'`, me.WorkspaceID, me.UserID, key).Scan(&id, &prev)
			if errors.Is(err, pgx.ErrNoRows) {
				return auth.ErrNotFound
			}
			if err != nil {
				return err
			}
			if !bytes.Equal(hash, prev) {
				return ErrConflict
			}
		} else if err == nil {
			if s.sessions.HostedCreator(me.Email) {
				if err := appquota.Check(ctx, tx, me.WorkspaceID, id, in.Runtime); err != nil {
					return err
				}
			}
			// An opaque reservation, never a claim that DNS or a live route exists.
			_, err = tx.Exec(ctx, `INSERT INTO services(workspace_id,app_id,hostname) VALUES($1,$2,$3)`, me.WorkspaceID, id, id+".apps.invalid")
		}
		if err != nil {
			return err
		}
		out, err = app(ctx, tx, me, id)
		return err
	})
	return out, err
}

const appQuery = `SELECT coalesce((SELECT runtime_names FROM releases WHERE id=s.verified_release_id AND service_id=s.id),'{}'),s.generation, CASE
 WHEN s.verified_release_id IS NULL THEN 'unpublished'
 WHEN s.desired_state<>'sleeping' THEN 'online'
 WHEN change.state IN ('queued','leased') THEN CASE change.kind WHEN 'sleep' THEN 'pausing' ELSE 'resuming' END
 WHEN change.state='failed' THEN CASE change.kind WHEN 'sleep' THEN 'pause_failed' ELSE 'resume_failed' END
 ELSE 'offline' END, (EXISTS(SELECT FROM service_storage WHERE service_id=s.id)
 OR EXISTS(SELECT FROM service_databases WHERE service_id=s.id)
 OR EXISTS(SELECT FROM service_imports WHERE service_id=s.id)),coalesce(t.views,0),coalesce(a.subdomain,''),EXISTS(SELECT FROM service_imports i JOIN releases ri ON ri.id=i.release_id WHERE i.service_id=s.id AND i.ready_at IS NULL AND ri.status='failed'),
 coalesce((SELECT attachment_dir FROM service_imports WHERE service_id=s.id AND ready_at IS NOT NULL),''),
 coalesce((SELECT engine FROM service_databases WHERE service_id=s.id),''),coalesce((SELECT sqlite_file FROM service_storage WHERE service_id=s.id),''),coalesce((SELECT id::text FROM releases WHERE service_id=s.id AND runtime IS NOT NULL ORDER BY ordinal DESC LIMIT 1),''),a.id::text,a.name,s.hostname,coalesce(r.id::text,''),coalesce(r.status,''),coalesce(s.verified_release_id::text,'')
 FROM apps a JOIN services s ON s.app_id=a.id
 LEFT JOIN jobs change ON change.service_id=s.id AND change.dedupe_key='availability:'||s.generation::text AND change.kind IN ('sleep','wake')
 LEFT JOIN app_traffic t ON t.app_id=a.id AND t.day=(now() AT TIME ZONE 'Asia/Hong_Kong')::date
 LEFT JOIN releases r ON r.service_id=s.id AND r.status IN ('uploading','queued','building','built','deploying','verifying')
 WHERE a.workspace_id=$1 AND a.status='active'`

func app(ctx context.Context, tx pgx.Tx, me auth.Identity, id string) (App, error) {
	var out App
	if !validID.MatchString(id) {
		return out, auth.ErrNotFound
	}
	err := tx.QueryRow(ctx, appQuery+" AND a.id=$2", me.WorkspaceID, id).Scan(&out.RuntimeNames, &out.Generation, &out.Availability, &out.Persistent, &out.TodayViews, &out.Subdomain, &out.ImportBlocked, &out.AttachmentDir, &out.Engine, &out.SQLite, &out.Latest, &out.ID, &out.Name, &out.Hostname, &out.Active, &out.ActiveStatus, &out.Verified)
	if errors.Is(err, pgx.ErrNoRows) {
		err = auth.ErrNotFound
	}
	return out, err
}

func (s *Service) Get(ctx context.Context, token, id string) (App, error) {
	var out App
	err := s.sessions.WithIdentity(ctx, token, func(tx pgx.Tx, me auth.Identity) error {
		var err error
		out, err = app(ctx, tx, me, id)
		return err
	})
	return out, err
}

func (s *Service) List(ctx context.Context, token string) ([]App, error) {
	var out []App
	err := s.sessions.WithIdentity(ctx, token, func(tx pgx.Tx, me auth.Identity) error {
		rows, err := tx.Query(ctx, appQuery+" ORDER BY a.created_at DESC,a.id", me.WorkspaceID)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, pgx.RowToStructByPos[App])
		return err
	})
	return out, err
}

func release(ctx context.Context, tx pgx.Tx, me auth.Identity, id string) (Release, error) {
	var r Release
	if !validID.MatchString(id) {
		return r, auth.ErrNotFound
	}
	err := tx.QueryRow(ctx, `SELECT r.runtime_configured,coalesce(r.migration_sha256,''),r.migration_received,coalesce(r.database_engine,''),coalesce(r.sqlite_file,''),r.id::text,a.id::text,r.ordinal,
  CASE WHEN r.status<>'uploading' THEN r.status
       WHEN r.upload_lease_until>clock_timestamp() THEN 'uploading'
       WHEN r.upload_expires_at<=clock_timestamp() THEN 'expired'
       ELSE 'waiting_upload' END, r.runtime,coalesce(substr(r.source_digest,8),''),coalesce(r.source_bytes,0),r.upload_expires_at,
 coalesce(s.site_url,''),coalesce((select ordinal from releases where id=s.verified_release_id),0),coalesce((select ordinal from releases where id=r.restore_from),0),coalesce(r.image_digest,''),coalesce(r.error_code,''),coalesce(r.cache_hits,0),coalesce(r.downloads,0),coalesce(r.build_ms,0),
  coalesce(s.verified_release_id::text,'')
 FROM releases r JOIN services s ON s.id=r.service_id JOIN apps a ON a.id=s.app_id
 WHERE r.id=$1 AND r.workspace_id=$2 AND a.status='active' AND r.runtime IS NOT NULL`, id, me.WorkspaceID).
		Scan(&r.Configured, &r.Migration, &r.Received, &r.Engine, &r.SQLite, &r.ID, &r.AppID, &r.Ordinal, &r.Status, &r.Runtime, &r.SHA, &r.Bytes, &r.Expires, &r.URL, &r.Current, &r.Restored, &r.Image, &r.Error, &r.Hits, &r.Downloads, &r.Millis, &r.Verified)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, auth.ErrNotFound
	}
	if r.Status == "waiting_upload" {
		r.Path = "/v1/releases/" + id + "/source"
	}
	return r, err
}

func (s *Service) Status(ctx context.Context, token, id string) (Release, error) {
	var out Release
	err := s.sessions.WithIdentity(ctx, token, func(tx pgx.Tx, me auth.Identity) error {
		var err error
		out, err = release(ctx, tx, me, id)
		return err
	})
	return out, err
}

func (s *Service) Register(ctx context.Context, token, appID, key string, in Register) (Release, error) {
	if !validID.MatchString(appID) {
		return Release{}, auth.ErrNotFound
	}
	if !validKey.MatchString(key) || !validDigest.MatchString(in.SHA) || in.Bytes < 1 || (in.Replace != "" && !validID.MatchString(in.Replace)) {
		return Release{}, auth.ErrInvalid
	}
	if in.Migration != "" && (!validDigest.MatchString(in.Migration) || in.Engine == "" && in.SQLite == "" || !s.PublisherEnabled) {
		return Release{}, auth.ErrInvalid
	}
	if in.Bytes > MaxZIP {
		return Release{}, ErrLarge
	}
	plugin, ok := build.PluginFor(in.Runtime)
	if !ok {
		return Release{}, ErrContent
	}
	if in.Engine != "" && (!plugin.Storage || in.SQLite != "" || (in.Engine != "mysql" && in.Engine != "postgresql")) {
		return Release{}, auth.ErrInvalid
	}
	if in.SQLite != "" && (!plugin.Storage || !sqliteFile.MatchString(in.SQLite)) {
		return Release{}, auth.ErrInvalid
	}

	var out Release
	err := s.sessions.WithIdentity(ctx, token, func(tx pgx.Tx, me auth.Identity) error {
		var service, id string
		err := tx.QueryRow(ctx, `SELECT s.id::text FROM services s JOIN apps a ON s.app_id=a.id
   WHERE a.id=$1 AND a.workspace_id=$2 AND a.status='active' FOR UPDATE OF s,a`, appID, me.WorkspaceID).Scan(&service)
		if errors.Is(err, pgx.ErrNoRows) {
			return auth.ErrNotFound
		}
		if err != nil {
			return err
		}
		hash := fingerprint(in)
		if in.Config != nil {
			if s.ConfigKey == nil {
				return auth.ErrInvalid
			}
			hash = s.ConfigKey.Fingerprint(service, key, hash)
		}
		var prev []byte
		err = tx.QueryRow(ctx, "SELECT id::text,request_hash FROM releases WHERE service_id=$1 AND actor_id=$2 AND request_key=$3", service, me.UserID, key).Scan(&id, &prev)
		if err == nil {
			if !bytes.Equal(hash, prev) {
				return ErrConflict
			}
			out, err = release(ctx, tx, me, id)
			return err
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var mismatch bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM services WHERE id=$1 AND desired_state='sleeping')
 OR EXISTS(SELECT FROM service_storage WHERE service_id=$1 AND sqlite_file<>$2)
 OR EXISTS(SELECT FROM service_databases WHERE service_id=$1 AND engine<>$3)
 OR EXISTS(SELECT FROM service_imports WHERE service_id=$1 AND ready_at IS NULL)
 OR ($4<>'' AND (EXISTS(SELECT FROM services WHERE id=$1 AND (generation<>0 OR verified_release_id IS NOT NULL))
 OR EXISTS(SELECT FROM service_storage WHERE service_id=$1) OR EXISTS(SELECT FROM service_databases WHERE service_id=$1)
 OR EXISTS(SELECT FROM service_imports WHERE service_id=$1)))`, service, in.SQLite, in.Engine, in.Migration).Scan(&mismatch); err != nil {
			return err
		}
		if mismatch {
			return ErrConflict
		}
		if s.sessions.HostedCreator(me.Email) {
			if err = appquota.Check(ctx, tx, me.WorkspaceID, appID, in.Runtime); err != nil {
				return err
			}
		}
		if err = replacePending(ctx, tx, service, in.Replace); err != nil {
			return err
		}
		// Reserve queue capacity before receiving bytes. Retrying a known
		// request or replacing the same unclaimed slot needs no extra capacity.
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(73,1)"); err != nil {
			return err
		}
		var pending int
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM releases WHERE status IN ('uploading','queued') AND runtime IS NOT NULL").Scan(&pending); err != nil {
			return err
		}
		if pending >= 10 {
			return auth.ErrLimited
		}
		err = tx.QueryRow(ctx, `INSERT INTO releases(workspace_id,service_id,actor_id,session_id,ordinal,request_key,request_hash,runtime,source_digest,source_bytes,policy_version,status,upload_expires_at,sqlite_file,database_engine,migration_sha256,workload,plugin_revision)
   SELECT $1,$2,$3,$4,coalesce(max(ordinal),0)+1,$5,$6,$7,$8,$9,1,'uploading',now()+interval '15 minutes',nullif($10,''),nullif($11,''),nullif($12,''),$13,$14
   FROM releases WHERE service_id=$2 RETURNING id::text`, me.WorkspaceID, service, me.UserID, me.SessionID, key, hash, in.Runtime, "sha256:"+in.SHA, in.Bytes, in.SQLite, in.Engine, in.Migration, plugin.Kind, plugin.Revision).Scan(&id)
		if err != nil {
			return err
		}
		if err = s.configure(ctx, tx, service, id, in.Config, false); err != nil {
			return err
		}
		out, err = release(ctx, tx, me, id)
		return err
	})
	return out, err
}

// Replacing pending work is explicit and conditional on the exact release shown
// at confirmation. A builder that has already claimed its job wins the race.
func replacePending(ctx context.Context, tx pgx.Tx, service, expected string) error {
	var id, state string
	var busy bool
	err := tx.QueryRow(ctx, `SELECT id::text,status,coalesce(upload_lease_until>clock_timestamp(),false)
  FROM releases WHERE service_id=$1 AND status IN ('uploading','queued','building','built','deploying','verifying') FOR UPDATE`, service).Scan(&id, &state, &busy)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if id != expected || busy || state != "uploading" && state != "queued" && state != "built" {
		return ErrConflict
	}
	if state == "queued" || state == "built" {
		kind := "build"
		if state == "built" {
			kind = "deploy"
		}
		tag, err := tx.Exec(ctx, "UPDATE jobs SET state='cancelled' WHERE release_id=$1 AND kind=$2 AND state='queued' AND attempt=0", id, kind)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrConflict
		}
	}
	_, err = tx.Exec(ctx, `UPDATE releases SET status='cancelled',error_code='SUPERSEDED',source_expires_at=now(),candidate_ref=NULL,upload_lease_until=NULL WHERE id=$1`, id)
	return err
}
