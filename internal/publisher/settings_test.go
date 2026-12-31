package publisher

import (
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
		j := Job{Runtime: runtime, ConfigID: strings.Repeat("x", 25), Egress: true, Operation: "demo"}
		launch := j.runtimeLaunch()
		script, _, ok := strings.Cut(launch[1], "exec ")
		if !ok || strings.Contains(script, "quoted") {
			t.Fatal("unexpected command")
		}
		script = strings.Replace(script, "/run/secrets/runtime_env", "\"$1\"", 1)
		script += `test "$HTTPS_PROXY" = http://dp-egress:3128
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
