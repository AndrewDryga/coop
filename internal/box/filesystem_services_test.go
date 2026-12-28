package box

import "testing"

func TestServiceWithoutWorkspace(t *testing.T) {
	volume := map[string]any{"type": "volume", "source": "db"}
	raw := composeDoc{Services: map[string]serviceSpec{"postgres": {}}, Volumes: map[string]volumeDecl{"db": {}}}
	def := map[string]any{"name": "project_db"}
	doc := map[string]any{"volumes": map[string]any{"db": def}}
	check := func(want bool, volumes ...any) {
		t.Helper()
		if got := serviceWithoutWorkspace(raw, "postgres", map[string]any{"volumes": volumes}, doc); got != want {
			t.Errorf("mounts %v: unmounted = %t, want %t", volumes, got, want)
		}
	}
	check(true)
	check(true, map[string]any{"type": "tmpfs"})
	check(false, map[string]any{"type": "bind", "source": "."})
	check(false, map[string]any{"type": "volume", "source": serviceWorkspaceVolume})
	check(false, nil)
	raw.Services["postgres"] = serviceSpec{Volumes: []any{"db:/data"}}
	check(true, volume)
	check(false)
	def["driver_opts"] = map[string]any{"device": "/project"}
	check(false, volume)
	delete(def, "driver_opts")
	raw.Volumes["db"] = volumeDecl{External: true}
	check(false, volume)
	raw.Volumes["db"] = volumeDecl{}
	for _, binding := range []any{"./db:/data", map[string]any{"type": "bind", "source": "./db", "target": "/data"}} {
		raw.Services["postgres"] = serviceSpec{Volumes: []any{binding}}
		check(false, volume)
	}
	delete(raw.Services, "postgres")
	check(false)
}
