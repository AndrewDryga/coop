package box

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	hostruntime "runtime"
	"strings"
	"testing"

	agents "github.com/AndrewDryga/coop/internal/agent"
	"github.com/AndrewDryga/coop/internal/config"
	"github.com/AndrewDryga/coop/internal/runtime"
)

func TestNetworkConstructionRequiresHostCapabilitiesBeforeBuilding(t *testing.T) {
	for _, input := range []struct {
		ctx    context.Context
		docker *runtime.Docker
	}{
		{},
		{ctx: context.Background()},
		{docker: &runtime.Docker{}},
	} {
		if got, err := BuildNetworkCandidate(input.ctx, input.docker, nil, nil); err == nil || got.ClientImage != "" {
			t.Fatal("missing host capability reached construction", err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := BuildNetworkCandidate(ctx, &runtime.Docker{}, nil, nil); !errors.Is(err, context.Canceled) || got.ClientImage != "" {
		t.Fatal("canceled operation reached construction", err)
	}
}

func TestNetworkRuntimeBindingPreservesAllObservedFields(t *testing.T) {
	for arch, want := range map[string]string{"aarch64": "arm64", "arm64": "arm64", "x86_64": "amd64", "amd64": "amd64", "other": "other"} {
		info := runtime.DockerInfo{ID: "daemon", OSType: "linux", Architecture: arch, ServerVersion: "29.4.0", KernelVersion: "7.0.14", SecurityOptions: []string{"name=cgroupns"}}
		got := networkRuntimeBinding(info, "unix:///fixture.sock")
		if got.HostFamily != hostruntime.GOOS || got.Endpoint != "unix:///fixture.sock" || got.DaemonID != info.ID || got.OS != info.OSType || got.Architecture != want || got.ServerVersion != info.ServerVersion || got.KernelVersion != info.KernelVersion || !reflect.DeepEqual(got.SecurityOptions, info.SecurityOptions) {
			t.Fatal("runtime binding lost observation", arch, got)
		}
		info.SecurityOptions[0] = "changed"
		if got.SecurityOptions[0] != "name=cgroupns" {
			t.Fatal("runtime binding shares mutable observation")
		}
	}
}

func TestLockedImageBuildContextIsPinnedDeterministicAndEmbeddedOnly(t *testing.T) {
	p := agents.ClientPlatform{OS: "linux", Architecture: "arm64", Libc: "glibc"}
	spec, data, closure, err := lockedImageDefinition(p)
	if err != nil {
		t.Fatal(err)
	}
	again, againData, _, err := lockedImageDefinition(p)
	if err != nil || !reflect.DeepEqual(spec, again) || !bytes.Equal(data, againData) {
		t.Fatal("nondeterministic definition", err)
	}
	id := boxAgentIdentity()
	if spec.Args["NODE_IMAGE"] != pinnedNodeImage ||
		spec.Args["COOP_BOX_UID"] != fmt.Sprint(id.uid) || spec.Args["COOP_BOX_GID"] != fmt.Sprint(id.gid) ||
		len(spec.Args) != 3 || spec.Labels["coop.clients.closure"] != closure.Digest {
		t.Fatal("mutable base or lost identity", spec)
	}
	files := make(map[string][]byte)
	r := tar.NewReader(bytes.NewReader(data))
	for {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag != tar.TypeReg || h.Mode != 0644 || h.Uid != 0 || h.Gid != 0 {
			t.Fatal("unexpected context entry", h)
		}
		files[h.Name], err = io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(files) != len(closure.Files) || len(files["global.npmrc"]) != 0 || !bytes.Equal(files["package-lock.json"], closure.Files["package-lock.json"]) {
		t.Fatal("context omitted or added inputs")
	}
	df := string(files["Dockerfile"])
	for _, want := range []string{"npm ci --prefix /opt/coop/clients --ignore-scripts --include=optional --omit=dev", "--userconfig=/dev/null --globalconfig=/opt/coop/clients/global.npmrc", "/node_modules/playwright/cli.js install-deps chromium", "curl --fail --silent --show-error --proto '=https'", "sha256sum -c -", "grok-1.0.116-linux-aarch64.gz", "chmod -R a-w /opt/coop/clients", "USER node", "COOP_SUPERVISE_DESCENDANTS", "/usr/local/libexec/coop-supervise",
		"COPY launchers/ /opt/coop/bin/", "COPY system/ /", "ENV DISABLE_UPDATES=1 GROK_DISABLE_AUTOUPDATER=1",
		`PATH="/opt/coop/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"`} {
		if !strings.Contains(df, want) {
			t.Fatal("missing locked-image requirement", want)
		}
	}
	for _, bad := range []string{"AGENT_PACKAGES", "npm install -g", "npx -y", "asdf plugin add", "asdf install >", "if ! node --version", "COOP_NO_ASDF", "%!"} {
		if strings.Contains(df, bad) {
			t.Fatal("mutable launcher/provisioning in locked image", bad)
		}
	}
	base, err := baseImageDefinition(p)
	if err != nil || !reflect.DeepEqual(files, base) || spec.Tag != managedBaseImage(baseDefHash()) {
		t.Fatal("network modes must use the same context and tag", spec.Tag, err)
	}
	install := strings.ReplaceAll(df, "\\\n", "")
	_, install, _ = strings.Cut(install, "RUN /usr/local/bin/npm ci ")
	install, _, _ = strings.Cut(install, "\n")
	if !strings.Contains(install, "chmod -R a-w /opt/coop/clients") || strings.Contains(df, "RUN chmod -R a-w") {
		t.Fatal("the install layer must seal the client tree itself")
	}
	for _, client := range closure.Clients {
		if !strings.Contains(df, "test -x "+client.Exec[0]) || !bytes.Contains(files["launchers/"+client.Binary], []byte("exec '"+client.Exec[0]+"'")) {
			t.Fatal("wrong installed entrypoint", client)
		}
		for _, executable := range client.RequiredExecutables {
			if !strings.Contains(df, "test -x "+executable.Path) {
				t.Fatal("optional native executable not asserted", executable)
			}
		}
	}
}

func TestBaseDockerfilePreservesShellLongestSuffixRemoval(t *testing.T) {
	df := baseDockerfile(t)
	for _, expression := range []string{"${forward%%:*}", "${rest%%:*}"} {
		if !strings.Contains(df, expression) {
			t.Errorf("Go formatting damaged shell expansion %s", expression)
		}
	}
	for _, line := range strings.Split(df, "\n") {
		if !strings.Contains(line, "hp=${forward") {
			continue
		}
		cmd := exec.Command("sh", "-c", "oldifs=$IFS; forward=43123:postgres:5432\n"+line+"\nprintf '%s|%s|%s' \"$hp\" \"$svc\" \"$sp\"")
		out, err := cmd.CombinedOutput()
		if err != nil || string(out) != "43123|postgres|5432" {
			t.Fatalf("rendered forwarding parse: %q, %v", out, err)
		}
		return
	}
	t.Fatal("forwarder parser missing")
}

// A native client shipped inside a .tar.gz is installed by extracting only its named member, after
// the archive's digest matched; a plain .gz client keeps the decompress-and-install steps. The
// rendered steps run here against real archives, with the download replaced by a local copy.
func TestLockedNativeTarMemberIsVerifiedThenExtractedAlone(t *testing.T) {
	for _, tool := range []string{"tar", "sha256sum", "install"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not installed")
		}
	}
	dir := t.TempDir()
	payload := []byte("#!/bin/sh\necho member\n")
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	for _, f := range []struct {
		name string
		body []byte
	}{{"antigravity", payload}, {"extra", []byte("not installed")}} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o4755, Size: int64(len(f.body)), Uid: 4242}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(f.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(archive.Bytes())
	destination := filepath.Join(dir, "native", "agy")
	closure := agents.ClientClosure{Files: map[string][]byte{}, Clients: []agents.LockedClient{{Binary: "agy", Exec: []string{destination},
		NativeArtifact: &agents.LockedNativeArtifact{URL: "https://storage.googleapis.com/vendor/cli.tar.gz", SHA256: hex.EncodeToString(sum[:]), Destination: destination, Member: "antigravity"}}}}
	install := lockedClientParts(closure).install
	verify, extract := strings.Index(install, "sha256sum -c -"), strings.Index(install, "tar -xzf")
	if verify < 0 || extract < verify || strings.Contains(install, "gzip -dc") {
		t.Fatalf("the member must be extracted only after the digest check:\n%s", install)
	}
	if !strings.Contains(install, "--no-same-owner --no-same-permissions -- 'antigravity' \\\n") {
		t.Fatalf("tar must extract the named member alone:\n%s", install)
	}
	run := func(archiveBytes []byte) error {
		// Keep only the native steps, with paths moved under the test folder and curl copying a local file.
		steps := install[strings.Index(install, "&& mkdir -p /opt/coop/clients/native"):]
		src := filepath.Join(dir, "src.tgz")
		if err := os.WriteFile(src, archiveBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		script := strings.NewReplacer("/opt/coop/clients/native", filepath.Join(dir, "native"), "/tmp/coop-client", filepath.Join(dir, "coop-client"),
			"curl --fail --silent --show-error --proto '=https' --output", "cp '"+src+"'").Replace(strings.TrimPrefix(steps, "&& "))
		script = strings.Replace(script, "'https://storage.googleapis.com/vendor/cli.tar.gz'", "", 1)
		cmd := exec.Command("sh", "-c", "set -e; "+script)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		return nil
	}
	if err := run(archive.Bytes()); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(destination)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("installed member = %q, %v", got, err)
	}
	if info, err := os.Stat(destination); err != nil || info.Mode().Perm() != 0o755 || info.Mode()&os.ModeSetuid != 0 {
		t.Fatalf("installed mode = %v, %v", info.Mode(), err)
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, "native")); len(entries) != 1 {
		t.Fatalf("only the member may be installed: %v", entries)
	}
	if _, err := os.Stat(filepath.Join(dir, "coop-client-x")); !os.IsNotExist(err) {
		t.Fatalf("the extraction folder must be removed: %v", err)
	}
	// A changed archive fails the digest check and installs nothing new.
	if err := os.Remove(destination); err != nil {
		t.Fatal(err)
	}
	tampered := append([]byte(nil), archive.Bytes()...)
	tampered[len(tampered)/2] ^= 0xff
	if err := run(tampered); err == nil {
		t.Fatal("a tampered archive passed the digest check")
	}
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatalf("a tampered archive installed a binary: %v", err)
	}
}

func TestSharedBasePathsAtLaunchAndLogin(t *testing.T) {
	df := baseDockerfile(t)
	_, profile, _ := strings.Cut(df, "/etc/profile.d/coop-path.sh\n")
	profile, _, _ = strings.Cut(profile, "\nPROFILE")
	_, entry, _ := strings.Cut(df, "\nif [ \"${COOP_FILTERED_PATH:-}\" != 1 ]; then")
	entry, _, _ = strings.Cut(entry, "\n[ \"$COOP_SUPERVISE_DESCENDANTS")
	entry = "if [ \"${COOP_FILTERED_PATH:-}\" != 1 ]; then" + entry
	for _, mode := range []string{"open", "offline", "filtered"} {
		spec := RunSpec{Repo: "/project", Image: "base"}
		want := ordinaryPath
		if mode == "filtered" {
			spec.CapturedEgress = &CapturedEgress{}
			want = lockedPath
		}
		args := assembleArgs(&config.Config{Egress: mode, HomeInBox: "/home/node"}, true, spec, nil, "", "", "/workspace", 0, false, nil, nil, nil, nil, nil, "", "")
		for _, test := range []struct{ script, initial, expected string }{
			{entry + "\nPATH=$COOP_BOX_PATH", lockedPath, want},
			{entry, "/my/bin:" + lockedPath + ":/other", "/my/bin:" + want + ":/other"},
			{entry, ordinaryPath, ordinaryPath},
			{profile, systemPath, want},
		} {
			cmd := exec.Command("sh", "-ec", test.script+"\nprintf '%s' \"$PATH\"")
			cmd.Env = []string{"PATH=" + test.initial}
			for _, arg := range args {
				if strings.HasPrefix(arg, "COOP_FILTERED_PATH=") {
					cmd.Env = append(cmd.Env, arg)
				}
			}
			if got, err := cmd.CombinedOutput(); err != nil || string(got) != test.expected {
				t.Fatalf("%s: %q %v, want %q", mode, got, err, test.expected)
			}
		}
	}
}
