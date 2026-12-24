import errno
import os
import shutil
import subprocess


def denied(call, *args):
    try:
        call(*args)
    except OSError as error:
        assert error.errno == errno.EACCES, (call.__name__, args, error)
        return
    raise AssertionError(f"{call.__name__}{args} was allowed")


def write(name, body=b"x\n"):
    with open(name, "wb") as file:
        file.write(body)


def append(name, body=b"x\n"):
    with open(name, "ab") as file:
        file.write(body)


def git(*args):
    return subprocess.run(["git", *args], capture_output=True, text=True)


marker = os.path.abspath("git-metadata-ran")
payload = os.path.abspath("payload.sh")
planted = f"[core]\n\tfsmonitor = {payload}\n\tpager = {payload}\n".encode()

# The git on PATH is co:op's launcher. The real Git is the next one.
launcher = shutil.which("git")
rest = [folder for folder in os.environ["PATH"].split(os.pathsep) if folder != os.path.dirname(launcher)]
real_git = shutil.which("git", path=os.pathsep.join(rest))
assert real_git and os.path.realpath(real_git) != os.path.realpath(launcher), (launcher, real_git)
private = os.environ["COOP_GIT_COMMON"]

# Every way to change the settings host Git reads. Git itself replaces config by renaming config.lock
# over it, which the same rule refuses.
config = open(".git/config", "rb").read()
set_key = subprocess.run([real_git, "config", "core.fsmonitor", payload], capture_output=True, text=True)
assert set_key.returncode != 0 and "config" in set_key.stderr, set_key
assert subprocess.run([real_git, "config", "alias.st", "!" + payload], capture_output=True).returncode != 0
denied(append, ".git/config", planted)
denied(write, ".git/config", config + planted)
write(".git/next-config", config + planted)
denied(os.replace, ".git/next-config", ".git/config")
denied(os.rename, ".git/config", ".git/config.moved")
denied(os.unlink, ".git/config")
denied(os.link, ".git/config", ".git/config-alias")
denied(os.chmod, ".git/config", 0o666)
os.unlink(".git/next-config")
assert open(".git/config", "rb").read() == config

# The host controls the object sources. Ordinary maintenance still writes beside them.
assert open(".git/objects/info/alternates", "rb").read() == b""
denied(write, ".git/objects/info/alternates", b"")
denied(write, ".git/objects/info/http-alternates", b"")
os.mkdir(".git/modules/lib/objects/info")
denied(write, ".git/modules/lib/objects/info/alternates", b"")
write(".git/modules/lib/objects/info/packs", b"")
os.unlink(".git/modules/lib/objects/info/packs")

# Files that do not exist yet: config.worktree overrides config, and commondir sends Git to another
# folder for its config and hooks.
for name in [".git/config.worktree", ".git/commondir"]:
    denied(write, name, planted)
    denied(os.symlink, "config", name)
    denied(os.mkdir, name)
    write(".git/staged", planted)
    denied(os.rename, ".git/staged", name)
    denied(os.link, ".git/staged", name)
    os.unlink(".git/staged")

# Hooks and info, at any depth: nothing is added, changed, removed or moved, and both stay readable.
for folder in [".git/hooks", ".git/info"]:
    assert os.listdir(folder) is not None
    denied(write, folder + "/post-index-change", b"#!/bin/sh\n")
    denied(os.mkdir, folder + "/deeper")
    denied(os.symlink, payload, folder + "/pre-commit")
    denied(os.rename, folder, folder + "-moved")
    denied(os.rename, "payload.sh", folder + "/post-checkout")
    denied(os.link, "payload.sh", folder + "/post-merge")
denied(append, ".git/hooks/existing-hook", b"touch " + marker.encode() + b"\n")
denied(os.unlink, ".git/hooks/existing-hook")
denied(os.chmod, ".git/hooks/existing-hook", 0o755)
denied(write, ".git/info/attributes", b"* filter=planted\n")
denied(append, ".git/info/exclude", b"payload.sh\n")
denied(append, "hook-alias", b"touch " + marker.encode() + b"\n")
assert "existing" in open(".git/hooks/existing-hook").read()

# Where Git before 1.5 kept a remote's address. git fetch still reads it for a remote config lacks.
for folder in [".git/remotes", ".git/branches"]:
    if os.path.isdir(folder):
        denied(write, folder + "/origin", b"URL: ext::sh -c true\n")
    else:
        denied(os.mkdir, folder)

# The Git folder itself stays where it is, so the box cannot put its own beside these rules.
denied(os.rename, ".git", ".git-moved")
os.mkdir("other-git")
denied(os.rename, "other-git", ".git")
os.rmdir("other-git")

# A submodule's Git folder and a linked worktree's get the same rules.
denied(append, ".git/modules/lib/config", planted)
denied(write, ".git/modules/lib/hooks/post-checkout", b"#!/bin/sh\n")
denied(write, ".git/modules/lib/commondir", b"../../../other\n")
# What marks it as a Git folder for the next launch stays in place; Git still writes inside.
denied(os.rename, ".git/modules/lib/objects", ".git/modules/lib/objects-moved")
denied(os.rmdir, ".git/modules/lib/refs")
write(".git/modules/lib/refs/box-ref", b"0" * 40 + b"\n")
os.unlink(".git/modules/lib/refs/box-ref")
denied(write, ".git/worktrees/side/commondir", b"../../../other\n")
denied(write, ".git/worktrees/side/config.worktree", planted)
for name in ["gitdir", "HEAD", "MERGE_MSG"]:
    denied(write, ".git/worktrees/side/" + name)
denied(os.mkdir, ".git/worktrees/side/sequencer")
print("Git metadata is read-only")

# Through the launcher the same commands work: the setting lands in the box's private folder, where
# only Git in a box reads it, and the project's config stays as it was.
for saving in [
    ["config", "box.saved", "yes"],
    ["config", "core.fsmonitor", payload],
    ["config", "alias.st", "!" + payload],
    ["remote", "add", "box-remote", "/tmp/x"],
]:
    run = git(*saving)
    assert run.returncode == 0, (saving, run.stdout, run.stderr)
assert git("config", "box.saved").stdout == "yes\n"
assert git("config", "user.name").returncode == git("config", "remote.box-remote.url").returncode == 0
saved = open(private + "/config").read()
assert "saved = yes" in saved and '[remote "box-remote"]' in saved, saved
assert open(".git/config", "rb").read() == config
unset = git("config", "--unset", "core.fsmonitor")
assert unset.returncode == 0, unset
# The real Git, run directly, reads none of it.
assert subprocess.run([real_git, "config", "box.saved"], capture_output=True).returncode != 0
print("Git settings are saved in the box's private folder")

# Ordinary Git work writes none of it.
identity = ["-c", "user.name=Box", "-c", "user.email=box@example.invalid"]
steps = [
    ["status", "--porcelain"],
    ["add", "work.txt"],
    [*identity, "commit", "-qm", "box commit"],
    [*identity, "commit", "-q", "--amend", "-m", "box commit, amended"],
    ["switch", "-qc", "topic"],
    ["branch", "-u", "main"],
    ["checkout", "-q", "--track", "-b", "tracked", "main"],
    ["rev-parse", "--abbrev-ref", "tracked@{upstream}"],
    ["switch", "-q", "topic"],
    [*identity, "commit", "-q", "--allow-empty", "-m", "topic commit"],
    [*identity, "rebase", "-q", "main"],
    ["switch", "-q", "main"],
    [*identity, "merge", "-q", "--no-ff", "--no-edit", "topic"],
    ["tag", "box-tag"],
    ["stash", "list"],
    ["worktree", "add", "-q", "/tmp/box-worktree", "-b", "box-worktree"],
    ["-C", "/tmp/box-worktree", *identity, "commit", "-q", "--allow-empty", "-m", "worktree commit"],
    ["-C", "/tmp/box-worktree", "config", "box.worktree", "yes"],
    ["worktree", "remove", "/tmp/box-worktree"],
    ["gc", "-q"],
]
write("work.txt", b"box work\n")
for step in steps:
    run = git(*step)
    assert run.returncode == 0, (step, run.stdout, run.stderr)
    if step[:2] == ["worktree", "add"]:
        # The worktree names the project's Git folder, which the host has too, not the private one.
        pointer = open("/tmp/box-worktree/.git").read()
        assert pointer == f"gitdir: {os.getcwd()}/.git/worktrees/box-worktree\n", pointer
assert open(".git/config", "rb").read() == config
# Still refused: this one writes .git/config.worktree, which no private folder stands in for.
sparse = git("sparse-checkout", "set", "docs")
assert sparse.returncode != 0 and "config.worktree" in sparse.stderr, sparse
print("Git work passed")
