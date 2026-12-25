//go:build linux

package main

import "testing"

func TestServiceMountOrder(t *testing.T) {
	for _, order := range [][]string{{"/app/config", "/app"}, {"/app", "/app/config"}} {
		mounts := []map[string]any{{"destination": "/apple"}, {"destination": "/app/data"}}
		for _, dest := range order {
			mounts = addServiceMount(mounts, map[string]any{"destination": dest})
		}
		if len(mounts) != 4 || mounts[0]["destination"] != "/apple" || mounts[1]["destination"] != "/app" ||
			mounts[2]["destination"] != "/app/data" || mounts[3]["destination"] != "/app/config" {
			t.Fatalf("mounts: %v", mounts)
		}
	}
}
