package publisher

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestStorageSpec(t *testing.T) {
	j := Job{Volume: "10000000-0000-0000-0000-000000000001", SQLite: "outline.db"}
	env := []string{"DATA_DIR=/app/data"}
	raw := `{"Type":"volume","Source":"` + j.volumeName() + `","Target":"/app/data","VolumeOptions":{"NoCopy":true,"DriverConfig":{}}}`
	valid := []json.RawMessage{json.RawMessage(raw)}
	if !storageMatches(j, valid, env) || !storageMatches(Job{}, nil, nil) {
		t.Fatal("expected stateful and stateless specifications")
	}
	for _, tc := range [][2]string{
		{"volume", "bind"}, {"/app/data", "/app"}, {j.Volume, "other"}, {"true", "false"}, {"{}", `{"Name":"other"}`},
		{`"NoCopy"`, `"Subpath":"extra","NoCopy"`}, {`"Type"`, `"ReadOnly":true,"Type"`},
	} {
		if storageMatches(j, []json.RawMessage{json.RawMessage(strings.Replace(raw, tc[0], tc[1], 1))}, env) {
			t.Errorf("accepted %v", tc)
		}
	}
	if storageMatches(j, nil, env) || storageMatches(j, append(valid, valid...), env) || storageMatches(j, valid, append(env, "EXTRA=1")) || storageMatches(Job{}, valid, env) {
		t.Fatal("unplanned storage or environment")
	}
}

func TestVolumeOwnerAndDriver(t *testing.T) {
	j := Job{Service: "first", Volume: "id"}
	v := volumeInfo{Name: j.volumeName(), Driver: "local", Scope: "local", Labels: map[string]string{owner: j.Service, "io.deploypop.binding": j.Volume}}
	if !v.matches(j.volumeName(), j.Service, j.Volume) {
		t.Fatal("owned volume rejected")
	}
	v.Options = map[string]string{"type": "bind"}
	if v.matches(j.volumeName(), j.Service, j.Volume) {
		t.Fatal("local driver options accepted")
	}
	v.Options = nil
	v.Labels[owner] = "second"
	if v.matches(j.volumeName(), j.Service, j.Volume) {
		t.Fatal("other service accepted")
	}
	v.Labels[owner] = j.Service
	delete(v.Labels, "io.deploypop.binding")
	if v.matches(j.volumeName(), j.Service, j.Volume) {
		t.Fatal("missing binding accepted")
	}
}
