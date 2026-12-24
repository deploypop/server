package publisher

import (
	"encoding/json"
	"testing"
)

func TestAssetMount(t *testing.T) {
	const release = "12345678-1234-1234-1234-123456789012"
	const serviceID = "12345678-1234-1234-1234-123456789013"
	j := Job{Service: serviceID, Release: release, AssetVersions: release}
	mounts := []json.RawMessage{json.RawMessage(`{"Type":"volume","Source":"dp-assets-` + serviceID + `","Target":"/dp-assets","VolumeOptions":{"NoCopy":true}}`)}
	env := []string{j.assetEnv()}
	if !storageMatches(j, mounts, env) || storageMatches(j, nil, env) || storageMatches(j, mounts, nil) || storageMatches(j, mounts, []string{"DP_ASSET_VERSIONS=" + serviceID}) {
		t.Fatal("incorrect mount checks")
	}
	for _, k := range []Job{{Service: serviceID, Release: release}, {Service: release, Release: release, AssetVersions: release}, {Service: serviceID, Release: release, AssetVersions: release, SQLite: "app.db"}, {Service: serviceID, Release: release, AssetVersions: release + ",../outside"}} {
		if storageMatches(k, mounts, env) {
			t.Fatal("unexpected volume accepted")
		}
	}
}
