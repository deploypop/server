package publisher

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestManagedLaunch(t *testing.T) {
	j := Job{DBHost: "10.0.0.4", Engine: "postgresql", Service: "10000000-0000-0000-0000-000000000001", Database: "20000000-0000-0000-0000-000000000002", Instance: strings.Repeat("d", 25), Secret: strings.Repeat("s", 25)}
	raw := `{"SecretName":"` + j.dbName() + `-app","SecretID":"` + j.Secret + `","File":{"Name":"db_pass","UID":"1000","GID":"1000","Mode":256}}`
	launch := func(j Job, r string, args []string) bool {
		return launchMatches(j, []string{"/bin/sh"}, args, []json.RawMessage{json.RawMessage(r)})
	}
	for _, engine := range []string{"postgresql", "mysql"} {
		j.Engine = engine
		args := j.dbLaunch()
		if !launch(j, raw, args) || !strings.Contains(args[1], "/run/secrets/db_pass") || strings.Contains(args[1], "db_admin") || !strings.Contains(args[1], engine+"://") {
			t.Fatal("invalid application secrets")
		}
		for _, pair := range [][2]string{{"-app", "-admin"}, {"1000", "0"}, {"256", "292"}, {"db_pass", "other"}, {j.Secret, strings.Repeat("x", 25)}} {
			if launch(j, strings.ReplaceAll(raw, pair[0], pair[1]), args) {
				t.Fatal("wrong secret accepted", pair[0])
			}
		}
		if launch(j, raw, append(args, "extra")) || launchMatches(j, nil, nil, nil) {
			t.Fatal("unexpected startup command")
		}
	}
	j.Engine = "custom"
	if launch(j, raw, j.dbLaunch()) {
		t.Fatal("unknown engine")
	}
	j.Engine = "mysql"
	j.SQLite = "test.db"
	if launch(j, raw, j.dbLaunch()) {
		t.Fatal("mixed storage")
	}
	if launchMatches(Job{}, nil, nil, []json.RawMessage{json.RawMessage(raw)}) {
		t.Fatal("unrequested secret")
	}
}

func TestDatabaseHosts(t *testing.T) {
	for _, host := range []string{"localhost", "127.0.0.1", "192.0.2.1", "::1", "10.0.0.2\nsh", "10.0.0.4:1234", ""} {
		if privateIPv4(host) {
			t.Fatal("accepted invalid host")
		}
	}
	if !privateIPv4("10.0.0.4") {
		t.Fatal("lost internal address")
	}
}
