// Package delivery separates production SMTP from the disposable dev inbox.
package delivery

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/mail"
	"net/smtp"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type Inbox string
type SMTP struct {
	address, user, password, from, host string
	roots                               *x509.CertPool
}

func NewSMTP(addr, user, password, from string) (SMTP, error) {
	host, port, err := net.SplitHostPort(addr)
	a, e := mail.ParseAddress(from)
	if err != nil || host == "" || port == "" || user == "" || password == "" || e != nil || from != a.Address || strings.ContainsAny(from, "\r\n") {
		return SMTP{}, errors.New("invalid SMTP configuration")
	}
	return SMTP{address: addr, user: user, password: password, from: from, host: host}, nil
}

func message(from, to, code string) []byte {
	return []byte("From: DeployPop <" + from + ">\r\nTo: " + to + "\r\nDate: " + time.Now().Format(time.RFC1123Z) +
		"\r\nSubject: DeployPop sign-in code\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n" +
		"DeployPop 登录验证码 / Sign-in code: " + code + "\r\n\r\n请在 5 分钟内回到发起登录的终端输入。不要转发此码。若非本人操作，请忽略。\r\n" +
		"Use within 5 minutes in the terminal that requested it. Do not share this code. Ignore this message if you did not request it.\r\n")
}

func (d Inbox) Send(_ context.Context, to, code string) error {
	// Write first, then publish atomically to the owner-only test mailbox.
	name := filepath.Join(string(d), rand.Text())
	if err := os.WriteFile(name, message("login@example.test", to, code), 0600); err != nil {
		return err
	}
	return os.Rename(name, name+".eml")
}

func (s SMTP) Send(ctx context.Context, to, code string) error {
	ctx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	d := tls.Dialer{Config: &tls.Config{ServerName: s.host, RootCAs: s.roots, MinVersion: tls.VersionTLS12}}
	conn, err := d.DialContext(ctx, "tcp", s.address)
	if err != nil {
		return err
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err = conn.SetDeadline(deadline); err != nil {
		return err
	}
	c, err := smtp.NewClient(conn, s.host)
	if err != nil {
		return err
	}
	defer c.Close()
	if err = c.Auth(smtp.PlainAuth("", s.user, s.password, s.host)); err != nil {
		return err
	}
	if err = c.Mail(s.from); err != nil {
		return err
	}
	if err = c.Rcpt(to); err != nil {
		return err
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err = w.Write(message(s.from, to, code)); err != nil {
		return err
	}
	return w.Close()
}
