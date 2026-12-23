package auth

import "testing"

func TestAddress(t *testing.T) {
	cases := map[string]string{
		"  Demo.User+tag@EXAMPLE.Test ": "Demo.User+tag@example.test",
		"a@localhost":                   "", "Bad\r\nBcc:a@b.test": "", "Jane <a@example.test>": "", "a@b-.test": "",
	}
	for raw, want := range cases {
		v, err := address(raw)
		if v != want || (err == nil) != (want != "") {
			t.Errorf("address %q: %q, %v", raw, v, err)
		}
	}
}
