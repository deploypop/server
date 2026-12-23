package delivery

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"
	"time"
)

// Use Go's test-only localhost certificate and a private root pool.
func TestImplicitTLSMail(t *testing.T) {
	fixture := httptest.NewTLSServer(nil)
	defer fixture.Close()
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: fixture.TLS.Certificates, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	peer := make(chan error, 1)
	go func() {
		peer <- func() error {
			conn, e := listener.Accept()
			if e != nil {
				return e
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(5 * time.Second))
			c := textproto.NewConn(conn)
			if e = c.PrintfLine("220 localhost"); e != nil {
				return e
			}
			for _, step := range []struct{ prefix, response string }{
				{"EHLO ", "250-localhost\r\n250 AUTH PLAIN"},
				{"AUTH PLAIN ", "235 accepted"},
				{"MAIL FROM:<login@example.test>", "250 accepted"},
				{"RCPT TO:<creator@example.test>", "250 accepted"},
				{"DATA", "354 start"},
			} {
				line, e := c.ReadLine()
				if e != nil {
					return e
				}
				if !strings.HasPrefix(line, step.prefix) {
					return fmt.Errorf("expected %s", step.prefix)
				}
				if e = c.PrintfLine("%s", step.response); e != nil {
					return e
				}
			}
			data, e := c.ReadDotBytes()
			if e != nil {
				return e
			}
			if !strings.Contains(string(data), "Sign-in code: 00123456") {
				return errors.New("missing test code")
			}
			return c.PrintfLine("250 queued")
		}()
	}()
	sender, err := NewSMTP(listener.Addr().String(), "test", "synthetic", "login@example.test")
	if err != nil {
		t.Fatal(err)
	}
	sender.roots = x509.NewCertPool()
	sender.roots.AddCert(fixture.Certificate())
	if err = sender.Send(t.Context(), "creator@example.test", "00123456"); err != nil {
		t.Fatal(err)
	}
	if err = <-peer; err != nil {
		t.Fatal(err)
	}
}
