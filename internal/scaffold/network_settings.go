package scaffold

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"github.com/AndrewDryga/coop/internal/egress"
	"github.com/AndrewDryga/coop/internal/project"
	"go.yaml.in/yaml/v3"
)

// NetworkSettings describes a project file edit only. Permission to use the
// resulting configuration always comes from the normal host approval review.
type NetworkSettings struct {
	Mode         string        `json:"mode"`
	Services     bool          `json:"services"`
	FromMode     string        `json:"from_mode"`
	FromServices bool          `json:"from_services"`
	Removed      []egress.Rule `json:"removed,omitempty"`
	Digest       string        `json:"digest,omitempty"`
	// CoveredBy is every rule in the file that already covers an added rule, which is then not added.
	CoveredBy []egress.Rule `json:"covered_by,omitempty"`
	// Proposed is the parsed preview, for a read-only host access review.
	Proposed *project.Project `json:"-"`
}

// The refusals a person can meet in coop net settings. The command shows each with its own headline
// and next step, so the text here only names the cause.
var (
	ErrSettingsChanged   = errors.New("project settings changed since the preview")
	ErrServicesOff       = errors.New("project services are off")
	ErrRulesNeedFiltered = errors.New("only filtered access uses host rules")
	ErrNetworkLayout     = errors.New("could not safely edit the network settings in .agent/project.yaml")
)

// ProjectNetworkSettings reads the current settings when mode is empty, previews
// a choice otherwise, and writes only a choice whose preview digest matches.
// rule is one rule to add. unrule is one rule to take out again: only entries that
// say exactly that rule are removed, never a wider rule that also covers it.
func ProjectNetworkSettings(repo string, inherited func() (egress.Mode, error), mode egress.Mode, services bool, digest string, rule, unrule *egress.Rule) (NetworkSettings, error) {
	var plan NetworkSettings
	path, err := filepath.EvalSymlinks(repo)
	if err != nil {
		return plan, err
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return plan, err
	}
	defer root.Close()
	before, present, err := readProjectFile(root, project.File, project.File)
	if err != nil {
		return plan, err
	}
	if present {
		defer before.dir.Close()
	}
	p, err := project.Parse(before.data)
	if err != nil {
		return plan, err
	}
	b := &p.Box
	current := egress.Mode(b.Egress)
	if current == "" {
		current = egress.Filtered
		if len(b.EgressRules) == 0 {
			current, err = inherited()
			if err != nil {
				return plan, err
			}
		}
	}
	network := b.Network == nil || *b.Network
	on := network
	// Filtered service rules start their targets even with network: false.
	for _, r := range b.EgressRules {
		if r.To.Service != "" {
			on = true
		}
	}
	plan.FromMode, plan.FromServices = current.Word(), on
	if mode == "" {
		mode, services = current, on
	}
	plan.Mode, plan.Services = mode.Word(), services
	if rule != nil {
		if current != egress.Filtered || mode != current || services != on {
			return plan, ErrRulesNeedFiltered
		}
		// This command never adds a service rule while the file says network: false. Whether a
		// service starts is decided by the approval, which shows every service rule and pins its
		// definition.
		if rule.To.Service != "" && b.Network != nil && !*b.Network {
			return plan, ErrServicesOff
		}
		// A second rule would not narrow what the approval grants: it takes the file's rules whole.
		// So the edit is skipped, and every rule that covers the request is named, because those
		// rules, approved or not, are what the approval will show. Naming one would let the file
		// choose a narrow one to stand in front of a wide one.
		existing, err := egress.NormalizeRules(b.EgressRules)
		if err != nil {
			return plan, err
		}
		for _, r := range existing {
			if egress.Covers(r, *rule) {
				plan.CoveredBy = append(plan.CoveredBy, r)
			}
		}
		if len(plan.CoveredBy) != 0 {
			rule = nil
		}
		if rule != nil {
			b.EgressRules, err = egress.NormalizeRules(append(b.EgressRules, *rule))
			if err != nil {
				return plan, err
			}
		}
	}
	// same reports whether one entry of the file is exactly the rule to take out.
	var same func(egress.Rule) bool
	if unrule != nil {
		if current != egress.Filtered || mode != current || services != on {
			return plan, ErrRulesNeedFiltered
		}
		target, err := egress.NormalizeRules([]egress.Rule{*unrule})
		if err != nil || len(target) != 1 {
			return plan, ErrNetworkLayout
		}
		same = func(r egress.Rule) bool {
			one, err := egress.NormalizeRules([]egress.Rule{r})
			return err == nil && len(one) == 1 && reflect.DeepEqual(one[0], target[0])
		}
		var keep []egress.Rule
		for _, r := range b.EgressRules {
			if same(r) {
				plan.Removed = append(plan.Removed, r)
			} else {
				keep = append(keep, r)
			}
		}
		if len(plan.Removed) > 0 {
			b.EgressRules = keep
			// Rules implicitly select filtered. Removing the last one must never
			// fall back to a previously saved Open preference.
			if b.Egress == "" && len(keep) == 0 {
				b.Egress = string(egress.Filtered)
			}
		}
	}
	if current == mode && on == services && rule == nil && len(plan.Removed) == 0 {
		if digest != "" {
			return plan, ErrSettingsChanged
		}
		return plan, nil
	}
	if rule == nil && unrule == nil {
		if services != network {
			b.Network = &services
		}
		var keep []egress.Rule
		for _, r := range b.EgressRules {
			if mode != egress.Filtered || (!services && r.To.Service != "") {
				plan.Removed = append(plan.Removed, r)
			} else {
				keep = append(keep, r)
			}
		}
		if len(plan.Removed) > 0 {
			b.EgressRules = keep
			// A mode or services change keeps only the host rules of a filtered project.
			filtered := len(keep) > 0
			same = func(r egress.Rule) bool { return !filtered || r.To.Service != "" }
		}
		// Rules implicitly select filtered. Removing the last one must never
		// fall back to a previously saved Open preference.
		if mode != current || b.Egress == "" && len(plan.Removed) > 0 && len(keep) == 0 {
			b.Egress = string(mode)
		}
	}
	next, err := editNetworkYAML(before.data, p, same, rule)
	if err != nil {
		return plan, err
	}
	// Cover the precise file, checkout and choice. Identical settings in a
	// different fork or a concurrent edit cannot share a save.
	sum := sha256.New()
	fmt.Fprintf(sum, "coop-network-edit-v1\x00%s\x00%t\x00%s:%t\x00%s:%t\x00", path, present, plan.FromMode, on, plan.Mode, services)
	sum.Write(before.data)
	sum.Write([]byte{0})
	sum.Write(next)
	plan.Digest = fmt.Sprintf("%x", sum.Sum(nil))
	if digest == "" {
		plan.Proposed = p
		return plan, nil
	}
	if digest != plan.Digest {
		return plan, ErrSettingsChanged
	}
	if !present {
		created, err := writeNewRepoFile(path, filepath.Join(path, project.File), next, 0644, writeAndSync)
		if err != nil {
			return plan, err
		}
		if !created {
			return plan, ErrSettingsChanged
		}
		return plan, nil
	}
	tmp, err := stageProjectFile(before, project.File, next, writeAndSync)
	if err != nil {
		return plan, err
	}
	defer before.dir.Remove(tmp)
	now, exists, err := readProjectFile(root, project.File, project.File)
	if err != nil {
		return plan, err
	}
	if !exists {
		return plan, ErrSettingsChanged
	}
	defer now.dir.Close()
	if !os.SameFile(before.info, now.info) || !bytes.Equal(before.data, now.data) {
		return plan, ErrSettingsChanged
	}
	if err := before.dir.Rename(tmp, before.name); err != nil {
		return plan, fmt.Errorf("replace %s: %w", project.File, err)
	}
	return plan, nil
}

// Keep comments, spacing and unrelated configuration in the project's own
// format. Use YAML positions rather than matching keys in comments or scripts.
// remove, when set, says which entries of egress_rules leave the file.
func editNetworkYAML(data []byte, want *project.Project, remove func(egress.Rule) bool, rule *egress.Rule) ([]byte, error) {
	// yaml.v3 counts these as newlines too. Do not use such line numbers
	// as indexes into an LF-delimited document.
	if strings.ContainsAny(strings.ReplaceAll(string(data), "\r\n", ""), "\r\u0085\u2028\u2029") {
		return nil, ErrNetworkLayout
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, ErrNetworkLayout
	}
	lines := strings.Split(string(data), "\n")
	var box *yaml.Node
	at := len(lines)
	if at > 0 && lines[at-1] == "" {
		at--
	}
	if len(doc.Content) > 0 {
		root := doc.Content[0]
		if root.Kind != yaml.MappingNode || root.Style&yaml.FlowStyle != 0 {
			return nil, ErrNetworkLayout
		}
		for i := 0; i < len(root.Content); i += 2 {
			if root.Content[i].Value == "box" {
				box, at = root.Content[i+1], root.Content[i].Line
			}
		}
	}
	var add []string
	indent := "  "
	if box == nil {
		add = append(add, "box:")
		box = &yaml.Node{Kind: yaml.MappingNode}
	} else if box.Kind != yaml.MappingNode {
		return nil, ErrNetworkLayout
	} else if len(box.Content) > 0 {
		indent = strings.Repeat(" ", box.Content[0].Column-1)
	}
	flow := box.Style&yaml.FlowStyle != 0
	for _, field := range []struct{ key, value string }{
		{"egress", egress.Mode(want.Box.Egress).Word()},
		{"network", strconv.FormatBool(want.Box.Network != nil && *want.Box.Network)},
	} {
		if field.value == "" || field.key == "network" && want.Box.Network == nil {
			continue
		}
		var val *yaml.Node
		for i := 0; i < len(box.Content); i += 2 {
			if box.Content[i].Value == field.key {
				val = box.Content[i+1]
			}
		}
		if val == nil && !flow {
			add = append(add, indent+field.key+": "+field.value)
			continue
		}
		if val != nil && val.Value == field.value {
			continue
		}
		if val == nil {
			val = &yaml.Node{}
			box.Content = append(box.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: field.key}, val)
		}
		if flow {
			*val = yaml.Node{Kind: yaml.ScalarNode, Value: field.value}
		} else {
			if val.Kind != yaml.ScalarNode || val.Line < 1 {
				return nil, ErrNetworkLayout
			}
			line := lines[val.Line-1]
			if val.Column-1 > len(line) {
				return nil, ErrNetworkLayout
			}
			suffix := ""
			if val.LineComment != "" {
				suffix = " " + val.LineComment
			}
			lines[val.Line-1] = line[:val.Column-1] + field.value + suffix
		}
	}
	if rule != nil {
		var item yaml.Node
		if err := item.Encode(rule); err != nil {
			return nil, err
		}
		item.Style = yaml.FlowStyle
		var list *yaml.Node
		for i := 0; i < len(box.Content); i += 2 {
			if box.Content[i].Value == "egress_rules" {
				list = box.Content[i+1]
			}
		}
		if list == nil {
			list = &yaml.Node{Kind: yaml.SequenceNode, Style: yaml.FlowStyle}
			box.Content = append(box.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "egress_rules"}, list)
		}
		if list.Kind != yaml.SequenceNode {
			return nil, ErrNetworkLayout
		}
		switch {
		case flow:
			list.Content = append(list.Content, &item)
		case list.Line > 0 && list.Style&yaml.FlowStyle != 0:
			list.Content = append(list.Content, &item)
			raw, err := yaml.Marshal(list)
			if err != nil {
				return nil, ErrNetworkLayout
			}
			lines[list.Line-1] = indent + "egress_rules: " + strings.TrimSpace(string(raw))
		default:
			pad := indent + "  "
			if list.Line == 0 {
				add = append(add, indent+"egress_rules:")
			} else {
				at = lastNetworkLine(list)
				pad = strings.Repeat(" ", list.Column-1)
			}
			raw, err := yaml.Marshal(&item)
			if err != nil {
				return nil, ErrNetworkLayout
			}
			add = append(add, pad+"- "+strings.TrimSpace(string(raw)))
		}
	}
	drop := make(map[int]bool)
	if remove != nil {
		for i := 0; i < len(box.Content); i += 2 {
			k, v := box.Content[i], box.Content[i+1]
			if k.Value != "egress_rules" {
				continue
			}
			if v.Kind != yaml.SequenceNode {
				return nil, ErrNetworkLayout
			}
			var kept []*yaml.Node
			for _, item := range v.Content {
				var rule egress.Rule
				if err := item.Decode(&rule); err != nil {
					return nil, ErrNetworkLayout
				}
				if !remove(rule) {
					kept = append(kept, item)
					continue
				}
				if !flow && v.Style&yaml.FlowStyle == 0 {
					end := lastNetworkLine(item)
					for n := item.Line; n <= end; n++ {
						drop[n] = true
					}
				}
			}
			v.Content = kept
			if len(kept) == 0 {
				if flow {
					box.Content = append(box.Content[:i], box.Content[i+2:]...)
				} else {
					drop[k.Line] = true
				}
			} else if !flow && v.Style&yaml.FlowStyle != 0 {
				raw, err := yaml.Marshal(v)
				if err != nil {
					return nil, ErrNetworkLayout
				}
				lines[k.Line-1] = indent + "egress_rules: " + strings.TrimSpace(string(raw))
			}
			break
		}
	}
	if flow {
		raw, err := yaml.Marshal(box)
		if err != nil {
			return nil, ErrNetworkLayout
		}
		lines[at-1] = "box: " + strings.TrimSpace(string(raw))
	}
	var out []string
	for i, line := range lines {
		if i == at {
			out = append(out, add...)
		}
		if !drop[i+1] {
			out = append(out, line)
		}
	}
	if at == len(lines) {
		out = append(out, add...)
	}
	text := strings.Join(out, "\n")
	if bytes.Contains(data, []byte("\r\n")) {
		text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\n", "\r\n")
	}
	next := []byte(text)
	got, err := project.Parse(next)
	if err != nil || !reflect.DeepEqual(got, want) || len(next) > maxReadBytes {
		return nil, ErrNetworkLayout
	}
	return next, nil
}

func lastNetworkLine(n *yaml.Node) int {
	last := n.Line
	for _, child := range n.Content {
		last = max(last, lastNetworkLine(child))
	}
	return last
}
