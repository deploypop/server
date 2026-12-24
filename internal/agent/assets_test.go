package agent

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"testing"
)

func sampleArchive(t *testing.T, runtime string, enabled bool) map[string]string {
	t.Helper()
	var in, out bytes.Buffer
	w := tar.NewWriter(&in)
	for file, data := range map[string]string{
		"index.html":       `<link href="./site.css" rel="stylesheet"><IMG src='p.webp#f'><script src=/app.js></script><script>let s='<img src="p.webp">'</script><img src="//example.test/p.webp"><img src="p.webp?user=1"><img src="api/p.webp"><link href="site.css" integrity="sha384-unchanged">`,
		"pages/other.html": `<img src="../p.webp">`,
		"base.html":        `<base href="https://example.invalid/"><img src="p.webp">`,
		"site.css":         `/*url(p.webp)*/.p{background:url( "p.webp" )} @font-face{src:url(/f.woff2)}`,
		"p.webp":           "image", "f.woff2": "font", "app.js": "alert(1)", "api/p.webp": "no", "auth/p.webp": "no", "private/k.js": "no", "data/x.png": "no", ".dir/x.js": "no", "package.json": "{}", "s.map": "no",
	} {
		if err := writeFile(w, file, []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if w.Close() != nil {
		t.Fatal("archive")
	}
	if err := sanitize(&in, &out, runtime, enabled); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	r := tar.NewReader(&out)
	for {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		files[h.Name] = string(data)
	}
	return files
}

func TestStaticVersions(t *testing.T) {
	for _, runtime := range []string{"static", "vite"} {
		f := sampleArchive(t, runtime, true)
		var files map[string]string
		if err := json.Unmarshal([]byte(f["assets.json"]), &files); err != nil || len(files) != 4 {
			t.Fatal(err, files)
		}
		for name, hash := range files {
			data := f["app/"+name]
			if name == "site.css" {
				data = f["rendered/"+name]
			}
			if fmt.Sprintf("%x", sha256.Sum256([]byte(data))) != hash {
				t.Fatal("incorrect digest", name)
			}
		}
		want := strings.NewReplacer(`href="./site.css"`, `href="./site.css?v=`+files["site.css"]+`"`, `'p.webp#f'`, `'p.webp?v=`+files["p.webp"]+`#f'`, `src=/app.js>`, `src=/app.js?v=`+files["app.js"]+">").Replace(f["app/index.html"])
		if f["rendered/index.html"] != want || f["rendered/base.html"] != f["app/base.html"] || f["rendered/pages/other.html"] != `<img src="../p.webp?v=`+files["p.webp"]+`">` {
			t.Fatal("unexpected html", f["rendered/index.html"], f["rendered/pages/other.html"])
		}
		if f["rendered/site.css"] != `/*url(p.webp)*/.p{background:url( "p.webp?v=`+files["p.webp"]+`" )} @font-face{src:url(/f.woff2?v=`+files["f.woff2"]+`)}` {
			t.Fatal("unexpected css", f["rendered/site.css"])
		}
	}
	for _, f := range []map[string]string{sampleArchive(t, "node", true), sampleArchive(t, "static", false)} {
		if f["assets.json"] != "" || f["rendered/index.html"] != "" {
			t.Fatal("non-participating build modified")
		}
	}
}
func TestStaticHTTP(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node unavailable")
	}
	if b, err := exec.CommandContext(t.Context(), "node", "--test", "static.test.cjs").CombinedOutput(); err != nil {
		t.Fatalf("%s %v", b, err)
	}
}
