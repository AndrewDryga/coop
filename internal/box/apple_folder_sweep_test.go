package box

import (
	"net"
	"os"
	"path/filepath"
	hostruntime "runtime"
	"strconv"
	"testing"
	"time"

	"github.com/AndrewDryga/coop/internal/processidentity"
	"github.com/AndrewDryga/coop/internal/testutil/wait"
)

// Each folder an Apple Container box uses on the host names its process. The sweep takes one only
// when that process is gone, and never what is not co:op's own private folder in the shared root.
func TestReapAppleFoldersTakesOnlyThoseOfAGoneProcess(t *testing.T) {
	root := t.TempDir()
	t.Setenv("TMPDIR", root)
	host, err := thisHost()
	if err != nil {
		t.Fatal(err)
	}
	const old = 72 * time.Hour
	gone := goneSupervisorLabel(t, root)
	var removed, kept []string
	for _, prefix := range appleFolderPrefixes {
		live, err := newOwnedTempDir(root, prefix)
		if err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-old)
		if err := os.Chtimes(live, when, when); err != nil {
			t.Fatal(err)
		}
		kept = append(kept, live, runFolderBy(t, root, prefix+"recent", gone, false, "", time.Minute),
			runFolderBy(t, root, prefix+"unowned", "", false, "", old))
		removed = append(removed, runFolderBy(t, root, prefix+"killed", gone, false, "", old))
	}
	shared := runFolderBy(t, root, appleBridgeDirPrefix+"shared", gone, false, "", old)
	if err := os.Chmod(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	target := runFolderBy(t, t.TempDir(), "elsewhere", gone, false, "", old)
	link := filepath.Join(root, applePortsDirPrefix+"link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	kept = append(kept, shared, target, link, runFolderBy(t, root, "coop-other-killed", gone, false, "", old))

	n, err := reapAppleFolders(root, runJudge{host: host, boot: time.Now().Add(-old)}, time.Now())
	if err != nil || n != len(removed) {
		t.Errorf("reap = %d, %v, want %d", n, err, len(removed))
	}
	for _, path := range removed {
		if exists(path) {
			t.Errorf("%s stayed", filepath.Base(path))
		}
	}
	for _, path := range kept {
		if !exists(path) {
			t.Errorf("%s was removed", filepath.Base(path))
		}
	}
}

// The folder of a service start holds the services' env files. It must name its process, or the sweep
// would keep what a killed `coop up` left for good.
func TestAnAppleServiceStartOwnsItsFolder(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	for _, prefix := range []string{appleStartDirPrefix, appleJoinDirPrefix} {
		dir, err := appleServiceTempDir(t.TempDir(), prefix)
		if err != nil {
			t.Fatal(err)
		}
		if owner, _, ok := runOwner(dir); !ok || owner.pid != os.Getpid() {
			t.Errorf("%s names %+v (readable: %v), want this process", filepath.Base(dir), owner, ok)
		}
	}
}

// `coop up` ends while its service keeps running, so the ports folder must name the publisher it
// left behind, and must still go when the service's socket does.
func TestADetachedPublisherOwnsItsPortsFolder(t *testing.T) {
	if hostruntime.GOOS != "darwin" {
		t.Skip("Apple Container runs on macOS only")
	}
	saved := lifelineExecutable
	lifelineExecutable = os.Executable // TestMain runs RunApplePublisher
	t.Cleanup(func() { lifelineExecutable = saved })
	publisher, err := (&appleAdmission{policy: &appleGuestPolicy{}}).publisher([]applePort{{guest: 3000}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(publisher.dir) })
	defer publisher.close()
	if owner, _, ok := runOwner(publisher.dir); !ok || owner.pid != os.Getpid() {
		t.Fatalf("before the hand-off the folder names %+v, want this process", owner)
	}
	service, err := net.Listen("unix", publisher.ports[0].socket)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	_ = service.(*net.UnixListener).SetDeadline(time.Now().Add(wait.Deadline))
	if err := publisher.detach(); err != nil {
		t.Fatal(err)
	}
	owner, _, ok := runOwner(publisher.dir)
	if !ok || owner.pid == os.Getpid() || processidentity.Inspect(owner.pid, owner.token).ProvesGone() {
		t.Fatalf("after the hand-off the folder names %+v (readable: %v), want the running publisher", owner, ok)
	}
	// It is serving once a local client reaches the service through it.
	client, err := net.Dial("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(publisher.ports[0].host)))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	peer, err := service.Accept()
	if err != nil {
		t.Fatal(err)
	}
	_ = peer.Close()
	_ = service.Close() // removes its socket, as the runtime does when the service stops
	wait.For(t, "the publisher to remove its folder", func() bool { return !exists(publisher.dir) })
}
