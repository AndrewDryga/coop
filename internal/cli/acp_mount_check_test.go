package cli

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"testing"
)

func TestParkedMountHandoff(t *testing.T) {
	const fixture = "COOP_TEST_PARKED_HANDOFF"
	if mode := os.Getenv(fixture); mode != "" {
		var parked parkedMounts
		if mode == "stale" || mode == "same" {
			parked.register(func(ctx context.Context) error {
				if _, ok := ctx.Deadline(); !ok || mode == "stale" {
					return errors.New("refused")
				}
				return nil
			})
		}
		stop, err := parked.listen()
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		// Keep the inner owner alive until its supervisor closes stdin.
		var b [1]byte
		_, _ = os.Stdin.Read(b[:])
		return
	}
	for _, mode := range []string{"preparing", "same", "stale", "closed"} {
		t.Run(mode, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestParkedMountHandoff$")
			cmd.Env = append(cleanACPChildEnv(os.Environ()), fixture+"="+mode)
			cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
			in, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			defer in.Close()
			if mode == "same" || mode == "stale" {
				cmd.ExtraFiles = []*os.File{os.Stderr}
				cmd.Env = append(cmd.Env, acpLaunchWaitEnv+"=3")
			}
			host, child, err := acpMountPair(cmd, &cmd.Env)
			if err != nil {
				t.Fatal(err)
			}
			defer host.Close()
			defer child.Close()
			if mode == "closed" {
				_ = child.Close()
			} else {
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				_ = child.Close()
				defer func() {
					_ = in.Close()
					if err := cmd.Wait(); err != nil {
						t.Error(err)
					}
				}()
			}
			if currentParkedMounts(host) != (mode == "same" || mode == "preparing") {
				t.Fatal("wrong answer from the parked process")
			}
		})
	}
}

func TestParkedMountRefusal(t *testing.T) {
	for _, fd := range []string{"", "1", "bad", "3"} {
		t.Setenv(acpLaunchWaitEnv, "3")
		t.Setenv(acpMountCheckEnv, fd)
		if _, err := new(parkedMounts).listen(); err == nil {
			t.Fatalf("accepted descriptor %q", fd)
		}
	}
	host, child := net.Pipe()
	defer child.Close()
	go func() {
		var b [1]byte
		_, _ = child.Read(b[:])
		_, _ = child.Write([]byte{'?'})
	}()
	if currentParkedMounts(host) {
		t.Fatal("unexpected response admitted a child")
	}
}
