package box

import (
	"errors"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/runtime"
)

// An editor's readiness check asks every two seconds whether Docker runs filesystem protection, and
// a daemon that does not answer keeps each question waiting ten. So a missing answer is remembered,
// but only briefly, and as "no protection": the start then waits for the boxes, the safe side.
func TestDockerProtectionRemembersAMissingAnswerBriefly(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	asked, answers := 0, []error{errors.New("docker is starting"), nil}
	cache := &dockerProtections{
		now: func() time.Time { return now },
		ask: func(runtime.Runtime) (bool, error) {
			err := answers[asked]
			asked++
			return err == nil, err
		},
	}
	rt := runtime.Runtime{Name: "docker"}

	if cache.runs(rt) || asked != 1 {
		t.Fatalf("a daemon that did not answer: protection %v after %d questions; want none after one", cache.runs(rt), asked)
	}
	now = now.Add(dockerProtectionRetry - time.Second)
	if cache.runs(rt) || asked != 1 {
		t.Fatalf("inside the retry time the daemon was asked again (%d questions) or counted as protected", asked)
	}
	now = now.Add(time.Second)
	if !cache.runs(rt) || asked != 2 {
		t.Fatalf("after the retry time: protection %v after %d questions; want the daemon asked again and its answer taken", cache.runs(rt), asked)
	}
	now = now.Add(24 * time.Hour)
	if !cache.runs(rt) || asked != 2 {
		t.Fatalf("an answer the daemon gave was asked for again (%d questions)", asked)
	}
}

// An answer the daemon gave is kept, whichever it is, and each daemon has its own.
func TestDockerProtectionKeepsEachDaemonsAnswer(t *testing.T) {
	asked := map[string]int{}
	cache := &dockerProtections{
		now: time.Now,
		ask: func(rt runtime.Runtime) (bool, error) {
			asked[rt.Name]++
			return rt.Name == "docker", nil
		},
	}
	for range 3 {
		if !cache.runs(runtime.Runtime{Name: "docker"}) || cache.runs(runtime.Runtime{Name: "podman"}) {
			t.Fatal("a daemon got another daemon's answer")
		}
	}
	if asked["docker"] != 1 || asked["podman"] != 1 {
		t.Fatalf("questions per daemon = %v, want one each", asked)
	}
}
