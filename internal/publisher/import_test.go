package publisher

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSnapshotBoundaries(t *testing.T) {
	b := snapshot{Version: 1, Engine: "sqlite", Database: []byte("SQLite format 3\x00"), Files: []attachment{{"data/files/报告.pdf", checksum(nil), []byte{}}}}
	b.Digest = checksum(b.Database)
	j := Job{SQLite: "notes.db"}
	if !b.valid(j) || b.valid(Job{Engine: "mysql"}) {
		t.Fatal("engine not bound")
	}
	for _, path := range []string{"/etc/passwd", "data/files/../notes.db", "data/files/.env", "data/files/a\\b", "data/notes.db", "uploads/x", "data/files//x"} {
		b.Files[0].Path = path
		if b.valid(j) {
			t.Fatal(path)
		}
	}
	b.Directory = "uploads"
	b.Files[0].Path = "uploads/a.png"
	if !b.valid(j) {
		t.Fatal("attachment")
	}
	b.Files[0].Bytes = []byte("changed")
	if b.valid(j) {
		t.Fatal("unchecked attachment")
	}
	b.Files[0].Bytes = nil
	b.Files = append(b.Files, b.Files[0])
	if b.valid(j) {
		t.Fatal("duplicate destination")
	}
}
func TestImportDigest(t *testing.T) {
	for _, pg := range []bool{true, false} {
		a, b, c := "INSERT INTO t VALUES(1);", "INSERT INTO t VALUES(2);", ""
		if pg {
			a, b, c = "1", "2", "COPY public.t (id) FROM stdin;\n"
		}
		end := ""
		if pg {
			end = "\\.\nSELECT pg_catalog.setval('public.seq',2,true);\n"
		}
		hash := func(lines ...string) string { return rowsDigest([]byte(c+strings.Join(lines, "\n")+"\n"+end), pg) }
		first := hash(a, b)
		if len(first) != 64 || first != hash(b, a) || first == hash(a) || first == hash(a, b, b) || first == hash(a, b+"x") {
			t.Fatal("content mismatch")
		}
		if pg {
			end = "\\.\nSELECT pg_catalog.setval('public.seq',3,true);\n"
			if first == hash(a, b) {
				t.Fatal("sequence")
			}
		}
	}
}
func TestImportVolume(t *testing.T) {
	j := Job{ImportID: "10000000-0000-0000-0000-000000000001", Attach: "uploads", Engine: "mysql"}
	raw := json.RawMessage(`{"Type":"volume","Source":"` + j.attachmentVolume() + `","Target":"/app/uploads","VolumeOptions":{"NoCopy":true}}`)
	if !storageMatches(j, []json.RawMessage{raw}, nil) || storageMatches(j, nil, nil) {
		t.Fatal("volume")
	}
	j.Attach = "../uploads"
	if storageMatches(j, []json.RawMessage{raw}, nil) {
		t.Fatal("unsafe mount")
	}
}
