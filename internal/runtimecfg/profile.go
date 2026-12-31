package runtimecfg

import (
	_ "embed"
	"strings"
)

// Only separately reviewed hosted archives opt in. Unknown profiles and
// overrides fail closed. Self-hosted installs retain explicit environment flags.
//
//go:embed hosted.json
var hosted string

func Profile(path, enable string) (*Key, bool, error) {
	switch strings.TrimSpace(hosted) {
	case "true":
		if path != "" || enable != "" {
			return nil, false, invalid
		}
		path = "/etc/deploypop/runtime/key"
		enable = "1"
	case "false":
		if enable != "" && enable != "1" && enable != "0" {
			return nil, false, invalid
		}
	default:
		return nil, false, invalid
	}
	key, err := Load(path)
	return key, err == nil && enable == "1", err
}
