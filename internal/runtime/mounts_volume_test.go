package runtime

import (
	"os"
	"strconv"
	"strings"
	"testing"
)

// A service start mounts each repository folder as a subpath of a local volume bound to the workspace,
// so the inventory that asks which running services can write the repository reads such a mount as the
// folder it reaches. A plain volume, a read-only mount when only writers count, and a volume removed
// since its container was read (a fresh listing no longer shows it) add nothing.
func TestBindInventoryReadsBindBackedVolumesAsTheirFolder(t *testing.T) {
	id := strings.Repeat("a", 64)
	for _, path := range []string{"pinned daemon", "plain CLI"} {
		t.Run(path, func(t *testing.T) {
			rt, _ := mountInventoryFixture(t, nil, "")
			mounts := `[{"Type":"volume","Name":"p_coop-workspace","Source":"/var/lib/docker/volumes/p_coop-workspace/_data","Destination":"/data","Driver":"local","RW":true},` +
				`{"Type":"volume","Name":"p_coop-workspace","Source":"/var/lib/docker/volumes/p_coop-workspace/_data","Destination":"/ro","Driver":"local","RW":false},` +
				`{"Type":"volume","Name":"p_pgdata","Source":"/var/lib/docker/volumes/p_pgdata/_data","Destination":"/pg","Driver":"local","RW":true},` +
				`{"Type":"volume","Name":"gone","Source":"/x","Destination":"/gone","Driver":"local","RW":true}]`
			requested := `[{"Type":"volume","Source":"p_coop-workspace","Target":"/data","VolumeOptions":{"NoCopy":true,"Subpath":"src/data"}},` +
				`{"Type":"volume","Source":"p_coop-workspace","Target":"/ro","ReadOnly":true,"VolumeOptions":{"NoCopy":true,"Subpath":"docs"}}]`
			record := `{"ID":"` + id + `","Status":"running","Mounts":` + mounts + `,"Requested":` + requested + `}`
			plain := `{"Mounts":` + mounts + `,"Requested":` + requested + `}`
			volumes := `{"Name":"p_coop-workspace","Driver":"local","Options":{"device":"/repo","o":"bind","type":"none"}}` + "\n" +
				`{"Name":"p_pgdata","Driver":"local","Options":null}`
			script := "#!/bin/sh\ncase \"$*\" in\n" +
				"*\"ps -q\"*) printf '%s\\n' " + id + " ;;\n" +
				"*\"inspect --type container --format\"*) printf '%s\\n' '" + record + "' ;;\n" +
				"*\"inspect --format \"*\" " + id + "\") printf '%s\\n' '" + plain + "' ;;\n" +
				"*\"volume inspect\"*\" gone \"*|*\"volume inspect\"*\" gone\") echo 'Error: no such volume: gone' >&2; exit 1 ;;\n" +
				"*\"volume inspect\"*) printf '%b\\n' " + strconv.Quote(volumes) + " ;;\n" +
				"*\"volume ls -q\"*) printf '%s\\n' p_coop-workspace p_pgdata ;;\n" +
				"*) exit 99 ;;\nesac\n"
			if err := os.WriteFile(rt.Name, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			all := path == "pinned daemon"
			got, err := rt.BindMountsByLabels(t.Context(), nil, all, true)
			if err != nil || len(got) != 1 || got[0].Source != "/repo/src/data" || got[0].Container != id[:12] || got[0].Stopped {
				t.Fatalf("writable mounts = %+v, %v; want the workspace volume's subpath as the folder it reaches", got, err)
			}
			got, err = rt.BindMountsByLabels(t.Context(), nil, all, false)
			if err != nil || len(got) != 2 || got[0].Source != "/repo/docs" || got[1].Source != "/repo/src/data" {
				t.Fatalf("all mounts = %+v, %v; want both of the workspace volume's subpaths", got, err)
			}
		})
	}
}

// A volume the inventory cannot read, and a fresh listing still shows, fails the inventory: a writer
// it could not see is no proof there is none.
func TestBindInventoryRefusesAVolumeItCannotRead(t *testing.T) {
	id := strings.Repeat("a", 64)
	rt, _ := mountInventoryFixture(t, nil, "")
	record := `{"ID":"` + id + `","Status":"running","Mounts":[{"Type":"volume","Name":"v","Source":"/x","Destination":"/v","Driver":"local","RW":true}],"Requested":null}`
	script := "#!/bin/sh\ncase \"$*\" in\n" +
		"*\"ps -q\"*) printf '%s\\n' " + id + " ;;\n" +
		"*\"inspect --type container --format\"*) printf '%s\\n' '" + record + "' ;;\n" +
		"*\"volume inspect\"*) echo 'daemon broke' >&2; exit 1 ;;\n" +
		"*\"volume ls -q\"*) printf '%s\\n' v ;;\n" +
		"*) exit 99 ;;\nesac\n"
	if err := os.WriteFile(rt.Name, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := rt.BindMountsByLabels(t.Context(), nil, true, true); err == nil || got != nil {
		t.Fatalf("unreadable volume = %+v, %v; want an error and no mounts", got, err)
	}
}
