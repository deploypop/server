package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common/profile"
	ses "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/ses/v20201002"
)

type singleSender interface {
	SendEmailWithContext(context.Context, *ses.SendEmailRequest) (*ses.SendEmailResponse, error)
}

type SES struct {
	client   singleSender
	from     string
	template uint64
}

func NewSES(id, key, from, template string) (*SES, error) {
	a, e := mail.ParseAddress(from)
	n, err := strconv.ParseUint(template, 10, 64)
	if e != nil || a.Address != from || strings.ContainsAny(from, "\r\n") || n == 0 || err != nil || id == "" || key == "" {
		return nil, errors.New("invalid SES configuration")
	}
	cfg := profile.NewClientProfile()
	cfg.HttpProfile.ReqTimeout = 7
	cfg.NetworkFailureMaxRetries = 0
	cfg.RateLimitExceededMaxRetries = 0
	cfg.UnsafeRetryOnConnectionFailure = false
	c, err := ses.NewClient(common.NewCredential(id, key), "ap-hongkong", cfg)
	if err != nil {
		return nil, errors.New("SES initialization failed")
	}
	return &SES{c, from, n}, nil
}

func (s *SES) Send(ctx context.Context, to, code string) error {
	ctx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	data, err := json.Marshal(map[string]string{"code": code})
	if err != nil {
		return errors.New("cannot encode login mail")
	}
	r := ses.NewSendEmailRequest()
	r.FromEmailAddress = common.StringPtr("DeployPop <" + s.from + ">")
	r.Destination = common.StringPtrs([]string{to})
	r.Subject = common.StringPtr("DeployPop 登录验证码 / Sign-in code")
	r.Template = &ses.Template{TemplateID: common.Uint64Ptr(s.template), TemplateData: common.StringPtr(string(data))}
	r.TriggerType = common.Uint64Ptr(1)
	r.Unsubscribe = common.StringPtr("0")
	res, err := s.client.SendEmailWithContext(ctx, r)
	// A transport error can include request data. Never log it or retry.
	if err != nil || res == nil || res.Response == nil || res.Response.MessageId == nil || *res.Response.MessageId == "" {
		return errors.New("SES delivery unconfirmed")
	}
	return nil
}
