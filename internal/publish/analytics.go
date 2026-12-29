package publish

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"time"

	"github.com/deploypop/server/internal/auth"
	"github.com/deploypop/server/internal/gateway"
	"github.com/jackc/pgx/v5"
)

type TrafficDay struct {
	Day      string `json:"day"`
	Views    int64  `json:"views"`
	Visitors int64  `json:"visitors"`
	Mobile   int64  `json:"mobile"`
	Desktop  int64  `json:"desktop"`
	Other    int64  `json:"other"`
}
type Traffic struct {
	Since string       `json:"since"`
	Total int64        `json:"total"`
	Days  []TrafficDay `json:"days"`
}

// The only writer is the private routing socket. Recheck the app/release pair
// even when a delayed sample arrives after a version switch.
func (s *Service) recordViews(w http.ResponseWriter, r *http.Request) {
	var batch []gateway.View
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32768))
	d.DisallowUnknownFields()
	if r.Header.Get("Content-Type") != "application/json" || d.Decode(&batch) != nil || d.Decode(new(any)) != io.EOF || len(batch) == 0 || len(batch) > gateway.MaxViews {
		w.WriteHeader(400)
		return
	}
	now := time.Now().In(time.FixedZone("HKT", 8*3600))
	today, yesterday := now.Format(time.DateOnly), now.AddDate(0, 0, -1).Format(time.DateOnly)
	for _, v := range batch {
		if !validID.MatchString(v.App) || !validID.MatchString(v.Release) || (v.Day != today && v.Day != yesterday) || (v.Device != "mobile" && v.Device != "desktop" && v.Device != "other") {
			w.WriteHeader(400)
			return
		}
	}
	data, _ := json.Marshal(batch)
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO app_traffic(app_id,day,views,mobile,desktop,slots)
 SELECT a.id,v.day,count(*),count(*) FILTER(WHERE v.device='mobile'),count(*) FILTER(WHERE v.device='desktop'),
        bit_or(set_bit(B'0'::bit(65536),v.slot,1))
 FROM jsonb_to_recordset($1::jsonb) AS v(app uuid,release uuid,day date,device text,slot integer)
 JOIN apps a ON a.id=v.app AND a.status='active'
 JOIN services s ON s.app_id=a.id
 JOIN releases r ON r.id=v.release AND r.service_id=s.id AND r.status='verified'
 GROUP BY a.id,v.day ORDER BY a.id,v.day
 ON CONFLICT (app_id,day) DO UPDATE SET
 views=app_traffic.views+excluded.views, mobile=app_traffic.mobile+excluded.mobile,
 desktop=app_traffic.desktop+excluded.desktop, slots=app_traffic.slots | excluded.slots`, data)
		return err
	})
	if err != nil {
		w.WriteHeader(503)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Linear counting for a daily bitmap. Collisions and shared devices make this an estimate.
func uniqueEstimate(used, views int64) int64 {
	const size = 65536
	if used >= size {
		return min(views, int64(math.Round(size*math.Log(size))))
	}
	return min(views, int64(math.Round(-size*math.Log1p(-float64(used)/size))))
}

func (s *Service) Analytics(ctx context.Context, token, id string) (Traffic, error) {
	var out Traffic
	err := s.sessions.WithIdentity(ctx, token, func(tx pgx.Tx, me auth.Identity) error {
		if _, err := app(ctx, tx, me, id); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `WITH bounds AS (
   SELECT (now() AT TIME ZONE 'Asia/Hong_Kong')::date AS today,
    (greatest((SELECT applied_at FROM schema_migrations WHERE name='migrations/012_app_traffic.sql'),
      (SELECT min(d.verified_at) FROM deployments d JOIN services s ON s.id=d.service_id WHERE s.app_id=$1))
      AT TIME ZONE 'Asia/Hong_Kong')::date AS since
  ), days AS (SELECT today-i AS day,since FROM bounds,generate_series(0,6) i)
  SELECT days.day::text,days.since::text,coalesce(t.views,0),coalesce(bit_count(t.slots),0),
      coalesce(t.mobile,0),coalesce(t.desktop,0),
      (SELECT coalesce(sum(views),0)::bigint FROM app_traffic WHERE app_id=$1)
  FROM days LEFT JOIN app_traffic t ON t.app_id=$1 AND t.day=days.day ORDER BY days.day`, id)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var v TrafficDay
			var used int64
			if err := rows.Scan(&v.Day, &out.Since, &v.Views, &used, &v.Mobile, &v.Desktop, &out.Total); err != nil {
				return err
			}
			v.Visitors = uniqueEstimate(used, v.Views)
			v.Other = v.Views - v.Mobile - v.Desktop
			out.Days = append(out.Days, v)
		}
		return rows.Err()
	})
	return out, err
}
