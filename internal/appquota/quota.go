// Package appquota counts application identities, not releases or devices.
package appquota

import (
	"context"
	"errors"

	"github.com/deploypop/server/internal/build"
	"github.com/jackc/pgx/v5"
)

const (
	staticLimit  = 10
	backendLimit = 1
	appLimit     = staticLimit + backendLimit
)

var (
	ErrStatic  = errors.New("static app limit")
	ErrBackend = errors.New("backend app limit")
	ErrApps    = errors.New("application ID limit")
)

type Usage struct {
	Apps         int `json:"apps"`
	AppLimit     int `json:"app_limit"`
	Static       int `json:"static"`
	StaticLimit  int `json:"static_limit"`
	Backend      int `json:"backend"`
	BackendLimit int `json:"backend_limit"`
}

// The current release continues to consume its slot while another class is
// staged. A failed first attempt frees the class unless it left persistent
// resources behind. Both an existing binding and a pending release count once.
const usageSQL = `WITH occupancy AS (
 SELECT a.id,
    (live.workload='static' OR pending.workload='static') AS has_static,
    (live.workload='web' OR pending.workload='web' OR b.service_id IS NOT NULL
        OR d.service_id IS NOT NULL OR i.service_id IS NOT NULL) AS has_backend
 FROM apps a
 LEFT JOIN services s ON s.app_id=a.id
 LEFT JOIN releases live ON live.id=s.verified_release_id
 LEFT JOIN releases pending ON pending.service_id=s.id
    AND pending.status IN ('uploading','queued','building','built','deploying','verifying')
 LEFT JOIN service_storage b ON b.service_id=s.id
 LEFT JOIN service_databases d ON d.service_id=s.id
 LEFT JOIN service_imports i ON i.service_id=s.id
 WHERE a.workspace_id=$1 AND a.status NOT IN ('deleting','deleted')
)
SELECT count(*),count(*) FILTER (WHERE has_static),count(*) FILTER (WHERE has_backend),
   count(*) FILTER (WHERE has_static AND id::text=$2)>0,
   count(*) FILTER (WHERE has_backend AND id::text=$2)>0
 FROM occupancy`

func read(ctx context.Context, tx pgx.Tx, workspace, app string) (*Usage, bool, bool, error) {
	u := &Usage{AppLimit: appLimit, StaticLimit: staticLimit, BackendLimit: backendLimit}
	var static, backend bool
	err := tx.QueryRow(ctx, usageSQL, workspace, app).Scan(&u.Apps, &u.Static, &u.Backend, &static, &backend)
	return u, static, backend, err
}

func Current(ctx context.Context, tx pgx.Tx, workspace string) (*Usage, error) {
	u, _, _, err := read(ctx, tx, workspace, "")
	return u, err
}

// Lock serializes changes to a workspace's occupied slots, including deletion.
func Lock(ctx context.Context, tx pgx.Tx, workspace string) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,75))", workspace)
	return err
}

// Check runs in the transaction writing the app or release. Take the lock in
// a separate statement so a waiter sees the prior commit at READ COMMITTED.
// An empty runtime denotes a newly inserted, still untyped application ID.
func Check(ctx context.Context, tx pgx.Tx, workspace, app, runtime string) error {
	if err := Lock(ctx, tx, workspace); err != nil {
		return err
	}
	u, static, backend, err := read(ctx, tx, workspace, app)
	if err != nil {
		return err
	}
	if u.Apps > appLimit && (runtime == "" || (!static && !backend)) {
		return ErrApps
	}
	plugin, _ := build.PluginFor(runtime)
	if runtime != "" && plugin.Kind == "" {
		return errors.New("unknown plugin")
	}
	switch plugin.Kind {
	case "":
	case "static":
		if !static && u.Static >= staticLimit {
			return ErrStatic
		}
	case "web":
		if !backend && u.Backend >= backendLimit {
			return ErrBackend
		}
	default:
		return errors.New("unknown quota class")
	}
	return nil
}
