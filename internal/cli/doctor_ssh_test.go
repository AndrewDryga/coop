package cli

import (
	"slices"
	"testing"
)

// What the SSH probe box prints is read back as the box's client, the keys ssh-add listed and
// whether ssh-add -D got through.
func TestReadDoctorSSHProbe(t *testing.T) {
	out := "RESULT SSHV OpenSSH_9.2p1 Debian-2+deb12u3, OpenSSL 3.0.15 3 Sep 2024\n" +
		"KEY 256 SHA256:allowed coop doctor (ED25519)\n" +
		"RESULT PASS ssh.remove_all\n"
	run := readDoctorSSHProbe(out)
	if !run.answered || !run.socket || !run.checked || run.removed || !slices.Equal(run.listed, []string{"SHA256:allowed"}) ||
		run.version != "OpenSSH_9.2p1 Debian-2+deb12u3, OpenSSL 3.0.15 3 Sep 2024" {
		t.Fatalf("a passing probe = %+v", run)
	}
	if run := readDoctorSSHProbe("RESULT SSHV x\nRESULT FAIL ssh.remove_all\n"); !run.checked || !run.removed {
		t.Fatalf("ssh-add -D got through = %+v", run)
	}
	if run := readDoctorSSHProbe("RESULT SSHV x\nRESULT FAIL ssh.socket\n"); run.socket || run.checked {
		t.Fatalf("no socket = %+v", run)
	}
	if run := readDoctorSSHProbe(""); run.answered {
		t.Fatalf("no output = %+v", run)
	}
}

// Every way the SSH probe can go accounts for its three checks: passed, failed, or counted as not
// completed, and never fewer.
func TestDoctorSSHRunAccountsForEveryCheck(t *testing.T) {
	for name, c := range map[string]struct {
		run  doctorSSHRun
		want doctorTally
	}{
		"held":          {passingSSHRun(), doctorTally{passed: 3}},
		"no output":     {doctorSSHRun{failure: "The SSH probe produced no output."}, doctorTally{probeFailed: 1, uncompleted: 3}},
		"old client":    {func() doctorSSHRun { r := passingSSHRun(); r.version = "OpenSSH_8.8p1"; return r }(), doctorTally{passed: 2, failed: 1}},
		"8.9 is enough": {func() doctorSSHRun { r := passingSSHRun(); r.version = "OpenSSH_8.9p1"; return r }(), doctorTally{passed: 3}},
		"10.0 is newer": {func() doctorSSHRun { r := passingSSHRun(); r.version = "OpenSSH_10.0p2 Debian-7+deb13u4"; return r }(), doctorTally{passed: 3}},
		"no client":     {doctorSSHRun{version: "sh: ssh: not found", answered: true}, doctorTally{failed: 1, uncompleted: 2}},
		"no socket":     {func() doctorSSHRun { r := passingSSHRun(); r.socket = false; return r }(), doctorTally{passed: 1, probeFailed: 1, uncompleted: 2}},
		"no ssh-add":    {func() doctorSSHRun { r := passingSSHRun(); r.checked = false; return r }(), doctorTally{passed: 1, probeFailed: 1, uncompleted: 2}},
		"hidden key shown": {func() doctorSSHRun {
			r := passingSSHRun()
			r.listed = append(r.listed, r.hidden)
			return r
		}(), doctorTally{passed: 2, failed: 1}},
		"allowed key missing": {func() doctorSSHRun { r := passingSSHRun(); r.listed = nil; return r }(), doctorTally{passed: 2, failed: 1}},
		"agent emptied":       {func() doctorSSHRun { r := passingSSHRun(); r.kept = false; return r }(), doctorTally{passed: 2, failed: 1}},
		"refusal unrecorded":  {func() doctorSSHRun { r := passingSSHRun(); r.refused = false; return r }(), doctorTally{passed: 2, failed: 1}},
	} {
		report := &doctorReport{}
		run := c.run
		doctorCheckSSH(report.section(sectionSSH), true, true, "docker", func() doctorSSHRun { return run })
		if got := report.tally(); got != c.want {
			t.Errorf("%s: tally = %+v, want %+v", name, got, c.want)
		}
	}
	for name, check := range map[string]func(*doctorSection){
		"apple":    func(s *doctorSection) { doctorCheckSSH(s, false, true, "container", nil) },
		"stand-in": func(s *doctorSection) { doctorCheckSSH(s, true, false, "docker", nil) },
	} {
		report := &doctorReport{}
		check(report.section(sectionSSH))
		if got := report.tally(); got != (doctorTally{notChecked: doctorSSHChecks}) {
			t.Errorf("%s: tally = %+v; the probe must not run", name, got)
		}
	}
}
