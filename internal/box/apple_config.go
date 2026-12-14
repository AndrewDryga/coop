package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"

	"go.yaml.in/yaml/v3"
)

// Resolve only Coop's private, validated snapshots. Compose merges mounts
// by target. In particular a later secret cover replaces an earlier source.
func appleResolvedConfig(ctx context.Context, args []string) ([]byte, error) {
	var doc map[string]any
	for i, arg := range args {
		if arg != "-f" || i+1 == len(args) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data, err := os.ReadFile(args[i+1])
		if err != nil {
			return nil, err
		}
		if len(data) > maxResolvedServiceConfigBytes {
			return nil, errors.New("service snapshot is too large")
		}
		var layer map[string]any
		if err = yaml.Unmarshal(data, &layer); err != nil {
			return nil, err
		}
		if doc == nil {
			doc = layer
			continue
		}
		base, _ := doc["services"].(map[string]any)
		services, _ := layer["services"].(map[string]any)
		for name, entry := range services {
			svc, ok := base[name].(map[string]any)
			if !ok {
				return nil, fmt.Errorf("unknown service %q in override", name)
			}
			fields, _ := entry.(map[string]any)
			for key, v := range fields {
				if key != "volumes" {
					svc[key] = v
					continue
				}
				volumes, _ := svc[key].([]any)
				overrides, _ := v.([]any)
				if len(overrides) == 0 {
					return nil, errors.New("empty service mount override")
				}
				for _, m := range overrides {
					_, target := bindSourceTarget(m)
					if target == "" {
						return nil, errors.New("missing service mount target")
					}
					volumes = slices.DeleteFunc(volumes, func(old any) bool { _, t := bindSourceTarget(old); return t == target })
					volumes = append(volumes, m)
				}
				svc[key] = volumes
			}
		}
	}
	entries, ok := doc["services"].(map[string]any)
	if !ok {
		return nil, errors.New("missing service snapshot")
	}
	for _, entry := range entries {
		svc, ok := entry.(map[string]any)
		if !ok {
			return nil, errors.New("invalid service snapshot")
		}
		if deps, ok := svc["depends_on"].([]any); ok {
			normalized := map[string]any{}
			for _, dep := range deps {
				normalized[fmt.Sprint(dep)] = map[string]string{"condition": "service_started"}
			}
			svc["depends_on"] = normalized
		}
		for _, key := range []string{"labels", "environment"} {
			if v, ok := svc[key]; ok {
				normalized, err := appleAssignments(v)
				if err != nil {
					return nil, err
				}
				svc[key] = normalized
			}
		}
		if ports, ok := svc["expose"].([]any); ok {
			for i, v := range ports {
				ports[i] = fmt.Sprint(v)
			}
		}
	}
	data, err := json.Marshal(doc)
	if len(data) > maxResolvedServiceConfigBytes {
		return nil, errors.New("resolved service configuration exceeds 4 MiB")
	}
	return data, err
}
