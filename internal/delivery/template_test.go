package delivery

import (
	"os"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestLoginTemplates(t *testing.T) {
	for _, ext := range []string{"html", "txt"} {
		data, err := os.ReadFile("../../deploy/email/sign-in." + ext)
		if err != nil {
			t.Fatal(err)
		}
		body := string(data)
		if !utf8.Valid(data) || strings.Count(body, "{{code}}") != 1 || strings.Count(body, "{{") != 1 || strings.Count(body, "}}") != 1 {
			t.Fatalf("%s must be UTF-8 with one code placeholder", ext)
		}
		for _, text := range []string{"DeployPop", "5 分钟", "5 minutes", "请勿向任何人透露此码", "Never share"} {
			if !strings.Contains(body, text) {
				t.Fatalf("missing %q in %s", text, ext)
			}
		}
		if ext == "html" {
			if !strings.Contains(strings.ReplaceAll(body, "{{code}}", "01234567"), ">01234567<") {
				t.Fatal("code must remain contiguous text")
			}
			for _, tag := range []string{"<script", "<iframe", "<form", "<link ", "data:image"} {
				if strings.Contains(strings.ToLower(body), tag) {
					t.Fatalf("unexpected content %s", tag)
				}
			}
		}
	}
}
