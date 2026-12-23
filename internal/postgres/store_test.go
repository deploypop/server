package postgres

import (
	"strings"
	"testing"
)

func TestURLRedacted(t *testing.T) {
	_, err := Open(t.Context(), "postgres://bad%XX:private@localhost/test")
	if err == nil || strings.Contains(err.Error(), "private") {
		t.Fatal("expected a redacted configuration error")
	}
}
