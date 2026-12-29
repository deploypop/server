//go:build integration

package postgres

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/deploypop/server/internal/gateway"
	"github.com/deploypop/server/internal/publish"
)

func testTraffic(t *testing.T, db *Store, s *publish.Service, token, app, release string) {
	t.Helper()
	ctx := t.Context()
	now := time.Now().In(time.FixedZone("HKT", 8*3600))
	today := now.Format(time.DateOnly)
	mobile := gateway.View{Day: today, App: app, Release: release, Slot: 7, Device: "mobile"}
	desktop := mobile
	desktop.Device = "desktop"
	desktop.Slot = 65535
	record := func(views ...gateway.View) int {
		b, _ := json.Marshal(views)
		r := httptest.NewRequest("POST", "/views", bytes.NewReader(b))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.Routes().ServeHTTP(w, r)
		return w.Code
	}
	wrong := mobile
	wrong.Day = now.AddDate(0, 0, 1).Format(time.DateOnly)
	if record(wrong) != 400 || record() != 400 {
		t.Fatal("invalid batch accepted")
	}
	wrong = mobile
	wrong.Release = app
	if record(mobile, mobile, desktop, wrong) != 204 {
		t.Fatal("traffic batch rejected")
	}
	ch := make(chan int, 2)
	for range 2 {
		go func() { ch <- record(mobile, desktop) }()
	}
	for range 2 {
		if <-ch != 204 {
			t.Fatal("concurrent write failed")
		}
	}
	_, err := db.pool.Exec(ctx, `INSERT INTO app_traffic(app_id,day,views,mobile,desktop,slots)
 VALUES($1,(now() AT TIME ZONE 'Asia/Hong_Kong')::date-8,2,0,0,B'1'::bit(65536))`, app)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	var cleared bool
	if err = db.pool.QueryRow(ctx, "SELECT slots IS NULL FROM app_traffic WHERE app_id=$1 ORDER BY day LIMIT 1", app).Scan(&cleared); err != nil || !cleared {
		t.Fatal("expired bitmap", err)
	}
	traffic, err := s.Analytics(ctx, token, app)
	if err != nil || traffic.Total != 9 || len(traffic.Days) != 7 {
		t.Fatal(traffic, err)
	}
	for i, v := range traffic.Days {
		if v.Day != now.AddDate(0, 0, i-6).Format(time.DateOnly) {
			t.Fatal("calendar gap")
		}
		if i < 6 && (v.Views != 0 || v.Visitors != 0) {
			t.Fatal("expected zero")
		}
	}
	v := traffic.Days[6]
	if v.Visitors != 2 || v.Mobile != 4 || v.Desktop != 3 || v.Other != 0 || v.Views != 7 {
		t.Fatal("counts", v)
	}
	a, err := s.Get(ctx, token, app)
	if err != nil || a.TodayViews != 7 {
		t.Fatal("summary mismatch", err)
	}
}
