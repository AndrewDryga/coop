package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// Apple uses the network name as the object ID. A created or stopped
// container still owns its configured attachment.
func (r Runtime) appleNetworks(ctx context.Context, filters, names []string) ([]Network, error) {
	labels := map[string]string{}
	var id string
	for _, filter := range filters {
		key, value, ok := strings.Cut(filter, "=")
		if !ok || value == "" {
			return nil, errors.New("invalid Apple network filter")
		}
		switch key {
		case "label":
			k, v, _ := strings.Cut(value, "=")
			labels[k] = v
		case "id":
			id = value
		default:
			return nil, errors.New("unknown Apple network filter")
		}
	}
	rows, err := r.AppleResources(ctx, "network", true, labels)
	var out []Network
	for _, row := range rows {
		if id == "" || row.ID == id {
			out = append(out, Network{ID: row.ID, Name: row.ID, Labels: appleLabels(Container{Labels: row.Configuration.Labels}, names)})
		}
	}
	return out, err
}

func (r Runtime) appleNetworkUsers(ctx context.Context, n Network) ([]string, error) {
	rows, err := r.AppleResources(ctx, "container", true, nil)
	var ids []string
	for _, row := range rows {
		for _, net := range row.Configuration.Networks {
			if net.Network == n.Name || net.Network == n.ID {
				ids = append(ids, row.ID)
				break
			}
		}
	}
	return ids, err
}

func (r Runtime) appleImages(ctx context.Context, key string) ([]LabeledImage, error) {
	var items []struct {
		ID            string
		Configuration struct{ Name string }
		Variants      []struct {
			Platform struct{ OS, Architecture string }
			Config   struct {
				Config struct{ Labels map[string]string }
			}
		}
	}
	body, err := contextCommand(ctx, r.Name, "image", "list", "--format", "json").Output()
	if err != nil {
		return nil, fmt.Errorf("list Apple Container images: %w", clientError(ctx, err))
	}
	if len(body) > 64<<20 || json.Unmarshal(body, &items) != nil || items == nil {
		return nil, errors.New("invalid Apple Container image list")
	}
	var out []LabeledImage
	indexes := map[string]int{}
	for _, item := range items {
		tag := strings.TrimPrefix(item.Configuration.Name, "docker.io/library/")
		if _, err := hex.DecodeString(item.ID); err != nil || len(item.ID) != 64 || tag == "" || strings.HasPrefix(tag, "-") {
			return nil, errors.New("invalid Apple Container image identity")
		}
		var value string
		for _, v := range item.Variants {
			if v.Platform.OS == "linux" && v.Platform.Architecture == "arm64" {
				value = v.Config.Config.Labels[key]
			}
		}
		if key != "" && value == "" {
			continue
		}
		i, ok := indexes[item.ID]
		if !ok {
			i = len(out)
			indexes[item.ID] = i
			out = append(out, LabeledImage{ID: "sha256:" + item.ID, Value: value})
		}
		out[i].Tags = append(out[i].Tags, tag)
	}
	return out, nil
}

func (r Runtime) appleTags(ctx context.Context, repo string) ([]string, error) {
	images, err := r.appleImages(ctx, "")
	var tags []string
	for _, image := range images {
		for _, tag := range image.Tags {
			if repo == "" || strings.HasPrefix(tag, repo+":") {
				tags = append(tags, tag)
			}
		}
	}
	return tags, err
}

func (rt Runtime) AppleIdentity(ctx context.Context) (string, string, error) {
	var buf bytes.Buffer
	var status struct {
		Paths  struct{ AppRoot, InstallRoot string }
		Server struct{ Version, Commit string }
	}
	code, err := rt.RunInterruptible(ctx, nil, &buf, nil, "system", "status", "--format", "json")
	root := ""
	if code == 0 && err == nil && json.Unmarshal(buf.Bytes(), &status) == nil {
		root = filepath.Clean(status.Paths.AppRoot)
	}
	if !filepath.IsAbs(root) || root == "/" || !filepath.IsAbs(status.Paths.InstallRoot) || status.Server.Commit == "" || status.Server.Version == "" {
		return "", "", errors.New("cannot identify the running Apple Container system")
	}
	body, _ := json.Marshal(status)
	return fmt.Sprintf("%x", sha256.Sum256(body)), root, nil
}

// errAppleChanged says another Apple Container installation answers than the one an operation froze.
var errAppleChanged = errors.New("the Apple Container installation changed")

func (r Runtime) checkAppleBinding(ctx context.Context) error {
	if r.composeDaemon == "" {
		return nil
	}
	id, _, err := r.AppleIdentity(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if id != r.composeDaemon {
		return errAppleChanged
	}
	return nil
}
