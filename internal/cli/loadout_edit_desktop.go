package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/box"
	"github.com/AndrewDryga/coop/internal/networkstate"
	"github.com/AndrewDryga/coop/internal/project"
	"github.com/AndrewDryga/coop/internal/scaffold"
	"github.com/AndrewDryga/coop/internal/sshagent"
	"github.com/AndrewDryga/coop/internal/ui"
	"golang.org/x/crypto/ssh"
)

// The desktop app's MCP and SSH forms. Everything a form holds arrives on standard input, since a
// token has no place in an argument, and the answer never repeats it.

type desktopMCPForm struct {
	Digest   string   `json:"digest"`
	New      bool     `json:"new"`
	Name     string   `json:"name"`
	URL      string   `json:"url"`
	Program  string   `json:"program"`
	Token    string   `json:"token"`
	All      bool     `json:"all"`
	Projects []string `json:"projects"`
}

type desktopMCPTest struct {
	Tools   []box.MCPTool `json:"tools"`
	Seconds float64       `json:"seconds"`
	Error   string        `json:"error,omitempty"`
}

type desktopSSHForm struct {
	Digest string          `json:"digest"`
	Was    string          `json:"was"` // the entry's host:port, "" to add one
	Host   *desktopSSHHost `json:"host"`
}

type desktopSSHKey struct {
	Fingerprint string `json:"fingerprint"`
	Type        string `json:"type"`
	Comment     string `json:"comment"`
}

func loadoutForm(command string, stdin io.Reader, limit int64, form any) error {
	if secretSaveHasTerminal() {
		return &ui.UsageError{Headline: "This command is not for a terminal", Cause: "Change it in the desktop app, or in its file.", Rows: [][2]string{{"Help:", "coop help " + command}}}
	}
	decoder := json.NewDecoder(io.LimitReader(stdin, limit))
	decoder.DisallowUnknownFields()
	if decoder.Decode(form) != nil {
		return errors.New("the form could not be read")
	}
	return nil
}

func loadoutSaved(err error, changed error) (int, error) {
	result := desktopProjectResult{Saved: err == nil, Changed: errors.Is(err, changed)}
	if err != nil {
		result.Error = sentence(err.Error())
	}
	if encodeErr := json.NewEncoder(os.Stdout).Encode(result); encodeErr != nil || err != nil {
		return 1, encodeErr
	}
	return 0, nil
}

func (a *app) cmdDesktopMCP(args []string, stdin io.Reader) (int, error) {
	if len(args) != 1 || !slices.Contains([]string{"save", "delete", "test"}, args[0]) {
		return 1, errors.New("expected save, delete or test")
	}
	var form desktopMCPForm
	if err := loadoutForm("mcp", stdin, desktopProjectLimit, &form); err != nil {
		return 2, err
	}
	switch args[0] {
	case "test":
		started := time.Now()
		tools, err := box.TestMCPServer(context.Background(), a.cfg, form.Name, form.URL, form.Token)
		answer := desktopMCPTest{Tools: tools, Seconds: time.Since(started).Seconds()}
		if err != nil {
			answer.Tools, answer.Error = []box.MCPTool{}, sentence(err.Error())
		}
		return 0, json.NewEncoder(os.Stdout).Encode(answer)
	case "delete":
		return loadoutSaved(box.DeleteMCPServer(a.cfg, form.Name, form.Digest), box.ErrMCPChanged)
	}
	words, err := splitWords(form.Program)
	if err != nil {
		return loadoutSaved(err, box.ErrMCPChanged)
	}
	change := box.MCPServerChange{Digest: form.Digest, New: form.New, Name: form.Name, URL: form.URL, Token: form.Token, All: form.All, Projects: form.Projects}
	if len(words) != 0 {
		change.Command, change.Args = words[0], words[1:]
	}
	return loadoutSaved(box.SaveMCPServer(a.cfg, change), box.ErrMCPChanged)
}

func (a *app) cmdDesktopSSH(args []string, stdin io.Reader) (int, error) {
	if len(args) == 1 && args[0] == "keys" {
		keys, err := sshagent.AgentKeys()
		answer := struct {
			Keys []desktopSSHKey `json:"keys"`
			// Files are the private keys in ~/.ssh the agent does not hold, for the ssh-add command.
			Files []string `json:"files"`
			Error string   `json:"error,omitempty"`
		}{Keys: []desktopSSHKey{}, Files: []string{}}
		if err != nil {
			answer.Error = "co:op could not reach your SSH agent."
		}
		for _, key := range keys {
			answer.Keys = append(answer.Keys, desktopSSHKey(key))
		}
		if home, homeErr := os.UserHomeDir(); homeErr == nil {
			answer.Files = append(answer.Files, sshagent.KeyFiles(filepath.Join(home, ".ssh"), keys)...)
		}
		return 0, json.NewEncoder(os.Stdout).Encode(answer)
	}
	if len(args) != 1 || args[0] != "save" && args[0] != "test" {
		return 1, errors.New("expected keys, save or test")
	}
	var form desktopSSHForm
	if err := loadoutForm("config", stdin, desktopProjectLimit, &form); err != nil {
		return 2, err
	}
	var host *project.SSHHost
	if form.Host != nil {
		host = &project.SSHHost{Host: strings.ToLower(form.Host.Host), Port: form.Host.Port, User: form.Host.User, Key: form.Host.Key, HostKey: form.Host.HostKey}
	}
	if args[0] == "test" {
		if host == nil {
			return 1, errors.New("the form names no server")
		}
		return loadoutSaved(testSSH(context.Background(), *host), scaffold.ErrSettingsChanged)
	}
	if form.Was == "" && host == nil {
		return 1, errors.New("the form names no server")
	}
	repo, err := box.ResolveRepo(a.cfg.RepoOverride)
	if err != nil {
		return 1, err
	}
	return loadoutSaved(scaffold.SetProjectSSH(repo, form.Digest, form.Was, host), scaffold.ErrSettingsChanged)
}

// testSSH signs in once to the server a form names, before anything lists it: with the chosen key, as
// the chosen user. The server's identity is read first and must not contradict ~/.ssh/known_hosts.
// It pins nothing: the approval reads the identity again and asks the person to trust it.
func testSSH(ctx context.Context, host project.SSHHost) error {
	target, err := project.ParseSSHTarget(host.Address())
	switch {
	case err != nil:
		return err
	case !project.ValidSSHUser(host.User):
		return errors.New("use the name you sign in as, such as git")
	case !project.ValidSSHFingerprint(host.Key):
		return errors.New("choose a key first")
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	reader := &sshApproval{scan: sshScanHostKeys, known: sshKnownHosts, lookup: sshLookupHost}
	hosts, knownErr, err := reader.readHostKeys(ctx, []box.SSHPlanEntry{{Request: networkstate.SSHGrant{Host: target.Host, Port: target.Port, HostKey: host.HostKey}}})
	switch {
	case err != nil:
		return errors.New("the server did not answer in time")
	case knownErr != nil:
		return errors.New("co:op could not read your ~/.ssh/known_hosts")
	case hosts[0].problem != "":
		return errors.New(hosts[0].problem)
	}
	var pinned []ssh.PublicKey
	for _, offered := range hosts[0].offered {
		switch offered.known.State {
		case sshagent.KnownDifferent, sshagent.KnownRevoked:
			return errors.New("this server is not the one in your ~/.ssh/known_hosts. Ask its owner before you go on")
		}
		pinned = append(pinned, offered.key)
	}
	return sshagent.SignIn(ctx, target.Host, target.Port, host.User, host.Key, pinned)
}

// splitWords splits a command line into its words the way a shell reads quotes and backslashes. It
// expands nothing: no shell runs the program.
func splitWords(line string) ([]string, error) {
	var words []string
	var word strings.Builder
	in, quote, escaped := false, rune(0), false
	for _, r := range line {
		switch {
		case escaped:
			if quote == '"' && r != '"' && r != '\\' {
				word.WriteRune('\\')
			}
			word.WriteRune(r)
			escaped = false
		case r == '\\' && quote != '\'':
			in, escaped = true, true
		case quote != 0 && r == quote:
			quote = 0
		case quote == 0 && (r == '\'' || r == '"'):
			in, quote = true, r
		case quote == 0 && (r == ' ' || r == '\t'):
			if in {
				words = append(words, word.String())
				word.Reset()
				in = false
			}
		case r < 0x20 || r == 0x7f:
			return nil, errors.New("write the program on one line")
		default:
			in = true
			word.WriteRune(r)
		}
	}
	if quote != 0 || escaped {
		return nil, errors.New("the program has a quote or a backslash with nothing after it")
	}
	if in {
		words = append(words, word.String())
	}
	return words, nil
}

// joinWords is the line splitWords reads back as words.
func joinWords(words []string) string {
	out := make([]string, len(words))
	for i, word := range words {
		if word == "" || strings.ContainsAny(word, " \t\\'\"") {
			word = "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
		}
		out[i] = word
	}
	return strings.Join(out, " ")
}
