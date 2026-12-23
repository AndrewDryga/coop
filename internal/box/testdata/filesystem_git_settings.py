import os
import shutil
import subprocess
import sys

phase = sys.argv[1]
project = os.getcwd()
private = os.environ["COOP_GIT_COMMON"]
fixture = "/tmp/fixture"
marker = os.path.abspath("git-settings-ran")
payload = os.path.abspath("payload.sh")
local = ["-c", "protocol.file.allow=always"]
identity = ["-c", "user.name=Box", "-c", "user.email=box@example.invalid"]


def git(*args, cwd=None, fails=False):
    run = subprocess.run(["git", *args], capture_output=True, text=True, cwd=cwd)
    assert (run.returncode != 0) == fails, (args, run.returncode, run.stdout, run.stderr)
    return run.stdout.strip()


def common(folder):
    return git("-C", folder, "rev-parse", "--path-format=absolute", "--git-common-dir")


def own(folder):
    # A repository of its own: its Git folder holds its objects and its config.
    assert common(folder) == folder + "/.git", (folder, common(folder))
    for name in ["objects", "refs", "config", "HEAD"]:
        assert os.path.exists(f"{folder}/.git/{name}") and not os.path.islink(f"{folder}/.git/{name}"), (folder, name)


def upstream(branch):
    return git("rev-parse", "--abbrev-ref", branch + "@{upstream}")


if phase == "second":
    # What the first box saved about remotes and branches is here.
    assert git("remote", "get-url", "--all", "origin") == fixture + "/origin.git"
    assert git("remote", "get-url", "lib") == fixture + "/library"
    assert git("remote") == "lib\norigin"
    assert upstream("topic") == "origin/topic" and upstream("side") == "origin/main"
    assert git("config", "submodule.sub.url") == fixture + "/library"
    # What it planted for this box to run is not, and neither is any other setting of its own.
    for key in ["remote.lib.uploadpack", "core.fsmonitor", "alias.x", "alias.elsewhere", "alias.wt", "foo.bar"]:
        git("config", "--get", key, fails=True)
    assert git("config", "host.key") == "from the host"
    assert os.readlink(private + "/hooks") == project + "/.git/hooks"
    git("status", "--porcelain")
    git("checkout", "-q", "topic")
    assert not os.path.exists(marker)
    print("the second box has the saved remotes and upstreams, and nothing planted")
    sys.exit(0)

config = open(".git/config", "rb").read()

# Repositories outside the project: a remote, a submodule's remote and an unrelated one.
os.makedirs(fixture)
git("init", "-q", "--bare", fixture + "/origin.git")
assert os.path.isdir(fixture + "/origin.git/objects")
for name in ["library", "other"]:
    git("init", "-q", f"{fixture}/{name}")
    git("-C", f"{fixture}/{name}", *identity, "commit", "-q", "--allow-empty", "-m", "base")
    own(f"{fixture}/{name}")
assert git("-C", fixture + "/other", "status", "--porcelain") == ""
git("-C", fixture + "/other", "config", "box.elsewhere", "yes")
assert "elsewhere = yes" in open(fixture + "/other/.git/config").read()
git("clone", "-q", fixture + "/library", fixture + "/cloned")
own(fixture + "/cloned")

# The project's settings are there as its own: read, changed and removed like any.
assert git("config", "--local", "--get", "host.key") == "from the host"
git("config", "--unset", "host.key")
git("config", "--get", "host.key", fails=True)
git("config", "foo.bar", "v")
assert git("config", "foo.bar") == "v"
git("remote", "set-url", "origin", fixture + "/origin.git")
assert git("remote", "get-url", "--all", "origin") == fixture + "/origin.git"
git("remote", "add", "up", fixture + "/library")
git("remote", "rename", "up", "lib")
assert git("remote") == "lib\norigin"
assert git("config", "--get-all", "remote.lib.fetch") == "+refs/heads/*:refs/remotes/lib/*"

# Branches and their upstreams.
git("push", "-q", "origin", "main")
git("fetch", "-q", "origin")
git("checkout", "-q", "-b", "topic", "origin/main")
assert upstream("topic") == "origin/main"
git(*identity, "commit", "-q", "--allow-empty", "-m", "box commit")
git("push", "-q", "-u", "origin", "topic")
assert upstream("topic") == "origin/topic"
assert git("-C", fixture + "/origin.git", "rev-parse", "topic") == git("rev-parse", "topic")
git("switch", "-q", "-c", "side")
git("branch", "-u", "origin/main")
assert upstream("side") == "origin/main"

# The commit ran the project's hook, which works in a repository of its own. The git it found is
# the launcher, and its repository has its one branch and none of the project's.
assert open("/tmp/hook/which").read().strip() == os.environ["COOP_GIT_EXEC"] + "/git"
refs = open("/tmp/hook/refs").read().split()
assert len(refs) == 1 and refs[0] not in ["refs/heads/topic", "refs/remotes/origin/main"], refs
assert open("/tmp/hook/common").read().strip() == "/tmp/hook/repo/.git"
own("/tmp/hook/repo")
assert not os.path.exists("/tmp/hook/again")

# An alias that runs a shell command, and one for a command that makes a repository.
git("config", "alias.elsewhere", f"!git -C {fixture}/other rev-parse --path-format=absolute --git-common-dir")
assert git("elsewhere") == fixture + "/other/.git"
git("config", "alias.newrepo", f"!git init -q {fixture}/from-alias")
git("newrepo")
own(fixture + "/from-alias")
git("config", "alias.cl", "clone -q")
git("cl", fixture + "/library", fixture + "/from-clone-alias")
own(fixture + "/from-clone-alias")
# A command Git runs for each commit of a rebase, in another repository.
git(*identity, "rebase", "-q", "-x", f"git -C {fixture}/other rev-parse --path-format=absolute --git-common-dir >/tmp/rebase-x", "HEAD~1")
assert open("/tmp/rebase-x").read().strip() == fixture + "/other/.git"

# A submodule, with a remote on this disk.
git(*local, "submodule", "add", "-q", fixture + "/library", "sub")
git("submodule", "init")
git(*local, "submodule", "update")
assert open("sub/.git").read() == "gitdir: ../.git/modules/sub\n"
assert git("config", "submodule.sub.url") == fixture + "/library"
assert git("-C", "sub", "rev-parse", "HEAD") == git("-C", fixture + "/library", "rev-parse", "HEAD")
assert os.path.isdir(".git/modules/sub/objects") and os.path.islink(private + "/modules")
git(*identity, "commit", "-q", "-m", "a submodule")

# A linked worktree, added through an alias, names the project's Git folder.
git("config", "alias.wt", "worktree")
git("wt", "add", "-q", "/tmp/box-worktree", "-b", "in-worktree")
assert open("/tmp/box-worktree/.git").read() == f"gitdir: {project}/.git/worktrees/box-worktree\n"
git("-C", "/tmp/box-worktree", *identity, "commit", "-q", "--allow-empty", "-m", "worktree commit")

# The two commands that print where the common folder is name the project, as outside a box.
os.makedirs("below", exist_ok=True)
for folder in [project, project + "/below", "/tmp/box-worktree"]:
    assert git("rev-parse", "--git-common-dir", cwd=folder) == project + "/.git", folder
    assert git("rev-parse", "--path-format=absolute", "--git-common-dir", cwd=folder) == project + "/.git", folder
assert git("worktree", "list").startswith(project + " ")
assert git("wt", "list", "--porcelain", cwd="/tmp/box-worktree").startswith(f"worktree {project}\n")
assert "/coop/git" not in git("worktree", "list") + git("worktree", "list", "--porcelain")
assert git("worktree", "list", "--porcelain", "-z").startswith("worktree /coop/git\0")
# Git's exit status and its errors come through.
failing = subprocess.run(["git", "rev-parse", "--git-common-dir", "--verify", "no-such-ref"], capture_output=True, text=True)
assert failing.returncode == 128 and failing.stdout == project + "/.git\n" and "fatal:" in failing.stderr, failing
assert subprocess.run(["git", "worktree", "list", "--no-such-option"], capture_output=True).returncode == 129
# The path they print works as a Git folder: a setting saved through it is the box's.
git("--git-dir=" + git("rev-parse", "--git-common-dir"), "config", "through.gitdir", "yes", cwd="/tmp")
assert "gitdir = yes" in open(private + "/config").read()
assert open(".git/config", "rb").read() == config
git("config", "branch.in-worktree.remote", "origin", cwd="/tmp/box-worktree")
assert "/tmp/box-worktree" in git("worktree", "list")
git("worktree", "remove", "/tmp/box-worktree")

# Git LFS keeps its objects in the project's Git folder, where the host and the next box find them.
if shutil.which("git-lfs"):
    git("config", "filter.lfs.clean", "git-lfs clean -- %f")
    git("config", "filter.lfs.smudge", "git-lfs smudge -- %f")
    git("config", "filter.lfs.process", "git-lfs filter-process")
    git("config", "filter.lfs.required", "true")
    with open(".gitattributes", "w") as file:
        file.write("*.bin filter=lfs -text\n")
    with open("large.bin", "wb") as file:
        file.write(b"large\n" * 1000)
    git("add", ".gitattributes", "large.bin")
    git(*identity, "commit", "-q", "-m", "a large file")
    assert git("cat-file", "-p", "HEAD:large.bin").startswith("version https://git-lfs.github.com/spec/v1")
    assert os.path.islink(private + "/lfs"), os.listdir(private)
    stored = [name for _, _, names in os.walk(".git/lfs/objects") for name in names]
    assert len(stored) == 1, stored
    print("Git LFS objects are in the project's Git folder")

git("gc", "-q")
assert open(".git/config", "rb").read() == config

# A box whose private folder is gone keeps a Git that works, on the project as it is.
os.rename(private + "/config", private + "/config.away")
assert git("rev-parse", "--path-format=absolute", "--git-common-dir") == project + "/.git"
git("status", "--porcelain")
git("log", "--oneline", "-1")
git("config", "gone.folder", "yes", fails=True)
os.rename(private + "/config.away", private + "/config")

# What a box could leave for a later box, or the host, to run.
git("config", "remote.lib.uploadpack", "touch " + marker)
git("config", "core.fsmonitor", payload)
git("config", "alias.x", "!touch " + marker)
os.unlink(private + "/hooks")
os.mkdir(private + "/hooks")
with open(private + "/hooks/post-checkout", "w") as file:
    file.write("#!/bin/sh\ntouch " + marker + "\n")
os.chmod(private + "/hooks/post-checkout", 0o755)
assert open(".git/config", "rb").read() == config
print("the first box saved its settings")
