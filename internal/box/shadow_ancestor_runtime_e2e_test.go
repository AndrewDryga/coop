//go:build boxruntimee2e

package box

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRuntimeComposeHiddenAncestors(t *testing.T) {
	rt := composeTestRuntime(t)
	liveServiceState(t)
	for _, tc := range hiddenAncestorCases {
		t.Run(tc.name, func(t *testing.T) {
			repo, file := hiddenAncestorFixture(t, tc.policy, tc.rules, tc.parent)
			args, cleanup, _, err := snapshotComposeArgs(repo, file, false)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			defer func() {
				if rt.AppleReady() {
					cleanAppleProbe(t, rt, repo)
					return
				}
				var out bytes.Buffer
				if err := runCompose(context.Background(), rt, &out, &out, "down", append(append([]string(nil), args...), "down", "--volumes")); err != nil {
					t.Errorf("fixture cleanup: %v\n%s", err, out.String())
				}
			}()
			const probe = `set -eu
for path in /direct /alias; do
  test -f "$path" && test ! -s "$path" || { echo "hidden file exposed: $path"; exit 1; }
  if (printf denied > "$path") 2>/dev/null; then echo "hidden file writable: $path"; exit 1; fi
done
test ! -e /directory/notes.txt || { echo "hidden directory exposed"; exit 1; }
if (printf denied > /directory/new) 2>/dev/null; then echo "hidden directory writable"; exit 1; fi
test "$(cat /public/notes.txt)" = 'public marker'
printf 'ordinary write\n' > /public/notes.txt
echo 'hidden descendants protected; ordinary write succeeded'
`
			var out bytes.Buffer
			runArgs := append(append([]string(nil), args...), "run", "--rm", "--no-deps", "--pull", "never", "--cap-drop", "ALL", "-T", "probe", "sh", "-ec", probe)
			if rt.AppleReady() {
				raw, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				body := strings.Replace(string(raw), "  probe:\n", "  probe:\n    command: [sleep, '300']\n", 1)
				body = strings.Replace(body, "cpus: 1", "cpus: 0.5", 1)
				if err = os.WriteFile(file, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
				if _, err = startServicesFileContext(t.Context(), rt, repo, file, "", "", nil, io.Discard, &out, false, false, nil, nil); err != nil {
					t.Fatalf("start: %v: %s", err, out.String())
				}
				limits := composeExec(t, rt, repo, file, "", "cat /sys/fs/cgroup/memory.max /sys/fs/cgroup/cpu.max /sys/fs/cgroup/pids.max")
				if limits != "134217728\n50000 100000\n4096" {
					t.Fatalf("unexpected workload limits: %q", limits)
				}
				composeExec(t, rt, repo, file, "", "set -e\n"+probe)
				// Exec returns before the service relay publishes the guest edit.
				waitForServiceSave(t, repo, "public/notes.txt", "ordinary write\n")
			} else if err := runCompose(t.Context(), rt, &out, &out, "run", runArgs); err != nil {
				t.Fatalf("descendant protection: %v\n%s", err, out.String())
			}
			for rel, want := range map[string]string{
				tc.parent + "/notes.txt": "hidden marker\n", tc.parent + "/sub/notes.txt": "hidden marker\n",
				"public/notes.txt": "ordinary write\n",
			} {
				body, err := os.ReadFile(filepath.Join(repo, rel))
				if err != nil || string(body) != want {
					t.Fatalf("host %s = %q, %v; want %q", rel, body, err, want)
				}
			}
			t.Log("direct file, directory and symlink alias protected; host writeback verified")
		})
	}
}
