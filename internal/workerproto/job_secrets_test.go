package workerproto

import (
	"encoding/json"
	"strings"
	"testing"
)

// A job's secrets are controller authority: the digest binds them, a job without them keeps its
// digest, and a shape no worker could use is refused before it reaches one.
func TestJobSecretsAreBoundByTheDigest(t *testing.T) {
	base := validJobSpec()
	baseDigest, err := base.Digest()
	if err != nil {
		t.Fatal(err)
	}
	job := validJobSpec()
	job.Egress.Mode = "open"
	job.Egress.Rules = []JobRule{}
	job.Secrets = map[string][]string{"GH_TOKEN": {"GET https://api.github.com/user"}}
	if err := job.Validate(); err != nil {
		t.Fatal(err)
	}
	withSecrets, err := job.Digest()
	if err != nil || withSecrets == baseDigest {
		t.Fatalf("secrets left the digest unchanged: %s, %v", withSecrets, err)
	}
	job.Secrets["GH_TOKEN"] = []string{"ANY https://api.github.com/**"}
	if widened, _ := job.Digest(); widened == withSecrets {
		t.Fatal("a widened line kept the digest")
	}
	document, _ := json.Marshal(base)
	if strings.Contains(string(document), `"secrets"`) {
		t.Fatal("a job without secrets must not name the field")
	}
	for name, change := range map[string]func(*JobSpec){
		"offline":        func(j *JobSpec) { j.Egress.Mode = "none" },
		"reserved name":  func(j *JobSpec) { j.Secrets = map[string][]string{"COOP_X": {"GET https://a.example.com/"}} },
		"bad name":       func(j *JobSpec) { j.Secrets = map[string][]string{"gh-token": {"GET https://a.example.com/"}} },
		"no lines":       func(j *JobSpec) { j.Secrets = map[string][]string{"GH_TOKEN": {}} },
		"line break":     func(j *JobSpec) { j.Secrets = map[string][]string{"GH_TOKEN": {"GET https://a.example.com/\nX"}} },
		"too many names": func(j *JobSpec) { j.Secrets = manySecrets(17) },
	} {
		job := validJobSpec()
		job.Egress.Mode, job.Egress.Rules = "open", []JobRule{}
		job.Secrets = map[string][]string{"GH_TOKEN": {"GET https://api.github.com/user"}}
		change(&job)
		if err := job.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func manySecrets(n int) map[string][]string {
	out := map[string][]string{}
	for i := range n {
		out["S"+strings.Repeat("X", i+1)] = []string{"GET https://a.example.com/"}
	}
	return out
}
