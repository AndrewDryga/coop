package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"strconv"
	"time"
)

// Apple names are reusable. Only a unique instance of the frozen project
// can authorize a log read or a connection to a service.
func (r Runtime) appleInstance(ctx context.Context, labels map[string]string, id string) (AppleResource, error) {
	if !dockerHexID(id) || len(labels) == 0 || r.composeDaemon == "" {
		return AppleResource{}, errors.New("missing Apple service identity")
	}
	rows, err := r.AppleResources(ctx, "container", true, labels)
	if err != nil || len(rows) != 1 || rows[0].Configuration.Labels[AppleInstance] != id {
		return AppleResource{}, errors.New("apple service instance changed")
	}
	return rows[0], nil
}

func (r Runtime) DialAppleService(ctx context.Context, labels map[string]string, id string, port int) (net.Conn, error) {
	address := func() (string, error) {
		row, err := r.appleInstance(ctx, labels, id)
		if err != nil {
			return "", err
		}
		network := labels["com.docker.compose.project"] + "_default"
		ip, err := row.Address(network)
		if err != nil || !ip.Is4() || !ip.IsPrivate() {
			return "", errors.New("no private Apple service address")
		}
		return net.JoinHostPort(ip.String(), strconv.Itoa(port)), nil
	}
	peer, err := address()
	if err != nil {
		return nil, err
	}
	c, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp4", peer)
	if err != nil {
		return nil, err
	}
	if again, err := address(); err != nil || again != peer {
		_ = c.Close()
		return nil, errors.New("service changed while connecting")
	}
	return c, nil
}

// The Apple CLI provides a combined stream without timestamps. Verify
// the retained prefix before paging and leave missing timestamps empty.
func (r Runtime) appleServiceLogs(ctx context.Context, labels map[string]string, id, token string) (ServiceLogPage, error) {
	var empty ServiceLogPage
	row, err := r.appleInstance(ctx, labels, id)
	if err != nil {
		return empty, err
	}
	type cursor struct {
		ID     string
		Count  int
		Digest [32]byte
	}
	prior := cursor{ID: id}
	if token != "" {
		if len(token) > 512 {
			return empty, errors.New("invalid Apple log cursor")
		}
		raw, err := base64.RawURLEncoding.DecodeString(token)
		if err != nil || json.Unmarshal(raw, &prior) != nil || prior.ID != id || prior.Count < 1 {
			return empty, errors.New("invalid Apple log cursor")
		}
	}
	data, err := dockerCommandOutput(ctx, r.Name, nil, 12*time.Second, 4<<20, false, "logs", row.ID)
	if err != nil {
		return empty, errors.New("cannot read Apple Container logs")
	}
	if _, err = r.appleInstance(ctx, labels, id); err != nil {
		return empty, err
	}
	var page ServiceLogPage
	next := cursor{ID: id}
	size := 0
	for len(data) > 0 && len(page.Records) < 128 && size < 48<<10 {
		line, rest, complete := bytes.Cut(data, []byte("\n"))
		if !complete {
			break
		}
		if len(line) > 1<<20 {
			return empty, errors.New("service log record too large")
		}
		data = rest
		next.Count++
		next.Digest = sha256.Sum256(append(next.Digest[:], line...))
		if next.Count <= prior.Count {
			if prior.Count == next.Count && prior.Digest != next.Digest {
				return empty, errors.New("previous service logs changed")
			}
			continue
		}
		page.Records = append(page.Records, ServiceLogRecord{Stream: "combined", Text: string(line) + "\n"})
		size += len(line) + 1
	}
	if next.Count < prior.Count {
		return empty, errors.New("previous service logs no longer retained")
	}
	page.AtEnd = len(data) == 0
	if next.Count != 0 {
		raw, err := json.Marshal(next)
		if err != nil {
			return empty, err
		}
		page.Cursor = base64.RawURLEncoding.EncodeToString(raw)
	}
	return page, nil
}

// AppleServiceFailure reads a bounded tail before the failed launch is
// reaped. Apple lists stopped VMs without an exit status. Only the caller
// which waited for an attached process can supply that status.
func (r Runtime) AppleServiceFailure(ctx context.Context, project, name, launch string, tail int) ([]FailedService, error) {
	if !r.AppleReady() || r.composeDaemon == "" || name == "" || project == "" || launch == "" || tail < 1 || tail > 200 {
		return nil, errors.New("missing service failure identity")
	}
	labels := map[string]string{"com.docker.compose.project": project, "com.docker.compose.service": name, "coop.apple.launch": launch}
	rows, err := r.AppleResources(ctx, "container", true, labels)
	if err != nil || len(rows) != 1 {
		return nil, err
	}
	row := rows[0]
	instance := row.Configuration.Labels[AppleInstance]
	if !dockerHexID(instance) {
		return nil, errors.New("invalid service instance")
	}
	data, _ := dockerCommandOutput(ctx, r.Name, nil, 10*time.Second, 64<<10, true, "logs", "-n", strconv.Itoa(tail), row.ID)
	if _, err := r.appleInstance(ctx, labels, instance); err != nil {
		return nil, err
	}
	return []FailedService{{Service: name, ExitCode: -1, Output: data}}, nil
}
