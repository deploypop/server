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
	sender, err := delivery.NewSMTP(os.Getenv("DEPLOYPOP_SMTP_ADDR"), os.Getenv("DEPLOYPOP_SMTP_USER"), os.Getenv("DEPLOYPOP_SMTP_PASSWORD"), os.Getenv("DEPLOYPOP_MAIL_FROM"))
	if err != nil {
		return nil, err
	}
	return auth.New(db, key, sender), nil
}
