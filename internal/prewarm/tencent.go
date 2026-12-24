package prewarm

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"regexp"
	"time"
)

type Tencent struct{ Profile string }

var errCloud = errors.New("CDN request failed")
var taskID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// Use the operator's TCCLI credential provider. Never put keys in arguments,
// copy them to the build or expose provider errors to the application.
func (c Tencent) call(ctx context.Context, out any, action string, params ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	args := append([]string{"cdn", action, "--profile", c.Profile, "--output", "json"}, params...)
	b, e := exec.CommandContext(ctx, "tccli", args...).Output()
	if e != nil || json.Unmarshal(b, out) != nil {
		return errCloud
	}
	return nil
}
func (c Tencent) Quota(ctx context.Context, n int) error {
	var r struct {
		UrlPush []struct {
			Area             string
			Available, Batch int
		}
	}
	if err := c.call(ctx, &r, "DescribePushQuota"); err != nil {
		return err
	}
	for _, q := range r.UrlPush {
		if q.Area == "overseas" && q.Available >= n && q.Batch >= n {
			return nil
		}
	}
	return errBudget
}
func (c Tencent) Push(ctx context.Context, urls []string) (string, error) {
	var r struct{ TaskId string }
	b, _ := json.Marshal(urls)
	if err := c.call(ctx, &r, "PushUrlsCache", "--Area", "overseas", "--Urls", string(b)); err != nil || !taskID.MatchString(r.TaskId) {
		return "", errCloud
	}
	return r.TaskId, nil
}

type Row struct{ TaskId, Url, Area, Status string }

func (c Tencent) Poll(ctx context.Context, task string) ([]Row, error) {
	var r struct{ PushLogs []Row }
	if err := c.call(ctx, &r, "DescribePushTasks", "--TaskId", task, "--Area", "overseas", "--Limit", "20"); err != nil {
		return nil, err
	}
	return r.PushLogs, nil
}
