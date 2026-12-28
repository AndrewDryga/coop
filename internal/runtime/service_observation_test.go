package runtime

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// A context switch while services are checked must not judge them on another daemon: both the
// listing and the inspect go to the frozen daemon, which must still answer there at the end.
func TestFrozenServiceObservationAsksOneDaemon(t *testing.T) {
	t.Setenv("DOCKER_CONTEXT", "")
	endpoint := composeFixtureDaemon(t)
	t.Setenv("DOCKER_HOST", endpoint)
	recorder := filepath.Join(t.TempDir(), "commands")
	path := filepath.Join(t.TempDir(), "docker")
	id := strings.Repeat("b", 64)
	record := `{"ID":"` + id + `","Labels":{"coop.service":"db"},"Status":"running","ExitCode":0,"Running":true,` +
		`"Paused":false,"Healthcheck":false,"Health":"","Ports":{},"Networks":{"frozen-net":{}}}`
	// Only the frozen daemon's socket knows the service; the ambient context has none.
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$*\" >> " + strconv.Quote(recorder) + "\n" +
		"case \"$*\" in\n" +
		"  *'--host " + endpoint + " '*'ps -q -a'*) echo " + id + " ;;\n" +
		"  *'--host " + endpoint + " '*'inspect --format'*) printf '%s\\n' '" + record + "' ;;\n" +
		"  *'ps -q -a'*) ;;\n" +
		"  *) exit 1 ;;\n" +
		"esac\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	rt, err := (Runtime{Name: path}).FreezeCompose(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_HOST", "unix:///other.sock")
	labels := map[string]string{"coop.service": "db"}
	observed, found, err := rt.ObserveServiceContainer(t.Context(), labels)
	if err != nil || !found || observed.ID != id || !observed.Running || !observed.Networks["frozen-net"] {
		t.Fatalf("frozen observation = %+v, %v, %v; want the frozen daemon's running service", observed, found, err)
	}
	commands, err := os.ReadFile(recorder)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(commands)), "\n") {
		if !strings.Contains(line, "--host "+endpoint+" ") {
			t.Fatalf("a frozen observation followed the current context: %s", line)
		}
	}
	t.Setenv("COOP_TEST_DAEMON", "daemon-two")
	if _, found, err := rt.ObserveServiceContainer(t.Context(), labels); err == nil || found {
		t.Fatalf("an observation of a replaced daemon = %v, %v; want an error", found, err)
	}
}

// One pass lists and inspects a project's containers once, whatever the number of services, and
// answers for each as asking Docker about that service alone does.
func TestServiceObserverReadsAProjectOnce(t *testing.T) {
	row := func(id, service, extra string) string {
		return `{"ID":"` + strings.Repeat(id, 64) + `","Labels":{"com.docker.compose.project":"shop","com.docker.compose.service":"` + service + `"` + extra + `},"Status":"running",` +
			`"ExitCode":0,"Running":true,"Paused":false,"Healthcheck":false,"Health":"","Ports":{},"Networks":{}}`
	}
	db, web := row("a", "db", ""), row("b", "web", "")
	twice, moved := row("c", "db", ""), strings.Replace(web, `"shop"`, `"other"`, 1)
	id := func(names ...string) string {
		for i := range names {
			names[i] = strings.Repeat(names[i], 64)
		}
		return strings.Join(names, " ")
	}
	for _, tc := range []struct {
		name, ps, inspect string // what the project's listing and inspection do
		calls             int
		db, web, cache    string // "found", "none" or the error
	}{
		{"every service", "echo " + id("a", "b"), "printf '%s\n' '" + db + "' '" + web + "'", 2, "found", "found", "none"},
		{"no containers", ":", "exit 99", 1, "none", "none", "none"},
		{"two containers for one service", "echo " + id("a", "c", "b"), "printf '%s\n' '" + db + "' '" + twice + "' '" + web + "'", 2, "ambiguous", "found", "none"},
		// The answers below are the single-service calls', which the project's failed read falls back to.
		{"a container left before the inspection", "echo " + id("a", "b"), "printf '%s\n' '" + db + "'; exit 1", 7, "found", "found", "none"},
		{"a container changed project", "echo " + id("a", "b"), "printf '%s\n' '" + db + "' '" + moved + "'", 7, "found", "found", "none"},
		{"the listing failed", "exit 1", "exit 99", 6, "found", "found", "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			docker, calls := filepath.Join(dir, "docker"), filepath.Join(dir, "calls")
			script := "#!/bin/sh\necho \"$1\" >> '" + calls + "'\ncase \"$*\" in\n" +
				"'ps -q -a --no-trunc --filter label=com.docker.compose.project=shop') " + tc.ps + " ;;\n" +
				"*'service=db') echo " + id("a") + " ;;\n*'service=web') echo " + id("b") + " ;;\n*'service=cache') ;;\n" +
				"'inspect --format '*'} " + id("a") + "') echo '" + db + "' ;;\n'inspect --format '*'} " + id("b") + "') echo '" + web + "' ;;\n" +
				"'inspect --format '*) " + tc.inspect + " ;;\n*) exit 98 ;;\nesac\n"
			if err := os.WriteFile(docker, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			observe := (Runtime{Name: docker}).ServiceObserver(t.Context())
			for service, want := range map[string]string{"db": tc.db, "web": tc.web, "cache": tc.cache} {
				got, found, err := observe(map[string]string{"com.docker.compose.project": "shop", "com.docker.compose.service": service})
				switch {
				case want == "found" && (err != nil || !found || !got.Running), want == "none" && (err != nil || found),
					want == "ambiguous" && (found || err == nil || !strings.Contains(err.Error(), want)):
					t.Errorf("%s = %+v, %v, %v; want %s", service, got, found, err, want)
				}
			}
			data, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			if n := strings.Count(string(data), "\n"); n != tc.calls {
				t.Errorf("%d runtime calls, want %d:\n%s", n, tc.calls, data)
			}
		})
	}
}

// A failed start names each service that exited badly or turned unhealthy, with its last output
// (stdout and stderr), and leaves out a one-shot step that completed and a service that is fine.
func TestFailedServicesNamesWhatStoppedAndWhy(t *testing.T) {
	states := map[string]string{
		"a": `{"Service":"web-admin","Status":"exited","ExitCode":127,"Health":""}`,
		"b": `{"Service":"migrate","Status":"exited","ExitCode":0,"Health":""}`,
		"c": `{"Service":"db","Status":"running","ExitCode":0,"Health":"healthy"}`,
		"d": `{"Service":"cache","Status":"running","ExitCode":0,"Health":"unhealthy"}`,
		"e": `{"Service":"search","Status":"running","ExitCode":0,"Health":"starting"}`,
		"f": `{"Service":"queue","Status":"restarting","ExitCode":1,"Health":""}`,
		"0": `{"Service":"app","Status":"created","ExitCode":0,"Health":""}`,
	}
	var listed []string
	arms := ""
	for _, key := range []string{"a", "b", "c", "d", "e", "f", "0"} {
		id := strings.Repeat(key, 64)
		listed = append(listed, id)
		arms += "  'inspect --format '*' " + id + "') echo '" + states[key] + "' ;;\n" +
			"  'logs --tail 20 " + id + "') echo 'out of " + key + "'; echo 'err of " + key + "' >&2 ;;\n"
	}
	script := "#!/bin/sh\ncase \"$*\" in\n" +
		"  'ps -q -a --no-trunc --filter label=com.docker.compose.project=coop-shop-1234abcd') printf '%s\\n' " + strings.Join(listed, " ") + " ;;\n" +
		arms + "  *) exit 1 ;;\nesac\n"
	path := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	failed, unready, err := (Runtime{Name: path}).FailedServices(t.Context(), "coop-shop-1234abcd", 20)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(unready, []string{"app", "queue", "search"}) {
		t.Fatalf("unready = %q, want what still starts, restarts or was never started", unready)
	}
	want := []FailedService{
		{Service: "cache", Unhealthy: true, Output: []byte("out of d\nerr of d\n")},
		{Service: "web-admin", ExitCode: 127, Output: []byte("out of a\nerr of a\n")},
	}
	if len(failed) != len(want) {
		t.Fatalf("failed = %+v, want %+v", failed, want)
	}
	for i := range want {
		got := failed[i]
		if got.Service != want[i].Service || got.ExitCode != want[i].ExitCode || got.Unhealthy != want[i].Unhealthy || string(got.Output) != string(want[i].Output) {
			t.Errorf("failed[%d] = %+v (%q), want %+v (%q)", i, got, got.Output, want[i], want[i].Output)
		}
	}
}
