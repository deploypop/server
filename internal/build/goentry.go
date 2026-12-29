package build

import (
	"regexp"
	"strings"
)

const GoTarget = "deploypop-go.txt"

var targetPath = regexp.MustCompile(`^cmd/[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`)

// Select a local package, never an arbitrary Go flag, import path or command.
func GoEntry(raw []byte, explicit bool) (string, error) {
	if !explicit {
		return ".", nil
	}
	name := strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
	if !targetPath.MatchString(name) {
		return "", ErrContent
	}
	return "./" + name, nil
}
