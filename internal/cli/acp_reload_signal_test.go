package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

// A reload replaces the supervisor in place, and for a moment the new process does not listen for
// SIGHUP yet. A second SIGHUP in that moment must not kill it, or the editor's threads go with it;
// and once it listens, SIGHUP must reach it again.
func TestACPReloadSurvivesSIGHUPBeforeTheNewProcessListens(t *testing.T) {
	const stageEnv, dirEnv = "COOP_TEST_ACP_RELOAD", "COOP_TEST_ACP_RELOAD_DIR"
	mark := func(name string) {
		if err := os.WriteFile(filepath.Join(os.Getenv(dirEnv), name), nil, 0o600); err != nil {
			fmt.Println("marker:", err)
			os.Exit(1)
		}
	}
	switch os.Getenv(stageEnv) {
	case "supervisor": // listens as cmdACPSupervise does, then reloads on the first SIGHUP
		hup := make(chan os.Signal, 1)
		signal.Notify(hup, syscall.SIGHUP)
		mark("listening")
		<-hup
		self, err := os.Executable()
		if err == nil {
			_ = os.Setenv(stageEnv, "reloaded")
			err = execACPReload(self, os.Args, os.Environ())
		}
		fmt.Println("reload:", err)
		os.Exit(1)
	case "reloaded": // the new process, which has not asked for SIGHUP yet
		proceed := make(chan os.Signal, 1)
		signal.Notify(proceed, syscall.SIGUSR1)
		mark("reloaded")
		<-proceed
		hup := make(chan os.Signal, 1)
		signal.Notify(hup, syscall.SIGHUP)
		mark("listening again")
		<-hup
		fmt.Println("the reloaded process heard SIGHUP")
		return
	}

	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 2*wait.Deadline)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestACPReloadSurvivesSIGHUPBeforeTheNewProcessListens$")
	cmd.Env = append(os.Environ(), stageEnv+"=supervisor", dirEnv+"="+dir)
	output := new(strings.Builder)
	cmd.Stdout, cmd.Stderr = output, output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	// after sends sig once the process has reached marker. A process that died first fails at once.
	after := func(marker string, sig syscall.Signal) {
		t.Helper()
		deadline := time.After(wait.Deadline)
		for {
			if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
				break
			}
			select {
			case err := <-exited:
				t.Fatalf("the process ended before it was %s: %v\n%s", marker, err, output)
			case <-deadline:
				t.Fatalf("the process was never %s", marker)
			case <-time.After(wait.Poll):
			}
		}
		if err := cmd.Process.Signal(sig); err != nil {
			t.Fatalf("send %s once %s: %v", sig, marker, err)
		}
	}
	after("listening", syscall.SIGHUP)       // the reload
	after("reloaded", syscall.SIGHUP)        // lands before the new process listens
	after("reloaded", syscall.SIGUSR1)       // only now does it start to listen
	after("listening again", syscall.SIGHUP) // and this one it must hear
	select {
	case err := <-exited:
		if err != nil || !strings.Contains(output.String(), "the reloaded process heard SIGHUP") {
			t.Fatalf("the reloaded process did not hear SIGHUP: %v\n%s", err, output)
		}
	case <-time.After(wait.Deadline):
		t.Fatal("the reloaded process never ended")
	}
}
