package runtime

import (
	"encoding/json"
	"testing"
)

func TestAppleServiceSourceInventory(t *testing.T) {
	var row AppleResource
	if err := json.Unmarshal([]byte(`{"Configuration":{"Mounts":[
		{"Source":"/host","Destination":"/run/coop-workspace","Type":{"virtiofs":{}}},
		{"Source":"/tree","Destination":"/run/coop-service-source","Type":{"virtiofs":{}}}
	]}}`), &row); err != nil {
		t.Fatal(err)
	}
	row.Configuration.Labels = map[string]string{AppleSubpathLabel: `[{"Path":"src","Private":true},{"Path":"data","ReadOnly":true}]`}
	for _, writers := range []bool{false, true} {
		mounts, _, err := appleMountInventory([]AppleResource{row}, writers)
		if err != nil {
			t.Fatal(err)
		}
		if writers && (len(mounts) != 1 || mounts[0].Source != "/tree/src") || !writers && (len(mounts) != 2 || mounts[0].Source != "/host/data" || mounts[1].Source != "/tree/src") {
			t.Fatalf("writers %v: %+v", writers, mounts)
		}
	}
}
