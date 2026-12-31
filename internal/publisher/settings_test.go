package publisher

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/deploypop/server/internal/runtimecfg"
)

func TestRuntimeShell(t *testing.T) {
	values := runtimecfg.Values{"LOGIN_PASSWORD": "# demo 'quoted' $HOME $(false) `false` = x  ", "YES_TOKEN": "example-你好"}
	path := t.TempDir() + "/secret"
	if err := os.WriteFile(path, []byte(configInput(values)), 0600); err != nil {
		t.Fatal(err)
	}
	for _, runtime := range []string{"go", "node"} {
		j := Job{Runtime: runtime, ConfigID: strings.Repeat("x", 25), Egress: true, EgressIP: "10.2.0.3", Operation: "demo"}
		launch := j.runtimeLaunch()
		script, _, ok := strings.Cut(launch[1], "exec ")
		if !ok || strings.Contains(script, "quoted") {
			t.Fatal("unexpected command")
		}
		script = strings.Replace(script, "/run/secrets/runtime_env", "\"$1\"", 1)
		script += `test "$HTTPS_PROXY" = http://10.2.0.3:3128
 test "$YES_TOKEN" = "$2"
 test "$LOGIN_PASSWORD" = "$3"`
		cmd := exec.Command("/bin/sh", "-c", script, "sh", path, values["YES_TOKEN"], values["LOGIN_PASSWORD"])
		cmd.Env = []string{}
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
		raw := json.RawMessage(fmt.Sprintf(`{"SecretID":"%s","SecretName":"dp-env-demo","File":{"Name":"runtime_env","UID":"1000","GID":"1000","Mode":256}}`, j.ConfigID))
		if !launchMatches(j, []string{"/bin/sh"}, launch, []json.RawMessage{raw}) || launchMatches(j, []string{"/bin/sh"}, launch, nil) {
			t.Fatal("incorrect secret validation")
		}
		j.Operation = "wrong"
		if launchMatches(j, []string{"/bin/sh"}, launch, []json.RawMessage{raw}) {
			t.Fatal("foreign secret")
		}
	}
}

func TestProxyBinding(t *testing.T) {
	var n network
	if err := json.Unmarshal([]byte(`{"IPAM":{"Config":[{"Subnet":"10.8.1.0/24","Gateway":"10.8.1.1"}]}}`), &n); err != nil {
		t.Fatal(err)
	}
	if proxySlot(n) != "10.8.1.254" {
		t.Fatal("missing static overlay address")
	}
	for _, subnet := range []string{"8.8.8.0/24", "10.8.1.2/24", "10.8.1.0/25", "::/24"} {
		n.IPAM.Config[0].Subnet = subnet
		if proxySlot(n) != "" {
			t.Fatal("unsafe overlay")
		}
	}
	id := strings.Repeat("a", 25)
	for _, row := range []string{id + " 10.8.1.254 10.8.1.254", id + " 10.8.1.254", id + " 10.8.1.254 10.8.1.8", id + " 8.8.8.8 8.8.8.8", "other 10.8.1.254 10.8.1.254", ""} {
		cmd := func(context.Context, ...string) (string, error) { return row, nil }
		ip, err := proxyAddress(context.Background(), cmd, "11111111-1111-4111-8111-111111111111", id)
		if (err == nil) != (row == id+" 10.8.1.254 10.8.1.254") || err == nil && ip != "10.8.1.254" {
			t.Fatalf("unsafe binding: %q", row)
		}
	}
}
