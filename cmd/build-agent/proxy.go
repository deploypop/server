package main

import (
	_ "embed"
	"encoding/json"
	"errors"
)

// The operator selects this profile in the signed source archive. It never
// comes from a tenant project's go.mod, environment or uploaded files.
//
//go:embed hosted.json
var hostedProfile string

func moduleProxy(profile, configured string, platform bool) (string, error) {
	var hosted *bool
	if json.Unmarshal([]byte(profile), &hosted) != nil || hosted == nil {
		return "", errors.New("invalid build profile")
	}
	// Preserve the existing explicit operator override, including private
	// mirrors in isolated tests. Never add a public default to platform builds.
	if !platform && *hosted && configured == "" {
		return "https://proxy.golang.org", nil
	}
	return configured, nil
}
