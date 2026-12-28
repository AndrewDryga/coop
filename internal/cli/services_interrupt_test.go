package cli

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

// Compose runs in its own process group, so Ctrl-C in a terminal reaches only coop up. It has to stop
// Compose itself: exiting alone left Compose starting services with nobody waiting for it.
func TestUpInterruptStopsCompose(t *testing.T) {
	if dir := os.Getenv("COOP_TEST_UP_INTERRUPT"); dir != "" {
		repo := serviceProject(t)
		pid := filepath.Join(dir, "compose.pid")
		a := &app{cfg: &config.Config{RepoOverride: repo}, rtSet: true, rt: composeShim{services: []string{"db"},
			arms: `  *" up "*) echo $$ > '` + pid + `.new'; mv '` + pid + `.new' '` + pid + `'; exec sleep 60 ;;` + "\n"}.build(t)}
		code, err := a.cmdUp(nil)
		if code != 130 || err != nil {
			t.Fatalf("coop up = %d, %v, want 130", code, err)
		}
		return
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), wait.Deadline)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestUpInterruptStopsCompose$")
	cmd.Env = append(os.Environ(), "COOP_TEST_UP_INTERRUPT="+dir)
	output := new(strings.Builder)
	cmd.Stdout, cmd.Stderr = output, output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	var pid int
	wait.For(t, "Compose to start the services", func() bool {
		data, err := os.ReadFile(filepath.Join(dir, "compose.pid"))
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
		return err == nil
	})
	defer func() { _ = syscall.Kill(pid, syscall.SIGKILL) }()
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Errorf("coop up after Ctrl-C: %v\n%s", err, output)
	}
	if err := syscall.Kill(pid, 0); err != syscall.ESRCH {
		t.Errorf("Compose still runs after coop up stopped: %v", err)
	}
	if want := "Stopped before the services were ready. Some may already be running: coop down stops them."; !strings.Contains(output.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, output)
	}
}
