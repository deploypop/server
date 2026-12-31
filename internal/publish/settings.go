package publish

import (
	"context"
	"slices"

	"github.com/deploypop/server/internal/auth"
	"github.com/deploypop/server/internal/runtimecfg"
	"github.com/jackc/pgx/v5"
)

func (s *Service) RuntimeImport(ctx context.Context, token string) (map[string]bool, error) {
	if _, err := s.sessions.Me(ctx, token); err != nil {
		return nil, err
	}
	return map[string]bool{"runtime_import": s.PublisherEnabled && s.ConfigKey != nil}, nil
}

// The submitted selection is exhaustive. Omitted keys are removed on success.
type RuntimeConfig struct {
	Base string            `json:"base"`
	Keep []string          `json:"keep"`
	Set  runtimecfg.Values `json:"set"`
}

func (s *Service) configure(ctx context.Context, tx pgx.Tx, service, id string, change *RuntimeConfig, restore bool) error {
	var current, runtime string
	var names []string
	var encrypted []byte
	err := tx.QueryRow(ctx, `SELECT coalesce(s.verified_release_id::text,''),coalesce(old.runtime_names,'{}'),old.runtime_cipher,r.runtime
 FROM services s JOIN releases r ON r.service_id=s.id AND r.id=$2
 LEFT JOIN releases old ON old.id=s.verified_release_id AND old.service_id=s.id WHERE s.id=$1`, service, id).Scan(&current, &names, &encrypted, &runtime)
	if err != nil {
		return err
	}
	if change == nil && len(names) == 0 {
		return nil
	}
	if restore {
		change = &RuntimeConfig{Base: current, Keep: names, Set: runtimecfg.Values{}}
	}
	if change == nil || change.Base != current {
		return ErrConflict
	}
	if !s.PublisherEnabled || s.ConfigKey == nil || runtime != "node" && runtime != "go" || change.Set == nil || change.Keep == nil || !change.Set.Valid() {
		return auth.ErrInvalid
	}
	values := runtimecfg.Values{}
	for n, v := range change.Set {
		values[n] = v
	}
	if len(change.Keep) > 0 {
		old, e := s.ConfigKey.Open(service, current, encrypted)
		if e != nil || !slices.Equal(old.Names(), names) {
			return ErrConflict
		}
		for _, n := range change.Keep {
			if old[n] == "" || values[n] != "" {
				return auth.ErrInvalid
			}
			values[n] = old[n]
		}
	}
	b, e := s.ConfigKey.Seal(service, id, values)
	if e != nil {
		return auth.ErrInvalid
	}
	_, err = tx.Exec(ctx, "UPDATE releases SET runtime_configured=true,runtime_names=$2,runtime_cipher=$3 WHERE id=$1", id, append([]string{}, values.Names()...), b)
	return err
}
