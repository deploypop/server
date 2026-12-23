package config

import (
	"errors"
	"net/netip"
	"os"
)

func DatabaseURL() (string, error) {
	url := os.Getenv("DEPLOYPOP_DATABASE_URL")
	if url == "" {
		return "", errors.New("DEPLOYPOP_DATABASE_URL is required")
	}
	return url, nil
}

func ListenAddr() (string, error) {
	addr := os.Getenv("DEPLOYPOP_LISTEN_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	ap, err := netip.ParseAddrPort(addr)
	if err != nil || ap.Port() == 0 {
		return "", errors.New("DEPLOYPOP_LISTEN_ADDR requires an IP and non-zero port")
	}
	return ap.String(), nil
}
