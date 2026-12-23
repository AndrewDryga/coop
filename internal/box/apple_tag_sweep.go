package box

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
)

// appleTagKept is how long a launch's temporary image tag must have been seen before the sweep
// removes it. A launch drops its own tags as soon as its box is admitted, minutes at most, so one
// a day old belongs to a coop that was killed while it started a box.
const (
	appleTagKept         = 24 * time.Hour
	appleTagSeenVersion  = 1
	appleTagSeenMaxBytes = 1 << 20
)

// appleRunTag matches only the names pinAppleImage and prepareAppleGuest give their tags.
var appleRunTag = regexp.MustCompile(`^coop-apple-(run|init):[0-9a-f]{32}$`)

type appleTagsSeen struct {
	Version int                  `json:"version"`
	Seen    map[string]time.Time `json:"seen"`
}

// ReapAppleTags removes the temporary image tags killed launches left on Apple's container tool, and
// reports how many went. The tool does not say when a tag was made, so the sweep records when it
// first saw each. Removing a tag never removes an image another tag still names.
func ReapAppleTags(ctx context.Context, rt runtime.Runtime, now time.Time) (int, error) {
	if !rt.AppleReady() {
		return 0, nil
	}
	state, err := config.StateHome()
	if err != nil {
		return 0, err
	}
	tags, err := rt.LocalImageTags(ctx)
	if err != nil {
		return 0, err
	}
	file := filepath.Join(state, "coop", "apple-tags.json")
	before, had := readAppleTagsSeen(file)
	kept := appleTagsSeen{Version: appleTagSeenVersion, Seen: map[string]time.Time{}}
	removed := 0
	var errs []error
	for _, tag := range tags {
		if !appleRunTag.MatchString(tag) {
			continue
		}
		first, ok := before.Seen[tag]
		if !ok || first.After(now) {
			first = now.UTC()
		}
		if now.Sub(first) >= appleTagKept {
			err := rt.RemoveImage(ctx, tag)
			if err == nil {
				removed++
				continue
			}
			errs = append(errs, err)
		}
		kept.Seen[tag] = first
	}
	if len(kept.Seen) == 0 {
		if had {
			errs = append(errs, os.Remove(file))
		}
		return removed, errors.Join(errs...)
	}
	body, err := json.Marshal(kept)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(file), 0o700)
	}
	if err == nil {
		err = config.WriteFileAtomicMode(file, append(body, '\n'), 0o600)
	}
	return removed, errors.Join(append(errs, err)...)
}

// readAppleTagsSeen reads the sweep's record. One it cannot read counts as empty, which only makes
// the tags wait another day, and is written over or removed.
func readAppleTagsSeen(file string) (appleTagsSeen, bool) {
	info, err := os.Lstat(file)
	if err != nil {
		return appleTagsSeen{}, false
	}
	var record appleTagsSeen
	if !info.Mode().IsRegular() || info.Size() > appleTagSeenMaxBytes {
		return appleTagsSeen{}, true
	}
	data, err := os.ReadFile(file)
	if err != nil || json.Unmarshal(data, &record) != nil || record.Version != appleTagSeenVersion {
		return appleTagsSeen{}, true
	}
	return record, true
}
