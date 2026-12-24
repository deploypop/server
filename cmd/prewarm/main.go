// Command prewarm watches one explicitly mapped application per worker.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/deploypop/server/internal/config"
	"github.com/deploypop/server/internal/postgres"
	"github.com/deploypop/server/internal/prewarm"
	"github.com/deploypop/server/internal/publisher"
)

func persist(file string, s prewarm.State) error {
	f, e := os.CreateTemp(filepath.Dir(file), ".warm-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if e = json.NewEncoder(f).Encode(s); e == nil {
		e = f.Sync()
	}
	if err := f.Close(); err != nil {
		return err
	}
	if e != nil {
		return e
	}
	return os.Rename(f.Name(), file)
}

func main() {
	app := flag.String("app", "", "single application UUID")
	snapshot := flag.Bool("snapshot", false, "print the current verified target (control host only)")
	site := flag.String("site", "", "expected HTTPS origin")
	cdn := flag.String("cdn", "", "dedicated CDN hostname")
	profile := flag.String("profile", "", "TCCLI profile")
	state := flag.String("state", "", "private absolute state file")
	source := flag.String("source", "", "optional trusted absolute executable returning a snapshot")
	after := flag.Int64("after", 0, "ignore releases through this ordinal")
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if *app == "" {
		log.Fatal("missing application")
	}
	var read func(context.Context) (prewarm.Target, error)
	if *source == "" {
		dsn, _ := config.DatabaseURL()
		db, e := postgres.Open(ctx, dsn)
		if e != nil {
			log.Fatal("database unavailable")
		}
		defer db.Close()
		q := publisher.Queue{DB: db}
		read = func(ctx context.Context) (prewarm.Target, error) { return q.WarmTarget(ctx, *app) }
		if *snapshot {
			ctx, stop := context.WithTimeout(ctx, 5*time.Second)
			defer stop()
			current, e := read(ctx)
			if e != nil || json.NewEncoder(os.Stdout).Encode(current) != nil {
				log.Fatal("no verified target")
			}
			return
		}
	} else {
		if !filepath.IsAbs(*source) || *snapshot {
			log.Fatal("invalid source")
		}
		read = func(ctx context.Context) (t prewarm.Target, e error) {
			ctx, stop := context.WithTimeout(ctx, 12*time.Second)
			defer stop()
			b, e := exec.CommandContext(ctx, *source).Output()
			if e == nil {
				e = json.Unmarshal(b, &t)
			}
			return
		}
	}
	if !prewarm.Valid(*app, *site, *cdn) || *profile == "" || !filepath.IsAbs(*state) || *after < 0 {
		log.Fatal("invalid prewarm configuration")
	}
	lock, e := os.OpenFile(*state+".lock", os.O_RDWR|os.O_CREATE, 0600)
	if e != nil || syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		log.Fatal("cannot lock state")
	}
	defer lock.Close()
	w := prewarm.Worker{App: *app, Site: *site, CDN: *cdn, After: *after, Cloud: prewarm.Tencent{Profile: *profile}, Current: read, Inspect: prewarm.Inspect,
		Save: func(s prewarm.State) error {
			if persist(*state, s) != nil {
				log.Fatal("cannot persist prewarm state")
			}
			return nil
		}}
	if b, e := os.ReadFile(*state); !errors.Is(e, os.ErrNotExist) {
		if e != nil || json.Unmarshal(b, &w.State) != nil {
			log.Fatal("cannot load state")
		}
	}
	log.Print("prewarm worker ready")
	for ctx.Err() == nil {
		tick, stop := context.WithTimeout(ctx, 60*time.Second)
		err := w.Tick(tick, time.Now())
		stop()
		if err != nil && ctx.Err() == nil {
			log.Print("unable to verify current release or task, checking again")
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}
