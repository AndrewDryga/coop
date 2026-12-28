package workerconnector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/AndrewDryga/coop/internal/workerproto"
)

// capacityReadLimit bounds the one local read every poll waits for. The daemon answers from memory, so
// only a stuck one takes this long, and a poll also renews leases and delivers results.
const capacityReadLimit = 2 * time.Second

// Capacity forwards the daemon's admission accounting, never an optimistic connector default. A failed
// read leaves polling and cleanup available but offers no work, and report hears why: once, again at a
// growing interval while it lasts, and when it recovers. Only the poll loop calls it.
func (r *LiveReports) Capacity(ctx context.Context, now time.Time, report func(error)) workerproto.Capacity {
	capacity, err := readCapacity(ctx, r.api)
	r.capacity.report, r.capacity.what = report, "capacity read"
	switch {
	case ctx.Err() != nil: // the worker is stopping
	case err != nil:
		r.capacity.failed(now, fmt.Errorf("this worker takes no new work: could not read its free capacity: %w", err))
	default:
		r.capacity.cleared()
	}
	return capacity
}

func readCapacity(ctx context.Context, api API) (workerproto.Capacity, error) {
	unavailable := workerproto.Capacity{State: "busy"}
	if api == nil {
		return unavailable, errors.New("the local session service is unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, capacityReadLimit)
	defer cancel()
	raw, err := api.Do(ctx, Request{Method: "GET", Path: "/v1/capacity"})
	if err != nil {
		return unavailable, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var capacity workerproto.Capacity
	if decoder.Decode(&capacity) != nil || decoder.Decode(&struct{}{}) != io.EOF || capacity.Validate() != nil {
		return unavailable, errors.New("the local session service's capacity report is malformed")
	}
	return capacity, nil
}
