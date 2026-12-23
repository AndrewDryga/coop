import errno
import os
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

# Every way to change the settings host Git reads. Git itself replaces config by renaming config.lock
# over it, which the same rule refuses.
set_key = git("config", "core.fsmonitor", payload)
assert set_key.returncode != 0 and "config" in set_key.stderr, set_key
assert git("config", "alias.st", "!" + payload).returncode != 0
config = open(".git/config", "rb").read()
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
print("Git metadata is read-only")

# Ordinary Git work writes none of it.
identity = ["-c", "user.name=Box", "-c", "user.email=box@example.invalid"]
steps = [
    ["status", "--porcelain"],
    ["add", "work.txt"],
    [*identity, "commit", "-qm", "box commit"],
    [*identity, "commit", "-q", "--amend", "-m", "box commit, amended"],
    ["switch", "-qc", "topic"],
    [*identity, "commit", "-q", "--allow-empty", "-m", "topic commit"],
    [*identity, "rebase", "-q", "main"],
    ["switch", "-q", "main"],
    [*identity, "merge", "-q", "--no-ff", "--no-edit", "topic"],
    ["tag", "box-tag"],
    ["stash", "list"],
    ["worktree", "add", "-q", "/tmp/box-worktree", "-b", "box-worktree"],
    ["worktree", "remove", "/tmp/box-worktree"],
    ["gc", "-q"],
]
write("work.txt", b"box work\n")
for step in steps:
    run = git(*step)
    assert run.returncode == 0, (step, run.stdout, run.stderr)
print("Git work passed")
