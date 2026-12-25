package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"
)

// The wire includes labels and driver status that exposure does not consume.
// The selected definition retains the CLI projection's smaller limit.
const maxDockerVolumeObservation = 1 << 20

// The caller fences the complete inventory with Verify before and after it.
// Only a completed 404 response establishes absence; errors expose no body.
func (d *Docker) inspectVolumeDefinition(ctx context.Context, name string) (volumeDefinition, bool, error) {
	var value volumeDefinition
	present, err := d.readVolume(ctx, name, &value)
	if err != nil || !present {
		return volumeDefinition{}, false, err
	}
	if value.Name != name || len(value.Options) > 32 {
		return volumeDefinition{}, false, errors.New("selected runtime volume definition is invalid or unavailable")
	}
	return value, true, nil
}

// Both volume consumers select just the fields they validate. Do not shell
// out to docker inspect and then docker ls for each fresh gateway volume.
func (d *Docker) readVolume(ctx context.Context, name string, value any) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	response, err := d.daemonGet(ctx, "/volumes/"+url.PathEscape(name))
	if err != nil {
		return false, errors.Join(errors.New("Docker volume observation unavailable"), ctx.Err())
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, maxDockerVolumeObservation+1))
	if err != nil {
		return false, errors.Join(errors.New("Docker volume observation incomplete"), ctx.Err())
	}
	if len(data) > maxDockerVolumeObservation {
		return false, errors.New("Docker observation exceeded its bound; outcome unknown")
	}
	if response.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if response.StatusCode != http.StatusOK {
		return false, errors.New("Docker volume observation unavailable")
	}
	if json.Unmarshal(data, value) != nil {
		return false, errors.New("selected runtime volume definition is invalid or unavailable")
	}
	projection, err := json.Marshal(value)
	if err != nil || len(projection) > 64<<10 {
		return false, errors.New("Docker observation exceeded its bound; outcome unknown")
	}
	return true, nil
}

// VerifyServiceSource refuses a volume left over from a different
// checkout and reports whether it has the original bind spelling.
func (d *Docker) VerifyServiceSource(ctx context.Context, name, path string) (bool, error) {
	if err := d.Verify(ctx); err != nil {
		return false, err
	}
	v, ok, err := d.inspectVolumeDefinition(ctx, name)
	if err != nil {
		return false, err
	}
	if ok && (v.Driver != "local" || v.Scope != "local" || len(v.Options) != 3 || v.Options["type"] != "none" || (v.Options["o"] != "bind" && v.Options["o"] != "bind,rw") || v.Options["device"] != path) {
		return false, errors.New("the service workspace volume points to another location")
	}
	return ok && v.Options["o"] == "bind", d.Verify(ctx)
}

func (d *Docker) ServiceSourceInUse(ctx context.Context, project, volume string) (bool, error) {
	if !dockerToken(project, 256) || !dockerToken(volume, 256) {
		return false, errors.New("invalid service workspace name")
	}
	ids, err := d.boundContainerIDs(ctx, "label=com.docker.compose.project="+project, "volume="+volume)
	return len(ids) != 0, err
}
