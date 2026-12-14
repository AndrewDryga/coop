package box

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"go.yaml.in/yaml/v3"
)

type appleStep struct {
	complete                 bool
	stopSeconds              int
	name                     string
	service                  serviceSpec
	args, cmd, env, check    []string
	deps                     map[string]string
	interval, timeout, grace time.Duration
	retries                  int
}

func appleWords(v any) ([]string, error) {
	var words []string
	switch x := v.(type) {
	case nil:
	case string:
		words = config.ShellSplit(x)
	case []any:
		for _, v := range x {
			w, ok := v.(string)
			if !ok {
				return nil, errors.New("expected a list of strings")
			}
			words = append(words, w)
		}
	default:
		return nil, errors.New("expected a command or list")
	}
	for i := range words {
		words[i] = strings.ReplaceAll(words[i], "$$", "$")
	}
	return words, nil
}

func appleValues(v any) (map[string]string, error) {
	values, err := appleAssignments(v)
	if err != nil {
		return nil, err
	}
	for k, s := range values {
		values[k] = strings.ReplaceAll(s, "$$", "$")
	}
	return values, nil
}

func appleAssignments(v any) (map[string]string, error) {
	values := map[string]string{}
	switch x := v.(type) {
	case nil:
	case []any:
		for _, a := range x {
			s, ok := a.(string)
			k, val, eq := strings.Cut(s, "=")
			if !ok || !eq {
				return nil, errors.New("expected explicit key=value")
			}
			values[k] = val
		}
	case map[string]any:
		for k, a := range x {
			switch a.(type) {
			case string, int, bool, float64:
			default:
				return nil, errors.New("expected scalar value")
			}
			values[k] = fmt.Sprint(a)
		}
	default:
		return nil, errors.New("expected a map or list")
	}
	for k, s := range values {
		if k == "" || strings.HasPrefix(k, "-") || strings.ContainsAny(k, "=\x00\r\n") || strings.ContainsAny(s, "\x00\r\n") {
			return nil, errors.New("invalid service assignment")
		}

	}
	return values, nil
}

func (p *appleStep) health(v any) error {
	if v == nil {
		return nil
	}
	h := struct {
		Test     any           `yaml:"test"`
		Interval time.Duration `yaml:"interval"`
		Timeout  time.Duration `yaml:"timeout"`
		Grace    time.Duration `yaml:"start_period"`
		Retries  int           `yaml:"retries"`
		Disable  bool          `yaml:"disable"`
	}{Interval: 30 * time.Second, Timeout: 30 * time.Second, Retries: 3}
	raw, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	d := yaml.NewDecoder(bytes.NewReader(raw))
	d.KnownFields(true)
	if err = d.Decode(&h); err != nil {
		return err
	}
	if h.Disable {
		return nil
	}
	if s, ok := h.Test.(string); ok {
		h.Test = []any{"CMD-SHELL", s}
	}
	w, err := appleWords(h.Test)
	if err != nil {
		return err
	}
	if len(w) == 1 && w[0] == "NONE" {
		return nil
	}
	if len(w) < 2 || h.Interval <= 0 || h.Timeout <= 0 || h.Retries < 1 || h.Grace < 0 {
		return errors.New("invalid service health check")
	}
	switch {
	case w[0] == "CMD":
		p.check = w[1:]
	case w[0] == "CMD-SHELL" && len(w) == 2:
		p.check = []string{"/bin/sh", "-c", w[1]}
	default:
		return errors.New("invalid service health command")
	}
	p.interval, p.timeout, p.grace, p.retries = h.Interval, h.Timeout, h.Grace, h.Retries
	return nil
}

func (p *appleStep) plan() error {
	s := p.service
	switch s.Restart {
	case "no", "":
		p.service.Restart = ""
	case "always", "unless-stopped", "on-failure":
	default:
		count, ok := strings.CutPrefix(s.Restart, "on-failure:")
		if _, err := strconv.ParseUint(count, 10, 31); !ok || err != nil {
			return errors.New("invalid restart policy")
		}
	}
	p.stopSeconds = 10
	if s.StopGracePeriod != "" {
		d, err := time.ParseDuration(s.StopGracePeriod)
		if err != nil || d < 0 {
			return errors.New("invalid stop_grace_period")
		}
		p.stopSeconds = int(d / time.Second)
		if d%time.Second != 0 {
			p.stopSeconds++
		}
	}
	for _, alias := range append(appleAliases(s), p.name) {
		if alias == "" || strings.EqualFold(alias, "localhost") || strings.ContainsAny(alias, " ,#\t\n\r\x00") {
			return errors.New("invalid service hostname")
		}
	}
	if s.Image == "" || strings.HasPrefix(s.Image, "-") || strings.ContainsAny(s.Image, " \n\r\t\x00") {
		return errors.New("invalid service image")
	}
	if err := p.health(s.Healthcheck); err != nil {
		return err
	}
	env, err := appleValues(s.Environment)
	if err != nil {
		return err
	}
	for _, k := range slices.Sorted(maps.Keys(env)) {
		p.env = append(p.env, k+"="+env[k])
	}
	ep, err := appleWords(s.Entrypoint)
	if err != nil {
		return err
	}
	p.cmd, err = appleWords(s.Command)
	if err != nil {
		return err
	}
	if len(ep) > 0 {
		p.args = append(p.args, "--entrypoint", ep[0])
		p.cmd = append(ep[1:], p.cmd...)
	}
	if s.User != "" {
		p.args = append(p.args, "--user", s.User)
	}
	if s.WorkingDir != "" {
		p.args = append(p.args, "--workdir", s.WorkingDir)
	}
	switch tmp := s.Tmpfs.(type) {
	case string:
		p.args = append(p.args, "--tmpfs", tmp)
	case []any:
		for _, m := range tmp {
			p.args = append(p.args, "--tmpfs", fmt.Sprint(m))
		}
	case nil:
	default:
		return errors.New("invalid service tmpfs")
	}
	return nil
}

func appleSteps(doc composeDoc, selected []string) ([]appleStep, error) {
	names, err := activeServiceNames(doc, selected)
	if err != nil {
		return nil, err
	}
	var out []appleStep
	seen := map[string]int{}
	var visit func(string) error
	visit = func(n string) error {
		switch seen[n] {
		case 1:
			return fmt.Errorf("dependency cycle at %q", n)
		case 2:
			return nil
		}
		seen[n] = 1
		s, ok := doc.Services[n]
		if !ok {
			return fmt.Errorf("unknown service %q", n)
		}
		p := appleStep{name: n, service: s, deps: map[string]string{}}
		switch v := s.DependsOn.(type) {
		case []any:
			for _, k := range v {
				p.deps[fmt.Sprint(k)] = "service_started"
			}
		case map[string]any:
			for k, val := range v {
				m, ok := val.(map[string]any)
				c, _ := m["condition"].(string)
				if !ok || len(m) != 1 || (c != "service_started" && c != "service_healthy" && c != "service_completed_successfully") {
					return fmt.Errorf("invalid dependency %q", k)
				}
				p.deps[k] = c
			}
		}
		for _, k := range slices.Sorted(maps.Keys(p.deps)) {
			if err := visit(k); err != nil {
				return err
			}
			if p.deps[k] == "service_healthy" && doc.Services[k].Healthcheck == nil {
				return fmt.Errorf("%s requires a health check on %s", n, k)
			}
		}
		if err := p.plan(); err != nil {
			return err
		}
		out = append(out, p)
		seen[n] = 2
		return nil
	}
	for _, n := range names {
		if err := visit(n); err != nil {
			return nil, fmt.Errorf("service %q: %w", n, err)
		}
	}
	// A migration is an attached command. Its actual process status gates
	// all dependants, including on runtimes without a wait subcommand.
	completed := map[string]bool{}
	for _, p := range out {
		for name, condition := range p.deps {
			if condition == "service_completed_successfully" {
				completed[name] = true
			}
		}
	}
	for i := range out {
		out[i].complete = completed[out[i].name]
		if out[i].complete && (out[i].service.Restart == "always" || out[i].service.Restart == "unless-stopped") {
			return nil, errors.New("completion dependency cannot restart unconditionally")
		}
	}
	return out, nil
}

func appleServiceConfig(steps []appleStep) ([]byte, error) {
	services := map[string]any{}
	for _, p := range steps {
		labels, err := appleValues(p.service.Labels)
		if err != nil {
			return nil, err
		}
		var expose []string
		if ports, ok := p.service.Expose.([]any); ok {
			for _, port := range ports {
				expose = append(expose, fmt.Sprint(port))
			}
		}
		deps := map[string]any{}
		for n, c := range p.deps {
			deps[n] = map[string]string{"condition": c}
		}
		services[p.name] = map[string]any{"restart": p.service.Restart, "depends_on": deps, "image": p.service.Image, "expose": expose, "labels": labels}
	}
	return json.Marshal(map[string]any{"services": services})
}
