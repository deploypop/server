package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"

	"github.com/deploypop/server/internal/auth"
	"github.com/deploypop/server/internal/delivery"
)

func authentication(db auth.DB, addr string) (*auth.Service, error) {
	var key [32]byte
	pilot, allowed := os.Getenv("DEPLOYPOP_PILOT_INBOX"), os.Getenv("DEPLOYPOP_PILOT_EMAIL")
	if pilot != "" || allowed != "" {
		ap, err := netip.ParseAddrPort(addr)
		info, e := os.Lstat(pilot)
		if err != nil || !ap.Addr().IsLoopback() || !filepath.IsAbs(pilot) || e != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 || allowed == "" || os.Getenv("DEPLOYPOP_DEV_MAIL_DIR") != "" || os.Getenv("DEPLOYPOP_SMTP_ADDR") != "" {
			return nil, errors.New("pilot requires a private local inbox, exclusive delivery and a single account")
		}
	}
	if dir := os.Getenv("DEPLOYPOP_DEV_MAIL_DIR"); dir != "" {
		ap, err := netip.ParseAddrPort(addr)
		info, e := os.Lstat(dir)
		if err != nil || !ap.Addr().IsLoopback() || !filepath.IsAbs(dir) || e != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
			return nil, errors.New("dev mail requires loopback and an absolute private directory")
		}
		rand.Read(key[:])
		return auth.New(db, key, delivery.Inbox(dir)), nil
	}
	raw, err := hex.DecodeString(os.Getenv("DEPLOYPOP_AUTH_KEY"))
	if err != nil || len(raw) != len(key) || strings.Trim(os.Getenv("DEPLOYPOP_AUTH_KEY"), "0") == "" {
		return nil, errors.New("DEPLOYPOP_AUTH_KEY must contain 32 random bytes encoded as hex")
	}
	copy(key[:], raw)
	if pilot != "" {
		return auth.NewPilot(db, key, delivery.Inbox(pilot), allowed)
	}
	sender, err := delivery.NewSMTP(os.Getenv("DEPLOYPOP_SMTP_ADDR"), os.Getenv("DEPLOYPOP_SMTP_USER"), os.Getenv("DEPLOYPOP_SMTP_PASSWORD"), os.Getenv("DEPLOYPOP_MAIL_FROM"))
	if err != nil {
		return nil, err
	}
	return auth.New(db, key, sender), nil
}
