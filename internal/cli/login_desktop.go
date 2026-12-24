package cli

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/AndrewDryga/coop/internal/ui"
)

// The desktop app's form for an inference server. The key arrives on standard input, since it has
// no place in an argument, and the answer never repeats it.
type desktopServerLogin struct {
	Name  string `json:"name"`
	Label string `json:"label"`
	URL   string `json:"url"`
	Key   string `json:"token"`
}

func (a *app) cmdDesktopLogin(args []string, stdin io.Reader) (int, error) {
	if len(args) != 1 || args[0] != "server" {
		return 1, errors.New("expected server")
	}
	var form desktopServerLogin
	if err := loadoutForm("login", stdin, desktopProjectLimit, &form); err != nil {
		return 1, err
	}
	code, err := a.loginServer(serverLogin{name: form.Name, label: form.Label, url: form.URL, form: true, key: []byte(form.Key)})
	result := desktopProjectResult{Saved: err == nil && code == 0}
	var refused *ui.UsageError
	switch {
	case errors.As(err, &refused):
		result.Error = sentence(refused.Headline)
		// Below the first line the cause names a command, which the form has no use for.
		if cause, _, _ := strings.Cut(refused.Cause, "\n"); cause != "" {
			result.Error += " " + cause
		}
	case err != nil:
		result.Error = sentence(err.Error())
	}
	if encodeErr := json.NewEncoder(os.Stdout).Encode(result); encodeErr != nil || !result.Saved {
		return 1, encodeErr
	}
	return 0, nil
}
