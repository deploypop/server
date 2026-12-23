package publish

import (
	"archive/zip"
	"bytes"
	"os"
	"testing"
)

func TestArchiveChecks(t *testing.T) {
	for _, test := range []struct {
		runtime string
		paths   []string
		ok      bool
	}{
		{"static", []string{"index.html", ".well-known/info"}, true},
		{"node", []string{"package.json"}, true},
		{"vite", []string{"package.json", "index.html", "src/app.js"}, true},
		{"vite", []string{"index.html"}, false},
		{"node", []string{"index.html"}, false},
		{"static", []string{"index.html", "INDEX.HTML"}, false},
		{"static", []string{"index.html", "é", "e\u0301"}, false},
		{"static", []string{"index.html", "a/b", "a"}, false},
		{"static", []string{"index.html", "a", "a/b"}, false},
		{"static", []string{"index.html", "link"}, false},
		{"static", []string{"index.html", "src/.env.local"}, false},
		{"static", []string{"index.html", "db.sqlite-wal"}, false},
		{"static", []string{"index.html", "../other"}, false},
		{"static", []string{"index.html", "src/../../other"}, false},
		{"static", []string{"index.html", "src\\other"}, false},
		{"static", []string{"index.html", "/absolute"}, false},
		{"static", []string{"index.html", "C:/other"}, false},
	} {
		var b bytes.Buffer
		w := zip.NewWriter(&b)
		for _, name := range test.paths {
			h := &zip.FileHeader{Name: name}
			if name == "link" {
				h.SetMode(os.ModeSymlink | 0777)
			}
			f, err := w.CreateHeader(h)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = f.Write([]byte("sample")); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if err := validateZIP(bytes.NewReader(b.Bytes()), int64(b.Len()), test.runtime); (err == nil) != test.ok {
			t.Errorf("%s %q: %v", test.runtime, test.paths, err)
		}
	}
}
