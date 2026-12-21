package scaffold

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/AndrewDryga/coop/internal/project"
	"go.yaml.in/yaml/v3"
)

var (
	// ErrSecretLayout says box.secrets is written in a form this cannot extend without rewriting
	// the person's file, such as a flow mapping.
	ErrSecretLayout = errors.New("could not safely add the secret to .agent/project.yaml; add it there yourself")
	// ErrSecretListed says the project already lists a secret by this name.
	ErrSecretListed = errors.New("the project already lists a secret by this name")
)

// AddProjectSecret lists one secret under box.secrets in the project file, with the requests its
// value may be sent on. It adds lines and changes no other: comments, spacing and every other
// setting stay as they are. The result is the file co:op's own parser reads back as exactly the
// old project plus this entry, or nothing is written. Listing grants nothing by itself: a run uses
// the secret only after the person approves the project's access and saves its value.
func AddProjectSecret(repo, name string, requests []string) error {
	// The name is written as a plain key, so it holds nothing YAML reads as syntax.
	plain := name != "" && strings.IndexFunc(name, func(r rune) bool {
		return !(r == '_' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	}) < 0 && (name[0] < '0' || name[0] > '9')
	if !plain {
		return errors.New("a secret's name is letters, digits and \"_\", and does not start with a digit")
	}
	if len(requests) == 0 {
		return errors.New("name at least one request the secret may be sent on, " + "such as GET https://api.github.com/**")
	}
	// The entry alone first: the parser judges the name and every request, in its own words, and
	// gives each request the form it reads it in, which is the form written.
	alone, err := addSecretYAML(nil, name, requests)
	if err != nil {
		return err
	}
	only, err := project.Parse(alone)
	if err != nil {
		return err
	}
	requests = slices.Clone(only.Box.Secrets[name].Requests)
	if len(requests) == 0 {
		return ErrSecretLayout
	}
	path, err := filepath.EvalSymlinks(repo)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	before, present, err := readProjectFile(root, project.File, project.File)
	if err != nil {
		return err
	}
	if present {
		defer before.dir.Close()
	}
	want, err := project.Parse(before.data)
	if err != nil {
		return err
	}
	if _, listed := want.Box.Secrets[name]; listed {
		return ErrSecretListed
	}
	if want.Box.Secrets == nil {
		want.Box.Secrets = project.Secrets{}
	}
	want.Box.Secrets[name] = project.Secret{Requests: slices.Clone(requests)}
	next, err := addSecretYAML(before.data, name, requests)
	if err != nil {
		return err
	}
	// The file with the entry must read as the old project plus the entry, and nothing else.
	got, err := project.Parse(next)
	if err != nil || !reflect.DeepEqual(got, want) || len(next) > maxReadBytes {
		return ErrSecretLayout
	}
	if !present {
		created, err := writeNewRepoFile(path, filepath.Join(path, project.File), next, 0644, writeAndSync)
		if err != nil {
			return err
		}
		if !created {
			return ErrSettingsChanged
		}
		return nil
	}
	tmp, err := stageProjectFile(before, project.File, next, writeAndSync)
	if err != nil {
		return err
	}
	defer before.dir.Remove(tmp)
	now, exists, err := readProjectFile(root, project.File, project.File)
	if err != nil {
		return err
	}
	if !exists {
		return ErrSettingsChanged
	}
	defer now.dir.Close()
	if !os.SameFile(before.info, now.info) || !bytes.Equal(before.data, now.data) {
		return ErrSettingsChanged
	}
	if err := before.dir.Rename(tmp, before.name); err != nil {
		return fmt.Errorf("replace %s: %w", project.File, err)
	}
	return nil
}

// addSecretYAML inserts the entry's lines after the last line of box.secrets, of box, or of the
// file, whichever is the innermost that exists, at that mapping's own indent.
func addSecretYAML(data []byte, name string, requests []string) ([]byte, error) {
	if strings.ContainsAny(strings.ReplaceAll(string(data), "\r\n", ""), "\r\u0085  ") {
		return nil, ErrSecretLayout
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, ErrSecretLayout
	}
	lines := strings.Split(string(data), "\n")
	at := len(lines)
	if at > 0 && lines[at-1] == "" {
		at--
	}
	block := func(n *yaml.Node) bool { return n.Kind == yaml.MappingNode && n.Style&yaml.FlowStyle == 0 }
	child := func(n *yaml.Node, key string) *yaml.Node {
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == key {
				return n.Content[i+1]
			}
		}
		return nil
	}
	var box, secrets *yaml.Node
	if len(doc.Content) > 0 {
		root := doc.Content[0]
		if !block(root) {
			return nil, ErrSecretLayout
		}
		box = child(root, "box")
	}
	var add []string
	boxIndent := "  "
	switch {
	case box == nil:
		add = append(add, "box:")
	case !block(box) || len(box.Content) == 0:
		return nil, ErrSecretLayout
	default:
		boxIndent = strings.Repeat(" ", box.Content[0].Column-1)
		at = lastNetworkLine(box)
		secrets = child(box, "secrets")
	}
	indent := boxIndent + "  "
	switch {
	case secrets == nil:
		add = append(add, boxIndent+"secrets:")
	case !block(secrets) || len(secrets.Content) == 0:
		return nil, ErrSecretLayout
	default:
		indent = strings.Repeat(" ", secrets.Content[0].Column-1)
		at = lastNetworkLine(secrets)
	}
	// A quoted scalar: a request holds "*", ":" and "#", which a plain one would misread.
	quote := func(s string) string {
		out, _ := json.Marshal(s)
		return string(out)
	}
	add = append(add, indent+name+":")
	for _, request := range requests {
		add = append(add, indent+"  - "+quote(request))
	}
	out := slices.Concat(lines[:at], add, lines[at:])
	if at == len(lines) {
		out = append(out, "")
	}
	text := strings.Join(out, "\n")
	if bytes.Contains(data, []byte("\r\n")) {
		text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\n", "\r\n")
	}
	return []byte(text), nil
}
