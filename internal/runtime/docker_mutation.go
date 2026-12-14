package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ErrDockerOutcomeUnknown is a container mutation Docker may or may not have applied: the request
// was sent and no reply settled it.
var ErrDockerOutcomeUnknown = errors.New("Docker container mutation outcome unknown")

// dockerMutationUnknown keeps each unsettled mutation's own text. rejected is a complete reply that
// was an error; portTaken is that reply naming a published host port something else holds. Neither
// proves the container's state: the caller observes it.
type dockerMutationUnknown struct {
	text                string
	rejected, portTaken bool
}

func (e *dockerMutationUnknown) Error() string        { return e.text }
func (e *dockerMutationUnknown) Is(target error) bool { return target == ErrDockerOutcomeUnknown }

// dockerPortTaken reads one fact from a start's error reply and nothing else: Docker's text can hold
// a path, a name or a secret, so it never leaves this function.
func dockerPortTaken(status int, data []byte) bool {
	var reply struct {
		Message string `json:"message"`
	}
	if status != http.StatusInternalServerError || json.Unmarshal(data, &reply) != nil {
		return false
	}
	return strings.Contains(reply.Message, "port is already allocated") || strings.Contains(reply.Message, "address already in use")
}

// Only fixed, empty-body container operations use this path. Custody/start
// checks stay in the caller, and a response never substitutes for its postcondition.
func (d *Docker) containerMutation(ctx context.Context, method, id, suffix string) error {
	stop := false
	if grace, err := strconv.Atoi(strings.TrimPrefix(suffix, "/stop?t=")); err == nil {
		stop = grace >= 0 && grace <= 10 && suffix == "/stop?t="+strconv.Itoa(grace)
	}
	if !dockerHexID(id) || !(method == http.MethodPost && (suffix == "/start" || stop) || method == http.MethodDelete && suffix == "?force=true") {
		return errors.New("invalid Docker container mutation")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := d.Verify(ctx); err != nil {
		return err
	}
	response, err := d.daemonRequest(ctx, method, "/containers/"+id+suffix)
	if err != nil {
		return errors.Join(&dockerMutationUnknown{text: "Docker container mutation outcome unknown"}, ctx.Err())
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 1025))
	if err != nil || len(data) > 1024 {
		return errors.Join(&dockerMutationUnknown{text: "Docker container mutation response incomplete; outcome unknown"}, ctx.Err())
	}
	if err := d.Verify(ctx); err != nil {
		return err
	}
	if response.StatusCode != http.StatusNoContent {
		return &dockerMutationUnknown{text: "Docker container mutation failed; outcome unknown", rejected: response.StatusCode >= 400,
			portTaken: suffix == "/start" && dockerPortTaken(response.StatusCode, data)}
	}
	return nil
}
