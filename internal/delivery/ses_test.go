package delivery

import (
	"context"
	"errors"
	ses "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/ses/v20201002"
	"strings"
	"testing"
)

type fakeSES struct {
	request *ses.SendEmailRequest
	calls   int
	reject  bool
}

func (f *fakeSES) SendEmailWithContext(ctx context.Context, r *ses.SendEmailRequest) (*ses.SendEmailResponse, error) {
	f.request = r
	f.calls++
	if f.reject {
		return nil, errors.New("sensitive response")
	}
	id := "accepted"
	return &ses.SendEmailResponse{Response: &ses.SendEmailResponseParams{MessageId: &id}}, nil
}
func TestTriggerTemplate(t *testing.T) {
	s, err := NewSES("id", "key", "login@example.test", "42")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSES{}
	s.client = f
	if err = s.Send(t.Context(), "recipient@example.test", "01234567"); err != nil {
		t.Fatal(err)
	}
	r := f.request
	if f.calls != 1 || len(r.Destination) != 1 || *r.Destination[0] != "recipient@example.test" || *r.TriggerType != 1 || *r.Template.TemplateID != 42 || *r.Template.TemplateData != `{"code":"01234567"}` || r.Simple != nil || len(r.Cc)+len(r.Bcc) != 0 {
		t.Fatal("unexpected message")
	}
	f.reject = true
	if err = s.Send(t.Context(), "recipient@example.test", "12345678"); err == nil || strings.Contains(err.Error(), "sensitive") || f.calls != 2 {
		t.Fatal("failure leaked or retried")
	}
}
