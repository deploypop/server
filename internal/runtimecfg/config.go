// Package runtimecfg handles runtime secrets outside build inputs.
package runtimecfg

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

type Key struct {
	box cipher.AEAD
	mac []byte
}

var invalid = errors.New("runtime configuration unavailable")

// Both processes use a separately mounted key. An absent key disables import.
func Load(path string) (*Key, error) {
	if path == "" {
		return nil, nil
	}
	st, e := os.Lstat(path)
	if e != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > 128 {
		return nil, invalid
	}
	raw, e := os.ReadFile(path)
	if e != nil {
		return nil, invalid
	}
	key, e := hex.DecodeString(strings.TrimSpace(string(raw)))
	if e != nil || len(key) != 32 {
		return nil, invalid
	}
	derive := func(label string) []byte { h := hmac.New(sha256.New, key); h.Write([]byte(label)); return h.Sum(nil) }
	block, e := aes.NewCipher(derive("deploypop/runtime/encryption/v1"))
	if e != nil {
		return nil, invalid
	}
	box, e := cipher.NewGCMWithRandomNonce(block)
	if e != nil {
		return nil, invalid
	}
	return &Key{box, derive("deploypop/runtime/request/v1")}, nil
}
func (k *Key) Fingerprint(service, request string, digest []byte) []byte {
	h := hmac.New(sha256.New, k.mac)
	h.Write([]byte(service + "/" + request + "/"))
	h.Write(digest)
	return h.Sum(nil)
}

type Values map[string]string

var name = regexp.MustCompile("^[A-Z_][A-Z0-9_]{0,79}$")
var reserved = regexp.MustCompile("^(PORT|HOME|PATH|PWD|HOSTNAME|SHELL|IFS|ENV|BASH_ENV|USER|TMPDIR|DATA_DIR|DATABASE_URL|DB|PG|MYSQL|POSTGRES|POSTGRESQL|HTTPS?_PROXY|ALL_PROXY|NO_PROXY|SSL_CERT_FILE|SSL_CERT_DIR)$|^(NODE_|NPM_|LD_|DYLD_|DEPLOYPOP_|DP_|BASH_|DB_|DATABASE_|PG[A-Z]|MYSQL_|POSTGRES|VITE_|NEXT_PUBLIC_|PUBLIC_|REACT_APP_|GODEBUG|GOTOOLCHAIN)")

func (v Values) Valid() bool {
	if len(v) > 64 {
		return false
	}
	for n, s := range v {
		if !name.MatchString(n) || reserved.MatchString(n) || len(s) == 0 || len(s) > 4096 || !utf8.ValidString(s) || strings.ContainsAny(s, "\x00\r\n") {
			return false
		}
	}
	b, e := json.Marshal(v)
	return e == nil && len(b) <= 32768
}
func (v Values) Names() []string { return slices.Sorted(maps.Keys(v)) }
func (k *Key) Seal(service, release string, v Values) ([]byte, error) {
	if !v.Valid() || k == nil {
		return nil, invalid
	}
	if len(v) == 0 {
		return nil, nil
	}
	data, _ := json.Marshal(v)
	return k.box.Seal(nil, nil, data, []byte(service+"/"+release)), nil
}
func (k *Key) Open(service, release string, b []byte) (Values, error) {
	if k == nil || len(b) < k.box.Overhead() {
		return nil, invalid
	}
	raw, e := k.box.Open(nil, nil, b, []byte(service+"/"+release))
	var v Values
	if e != nil || json.Unmarshal(raw, &v) != nil || !v.Valid() || len(v) == 0 {
		return nil, invalid
	}
	return v, nil
}
