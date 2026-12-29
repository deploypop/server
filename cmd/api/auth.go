package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/deploypop/server/internal/auth"
	"github.com/deploypop/server/internal/delivery"
)

func authentication(db auth.DB, addr string) (*auth.Service, error) {
	mode := os.Getenv("DEPLOYPOP_SIGNUP")
	if mode != "" && mode != "open" && mode != "invite" {
		return nil, errors.New("DEPLOYPOP_SIGNUP must be invite or open")
	}
	open := mode == "open"
	var key [32]byte
	pilot, allowed := os.Getenv("DEPLOYPOP_PILOT_INBOX"), os.Getenv("DEPLOYPOP_PILOT_EMAIL")
	sesID, sesKey, template := os.Getenv("DEPLOYPOP_SES_ID"), os.Getenv("DEPLOYPOP_SES_KEY"), os.Getenv("DEPLOYPOP_SES_TEMPLATE")
	sesConfigured := sesID != "" || sesKey != "" || template != ""
	smtp := os.Getenv("DEPLOYPOP_SMTP_ADDR")
	capText := os.Getenv("DEPLOYPOP_MAIL_LIMIT")
	if sesConfigured && (smtp != "" || os.Getenv("DEPLOYPOP_DEV_MAIL_DIR") != "") {
		return nil, errors.New("select one mail transport")
	}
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
		if open {
			return auth.NewSignup(db, key, delivery.Inbox(dir), 500, "", nil)
		}
		return auth.New(db, key, delivery.Inbox(dir)), nil
	}
	raw, err := hex.DecodeString(os.Getenv("DEPLOYPOP_AUTH_KEY"))
	if err != nil || len(raw) != len(key) || strings.Trim(os.Getenv("DEPLOYPOP_AUTH_KEY"), "0") == "" {
		return nil, errors.New("DEPLOYPOP_AUTH_KEY must contain 32 random bytes encoded as hex")
	}
	copy(key[:], raw)
	if !open && pilot != "" && !sesConfigured && capText == "" {
		return auth.NewPilot(db, key, delivery.Inbox(pilot), allowed)
	}
	var sender auth.Sender
	from := os.Getenv("DEPLOYPOP_MAIL_FROM")
	if sesConfigured {
		sender, err = delivery.NewSES(sesID, sesKey, from, template)
	} else {
		sender, err = delivery.NewSMTP(smtp, os.Getenv("DEPLOYPOP_SMTP_USER"), os.Getenv("DEPLOYPOP_SMTP_PASSWORD"), from)
	}
	if err != nil {
		return nil, err
	}
	if open || sesConfigured || capText != "" || os.Getenv("DEPLOYPOP_PUBLIC_API_HOST") != "" {
		limit, err := strconv.Atoi(capText)
		if err != nil || limit <= 0 {
			return nil, errors.New("positive cumulative mail limit required")
		}
		var local auth.Sender
		if pilot != "" {
			if !strings.HasSuffix(allowed, ".invalid") {
				return nil, errors.New("local operator requires a reserved address")
			}
			local = delivery.Inbox(pilot)
		}
		if open {
			return auth.NewSignup(db, key, sender, limit, allowed, local)
		}
		return auth.NewInvited(db, key, sender, limit, allowed, local)
	}
	return auth.New(db, key, sender), nil
}
