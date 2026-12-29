package box

import (
	"errors"
	"strings"
	"testing"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
	"github.com/AndrewDryga/coop/internal/ui"
)

// Linux refuses one argument of 131072 bytes, and the box then printed only
// "argument list too long". The limit is in bytes, not characters.
func TestRunRefusesAnArgumentLinuxCannotTake(t *testing.T) {
	const limit = 131072
	long := "echo é\n" + strings.Repeat("x", limit)
	run := func(command ...string) error {
		_, err := Run(&config.Config{}, runtime.Runtime{Name: "/nonexistent/docker"}, RunSpec{Repo: t.TempDir(), Cmd: command, Quiet: true, Batch: true})
		if err == nil {
			t.Fatal("started a box without a runtime")
		}
		return err
	}
	for _, command := range [][]string{{"bash", "-c", long[:limit]}, {"bash", "-c", strings.Repeat("é", limit/2)}, {long}} {
		var usage *ui.UsageError
		if err := run(command...); !errors.As(err, &usage) || !strings.Contains(usage.Cause, "131071 bytes in one argument") || strings.Contains(usage.Error(), strings.Repeat("x", 50)) {
			t.Errorf("%d arguments: %.300v", len(command), err)
		}
	}
	var usage *ui.UsageError
	if !errors.As(CheckArguments([]string{"bash", "-c", long[:limit]}), &usage) {
		t.Error("no refusal")
	} else {
		want := `It starts with "echo é\nxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx" and has 131072 bytes.`
		if usage.Headline != "Argument 2 of bash is too long" || !strings.HasPrefix(usage.Cause, want) {
			t.Errorf("refusal: %s\n%s", usage.Headline, usage.Cause)
		}
	}
	if err := run("bash", "-c", long[:limit-1]); strings.Contains(err.Error(), "too long") {
		t.Errorf("refused an argument that fits: %.300v", err)
	}
}
