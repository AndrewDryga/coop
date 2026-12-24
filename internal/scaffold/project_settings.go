package scaffold

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/AndrewDryga/coop/internal/project"
	"go.yaml.in/yaml/v3"
)

// ErrSettingLayout says a setting is written in a form this cannot change without rewriting the
// person's file, such as a flow mapping or a value over several lines.
var ErrSettingLayout = errors.New("could not safely change .agent/project.yaml; change the setting there yourself")

// BoxSettings is the part of box: the app's panel edits. An empty value is a setting the file does
// not have, so the person's own setting or co:op's default applies.
type BoxSettings struct {
	Memory string            `json:"memory"`
	CPUs   string            `json:"cpus"`
	Pids   string            `json:"pids"`
	Egress string            `json:"egress"` // open, filtered or offline
	Env    map[string]string `json:"env"`
}

// ProjectSettings is what the app's forms show, with the digest of the file it was read from.
type ProjectSettings struct {
	Digest string
	Checks []project.Check // one check without a name is the one-command form
	Box    BoxSettings
	SSH    []project.SSHHost
}

// ReadProjectSettings reads the settings the app edits. A missing file has none set.
func ReadProjectSettings(repo string) (ProjectSettings, error) {
	var settings ProjectSettings
	err := withProjectFile(repo, func(_ string, _ *os.Root, before projectFileSnapshot, _ bool) error {
		p, err := project.Parse(before.data)
		if err != nil {
			return err
		}
		settings = ProjectSettings{Digest: settingsDigest(before.data), Checks: gateChecks(p.Gate), SSH: p.Box.SSH, Box: BoxSettings{
			Memory: p.Box.Memory, CPUs: p.Box.CPUs, Pids: p.Box.Pids, Egress: egressWord(p.Box.Egress), Env: p.Box.Env,
		}}
		return nil
	})
	return settings, err
}

// SetProjectChecks makes checks the project's gate:, in their order. No checks takes gate: out. One
// check without a name is written as the one-command form.
func SetProjectChecks(repo, digest string, checks []project.Check) error {
	value := settingValue{}
	for _, check := range checks {
		if strings.TrimSpace(check.Command) == "" {
			return errors.New("give each check a command")
		}
		if check.Name == "" && len(checks) > 1 {
			return errors.New("give each check a name")
		}
		value.entries = append(value.entries, settingEntry{check.Name, check.Command})
	}
	if len(checks) == 1 && checks[0].Name == "" {
		value = settingValue{scalar: checks[0].Command}
	}
	return changeProjectSettings(repo, digest, func(data []byte) ([]byte, error) {
		return setSetting(data, "", "gate", value)
	}, func(p *project.Project) {
		p.Gate = project.Gate{}
		if value.scalar != "" {
			p.Gate.Command = value.scalar
		} else {
			p.Gate.Checks = slices.Clone(checks)
		}
	})
}

// SetProjectSSH replaces the box.ssh entry for the address was with host, adds host when was is empty,
// or takes the entry out when host is nil. Every other entry keeps its own lines. It grants nothing:
// a new or changed server still waits for coop approve.
func SetProjectSSH(repo, digest, was string, host *project.SSHHost) error {
	var want []project.SSHHost
	return changeProjectSettings(repo, digest, func(data []byte) ([]byte, error) {
		now, err := project.Parse(data)
		if err != nil {
			return nil, err
		}
		value := settingValue{}
		found := was == ""
		for i, entry := range now.Box.SSH {
			switch {
			case entry.Address() != was:
				value.rows = append(value.rows, settingRow{kept: i + 1})
				want = append(want, entry)
				continue
			case host != nil:
				value.rows = append(value.rows, sshRow(*host))
				want = append(want, *host)
			}
			found = true
		}
		if !found {
			return nil, ErrSettingsChanged
		}
		if was == "" && host != nil {
			value.rows = append(value.rows, sshRow(*host))
			want = append(want, *host)
		}
		return setSetting(data, "box", "ssh", value)
	}, func(p *project.Project) { p.Box.SSH = want })
}

func sshRow(host project.SSHHost) settingRow {
	row := settingRow{fields: []settingEntry{{"host", host.Host}}}
	if host.Port != project.DefaultSSHPort {
		row.fields = append(row.fields, settingEntry{"port", strconv.Itoa(host.Port)})
	}
	for _, field := range []settingEntry{{"user", host.User}, {"key", host.Key}, {"host_key", host.HostKey}} {
		if field.value != "" {
			row.fields = append(row.fields, field)
		}
	}
	return row
}

// SetProjectBox gives box: these values and leaves its other settings alone. It grants nothing: a
// project that asks for a wider network still waits for coop approve.
func SetProjectBox(repo, digest string, want BoxSettings) error {
	env := settingValue{}
	for _, name := range slices.Sorted(maps.Keys(want.Env)) {
		env.entries = append(env.entries, settingEntry{name, want.Env[name]})
	}
	return changeProjectSettings(repo, digest, func(data []byte) ([]byte, error) {
		now, err := project.Parse(data)
		if err != nil {
			return nil, err
		}
		for _, field := range []struct {
			key      string
			now, new string
		}{
			{"egress", egressWord(now.Box.Egress), want.Egress},
			{"memory", now.Box.Memory, want.Memory},
			{"cpus", now.Box.CPUs, want.CPUs},
			{"pids", now.Box.Pids, want.Pids},
		} {
			if field.now == field.new {
				continue
			}
			if data, err = setSetting(data, "box", field.key, settingValue{scalar: field.new}); err != nil {
				return nil, err
			}
		}
		if maps.Equal(now.Box.Env, want.Env) {
			return data, nil
		}
		return setSetting(data, "box", "env", env)
	}, func(p *project.Project) {
		// The parser's own form of each value, so a refused one is refused in its words.
		p.Box.Memory, p.Box.CPUs, p.Box.Pids = strings.TrimSpace(want.Memory), strings.TrimSpace(want.CPUs), want.Pids
		p.Box.Egress, p.Box.Env = want.Egress, want.Env
		if want.Egress == "offline" {
			p.Box.Egress = "none"
		}
	})
}

func gateChecks(gate project.Gate) []project.Check {
	if len(gate.Checks) == 0 && strings.TrimSpace(gate.Command) != "" {
		return []project.Check{{Command: gate.Command}}
	}
	return gate.Checks
}

// egressWord is a mode in the word the file uses: the parser holds offline as none.
func egressWord(mode string) string {
	if mode == "none" {
		return "offline"
	}
	return mode
}

func settingsDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func withProjectFile(repo string, use func(path string, root *os.Root, before projectFileSnapshot, present bool) error) error {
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
	return use(path, root, before, present)
}

// changeProjectSettings writes edit's file when co:op's own parser reads it as the old project with
// exactly want's change, and nothing otherwise. digest is the file the form was drawn from.
func changeProjectSettings(repo, digest string, edit func([]byte) ([]byte, error), want func(*project.Project)) error {
	return withProjectFile(repo, func(path string, root *os.Root, before projectFileSnapshot, present bool) error {
		if settingsDigest(before.data) != digest {
			return ErrSettingsChanged
		}
		wanted, err := project.Parse(before.data)
		if err != nil {
			return err
		}
		next, err := edit(before.data)
		if err != nil {
			return err
		}
		want(wanted)
		got, err := project.Parse(next)
		if err != nil {
			return err
		}
		if len(got.Box.Env) == 0 && len(wanted.Box.Env) == 0 {
			got.Box.Env, wanted.Box.Env = nil, nil
		}
		if len(got.Box.SSH) == 0 && len(wanted.Box.SSH) == 0 {
			got.Box.SSH, wanted.Box.SSH = nil, nil
		}
		if len(got.Gate.Checks) == 0 && len(wanted.Gate.Checks) == 0 {
			got.Gate.Checks, wanted.Gate.Checks = nil, nil
		}
		if !reflect.DeepEqual(got, wanted) || len(next) > maxReadBytes {
			return ErrSettingLayout
		}
		if string(next) == string(before.data) {
			return nil
		}
		if present {
			return swapSecretFile(root, before, next)
		}
		created, err := writeNewRepoFile(path, filepath.Join(path, project.File), next, 0644, writeAndSync)
		if err == nil && !created {
			err = ErrSettingsChanged
		}
		return err
	})
}

type settingEntry struct{ key, value string }

// settingRow is one mapping of a list: the one at kept, counted from 1, as it is written, or new fields.
type settingRow struct {
	kept   int
	fields []settingEntry
}

// settingValue is one scalar, a mapping's entries in order, or a list's rows. The zero value takes the
// key out.
type settingValue struct {
	scalar  string
	entries []settingEntry
	rows    []settingRow
}

// setSetting gives key, at the top level or in the parent mapping, a new value and changes no other
// line. An entry the mapping already had keeps its own lines and the comments above it.
func setSetting(data []byte, parent, key string, value settingValue) ([]byte, error) {
	if strings.ContainsAny(string(data), "\r\u0085\u2028\u2029") {
		return nil, ErrSettingLayout
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, ErrSettingLayout
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(data) == 0 {
		lines = nil
	}
	block := func(n *yaml.Node) bool { return n.Kind == yaml.MappingNode && n.Style&yaml.FlowStyle == 0 }
	find := func(n *yaml.Node, name string) (k, v *yaml.Node) {
		for i := 0; n != nil && i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == name {
				return n.Content[i], n.Content[i+1]
			}
		}
		return nil, nil
	}
	var in *yaml.Node
	if len(doc.Content) > 0 && doc.Content[0].ShortTag() != "!!null" {
		if in = doc.Content[0]; !block(in) {
			return nil, ErrSettingLayout
		}
	}
	indent, at := "", len(lines)
	var head []string
	if parent != "" {
		parentKey, node := find(in, parent)
		switch {
		case parentKey == nil:
			head, indent, in = []string{parent + ":"}, "  ", nil
		case node.ShortTag() == "!!null" && node.Value == "":
			at, indent, in = parentKey.Line, "  ", nil
		case !block(node) || len(node.Content) == 0:
			return nil, ErrSettingLayout
		default:
			in, indent, at = node, strings.Repeat(" ", node.Content[0].Column-1), lastNetworkLine(node)
		}
	}
	keyNode, old := find(in, key)
	first, last := at+1, at
	if keyNode != nil {
		if old.Kind == yaml.AliasNode || old.Anchor != "" {
			return nil, ErrSettingLayout
		}
		first, last = keyNode.Line, lastNetworkLine(old)
	}
	if last > len(lines) {
		return nil, ErrSettingLayout
	}
	var body []string
	switch {
	case value.scalar != "":
		text, err := yamlScalar(value.scalar)
		if err != nil {
			return nil, err
		}
		line := indent + key + ": " + text
		if old != nil && old.Kind == yaml.ScalarNode && old.LineComment != "" {
			line += " " + old.LineComment
		}
		body = []string{line}
	case len(value.entries) > 0:
		keyLine, inner := indent+key+":", indent+"  "
		kept := map[string][]string{}
		if old != nil && old.Kind == yaml.MappingNode {
			if !block(old) || len(old.Content) == 0 {
				return nil, ErrSettingLayout
			}
			keyLine, inner = lines[keyNode.Line-1], strings.Repeat(" ", old.Content[0].Column-1)
			from := keyNode.Line
			for i := 0; i+1 < len(old.Content); i += 2 {
				k, v := old.Content[i], old.Content[i+1]
				to := lastNetworkLine(v)
				if v.Kind == yaml.ScalarNode {
					kept[k.Value+"\x00"+v.Value] = lines[from:to]
				}
				from = to
			}
		}
		body = []string{keyLine}
		for _, entry := range value.entries {
			if own, ok := kept[entry.key+"\x00"+entry.value]; ok {
				body = append(body, own...)
				continue
			}
			name, err := yamlScalar(entry.key)
			if err != nil {
				return nil, err
			}
			text, err := yamlScalar(entry.value)
			if err != nil {
				return nil, err
			}
			body = append(body, inner+name+": "+text)
		}
	case len(value.rows) > 0:
		keyLine, inner := indent+key+":", indent+"  "
		var own [][]string
		if old != nil {
			if old.Kind != yaml.SequenceNode || old.Style&yaml.FlowStyle != 0 || len(old.Content) == 0 {
				return nil, ErrSettingLayout
			}
			keyLine, inner = lines[keyNode.Line-1], strings.Repeat(" ", old.Column-1)
			from := keyNode.Line
			for _, item := range old.Content {
				to := lastNetworkLine(item)
				own = append(own, lines[from:to])
				from = to
			}
		}
		body = []string{keyLine}
		for _, row := range value.rows {
			if row.kept != 0 {
				if row.kept > len(own) {
					return nil, ErrSettingLayout
				}
				body = append(body, own[row.kept-1]...)
				continue
			}
			lead := inner + "- "
			for _, field := range row.fields {
				text := field.value
				if field.key != "port" { // a number, which quotes would make text
					var err error
					if text, err = yamlScalar(field.value); err != nil {
						return nil, err
					}
				}
				body = append(body, lead+field.key+": "+text)
				lead = inner + "  "
			}
		}
	case keyNode == nil:
		return data, nil
	}
	if keyNode == nil {
		body = append(head, body...)
	}
	return []byte(strings.Join(slices.Concat(lines[:first-1], body, lines[last:]), "\n") + "\n"), nil
}

// yamlScalar is s on one line, plain where YAML reads it back as the same string.
func yamlScalar(s string) (string, error) {
	if strings.ContainsAny(s, "\r\n\x00") {
		return "", errors.New("write each value on one line")
	}
	out, err := yaml.Marshal(s)
	if err != nil {
		return "", err
	}
	text := strings.TrimSuffix(string(out), "\n")
	if strings.Contains(text, "\n") {
		return "", ErrSettingLayout
	}
	return text, nil
}
