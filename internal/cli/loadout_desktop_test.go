package cli

import (
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/sshagent"
)

// The dashboard counts sign-ins and refusals by project, server and hour, from the last seven days.
func TestSSHLoadoutCountsByServerAndHour(t *testing.T) {
	now := time.Date(2026, 12, 23, 15, 30, 0, 0, time.UTC)
	line := func(ago time.Duration, change func(*sshagent.LogLine)) sshagent.LogLine {
		l := sshagent.LogLine{At: now.Add(-ago).Format(time.RFC3339), Kind: sshagent.KindSign, Allowed: true, Host: "web.example", Port: 22, User: "deploy"}
		if change != nil {
			change(&l)
		}
		return l
	}
	root := func(l *sshagent.LogLine) {
		l.Allowed, l.User, l.Reason = false, "root", sshagent.ReasonUserNotApproved
	}
	list := func(l *sshagent.LogLine) { *l = sshagent.LogLine{At: l.At, Kind: sshagent.KindList, Allowed: true} }
	uses, refused := sshLoadout([]sshagent.RunLogFile{
		{Project: "/src/web", Lines: []sshagent.LogLine{line(time.Minute, nil), line(2*time.Minute, nil), line(3*time.Hour, nil), line(time.Minute, list),
			line(10*time.Minute, root), line(5*time.Minute, root), line(8*24*time.Hour, nil), {At: "never", Kind: sshagent.KindSign, Allowed: true}}},
		{Project: "/src/api", Lines: []sshagent.LogLine{line(time.Hour, nil)}},
	}, now)
	if len(uses) != 2 || uses[0].Project != "/src/api" || uses[0].Uses != 1 {
		t.Fatalf("uses = %+v", uses)
	}
	web := uses[1]
	if web.Server != "web.example:22" || web.Uses != 3 || web.Refused != 2 || !web.LastUse.Equal(now.Add(-time.Minute)) || len(web.Hours) != 2 ||
		web.Hours[0].Uses != 1 || web.Hours[1].Uses != 2 || web.Hours[1].Refused != 2 {
		t.Fatalf("web = %+v", web)
	}
	if len(refused) != 1 || refused[0].Count != 2 || refused[0].What != "web.example:22 · sign-in as root" || refused[0].Reason == "" || !refused[0].Last.Equal(now.Add(-5*time.Minute)) {
		t.Fatalf("refused = %+v", refused)
	}
}

// A full log is short before its run ends, and one whose last decision is older than the counts is not
// this week's.
func TestSSHLogShort(t *testing.T) {
	now := time.Date(2026, 12, 23, 15, 30, 0, 0, time.UTC)
	log := func(lines int, ago time.Duration, lost int) sshagent.RunLogFile {
		out := sshagent.RunLogFile{Lost: lost}
		for range lines {
			out.Lines = append(out.Lines, sshagent.LogLine{At: now.Add(-ago).Format(time.RFC3339)})
		}
		return out
	}
	for name, test := range map[string]struct {
		log  sshagent.RunLogFile
		want bool
	}{
		"complete":         {log(3, time.Hour, 0), false},
		"full, running":    {log(sshagent.MaxRunLogLines, time.Hour, 0), true},
		"dropped some":     {log(3, time.Hour, 1), true},
		"dropped all":      {log(0, 0, 1), true},
		"dropped long ago": {log(3, 30*24*time.Hour, 1), false},
	} {
		if got := sshLogShort(test.log, loadoutOldest(now)); got != test.want {
			t.Errorf("%s: short = %v", name, got)
		}
	}
}
