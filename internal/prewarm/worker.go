package prewarm

import (
	"context"
	"errors"
	"log"
	"slices"
	"time"
)

type Provider interface {
	Quota(context.Context, int) error
	Push(context.Context, []string) (string, error)
	Poll(context.Context, string) ([]Row, error)
}
type State struct {
	Site, CDN, Day string
	Used           int
	// Baseline changes only after all entries succeed or the diff is empty.
	Baseline         Manifest
	Target           Target
	Status, Task     string
	Pending          []string
	Next             Manifest
	Attempts, Checks int
	Deadline         time.Time
}
type Worker struct {
	App, Site, CDN string
	After          int64
	Cloud          Provider
	Current        func(context.Context) (Target, error)
	Inspect        func(context.Context, Target, Manifest) (Manifest, error)
	Save           func(State) error
	State          State
}

func (w *Worker) save(s State, status string) error {
	s.Status = status
	if err := w.Save(s); err != nil {
		return err
	}
	if w.State.Status != status || w.State.Target != s.Target {
		log.Printf("v%d %s urls=%d attempt=%d daily=%d", s.Target.Ordinal, status, len(s.Pending), s.Attempts, s.Used)
	}
	w.State = s
	return nil
}

func changes(cdn string, prev, next Manifest) []string {
	var urls []string
	for k, h := range next {
		if prev[k] != h {
			urls = append(urls, "https://"+cdn+"/"+k+"?v="+h)
		}
	}
	slices.Sort(urls)
	return urls
}

func failures(task string, urls []string, rows []Row) ([]string, bool) {
	if len(rows) != len(urls) {
		return nil, false
	}
	seen := map[string]bool{}
	var failed []string
	for _, r := range rows {
		if r.TaskId != task || r.Area != "overseas" || !slices.Contains(urls, r.Url) || seen[r.Url] {
			return nil, false
		}
		seen[r.Url] = true
		switch r.Status {
		case "done":
		case "fail":
			failed = append(failed, r.Url)
		case "invalid":
			return urls, true
		default:
			return nil, false
		}
	}
	return failed, true
}

func (w *Worker) Tick(ctx context.Context, now time.Time) error {
	s := w.State
	if !Valid(w.App, w.Site, w.CDN) || (s.Site != "" && (s.Site != w.Site || s.CDN != w.CDN)) {
		return errOrigin
	}
	t, e := w.Current(ctx)
	if e != nil || t.App != w.App || t.Site != w.Site || !id.MatchString(t.Release) || t.Digest == "" {
		return errOrigin
	}
	if t.Ordinal <= w.After || t.Ordinal < s.Target.Ordinal {
		return nil
	}
	if t != s.Target {
		if t.Ordinal == s.Target.Ordinal {
			return errOrigin
		}
		s = State{Target: t, Site: w.Site, CDN: w.CDN, Day: s.Day, Used: s.Used, Baseline: s.Baseline, Status: "inspect"}
	}
	day := now.In(time.FixedZone("CST", 8*3600)).Format("2006-01-02")
	if s.Day != day {
		s.Day = day
		s.Used = 0
	}
	current := func() bool { live, e := w.Current(ctx); return e == nil && live == t }
	switch s.Status {
	case "inspect":
		next, e := w.Inspect(ctx, t, s.Baseline)
		if e != nil {
			if errors.Is(e, errBudget) {
				return w.save(s, "budget")
			}
			s.Checks++
			if s.Checks >= 3 {
				return w.save(s, "origin_failed")
			}
			return w.save(s, "inspect")
		}
		s.Checks = 0
		s.Next = next
		s.Pending = changes(w.CDN, s.Baseline, next)
		if len(s.Pending) == 0 {
			if !current() {
				return errOrigin
			}
			s.Baseline = next
			return w.save(s, "unchanged")
		}
	case "poll":
		if !now.Before(s.Deadline) {
			return w.save(s, "timeout")
		}
		rows, e := w.Cloud.Poll(ctx, s.Task)
		if e != nil {
			return e
		}
		failed, complete := failures(s.Task, s.Pending, rows)
		if !complete {
			return nil
		}
		if !current() {
			return errOrigin
		}
		if len(failed) == 0 {
			s.Baseline = s.Next
			return w.save(s, "done")
		}
		for _, row := range rows {
			if row.Status == "invalid" {
				return w.save(s, "invalid")
			}
		}
		if s.Attempts >= 2 {
			return w.save(s, "failed")
		}
		s.Pending = failed
		s.Task = ""
		return w.save(s, "retry")
	case "retry":
	case "submitting":
		// The API has no idempotency token. A crash here requires reconciliation.
		return w.save(s, "unknown")
	default:
		return nil
	}
	n := len(s.Pending)
	if n == 0 || n > MaxBatch || s.Used+n > 48 {
		return w.save(s, "budget")
	}
	if err := w.Cloud.Quota(ctx, n); err != nil {
		if errors.Is(err, errBudget) {
			return w.save(s, "budget")
		}
		s.Checks++
		if s.Checks >= 3 {
			return w.save(s, "quota_failed")
		}
		return w.save(s, "retry")
	}
	if !current() {
		return errOrigin
	}
	s.Used += n
	s.Attempts++
	s.Checks = 0
	if err := w.save(s, "submitting"); err != nil {
		return err
	}
	task, err := w.Cloud.Push(ctx, s.Pending)
	if err != nil {
		return w.save(s, "unknown")
	}
	s.Task = task
	s.Deadline = now.Add(3 * time.Minute)
	return w.save(s, "poll")
}
