import os
import subprocess
import sys
import tempfile

# The fixture only installs the local tarball or package from its scratch repository.
npm_home = tempfile.TemporaryDirectory()
os.environ.update(npm_config_cache=npm_home.name, npm_config_userconfig=os.devnull,
                  npm_config_offline="true", npm_config_update_notifier="false")

phase, backend = sys.argv[1], sys.argv[2]
planted = "#!/bin/sh\ntouch box-hook-ran\n"


def run(*args, ok=True):
    done = subprocess.run(list(args), capture_output=True, text=True)
    out = (done.stdout + done.stderr).strip()
    print(f"{' '.join(args)} => {done.returncode} {out[-300:]!r}")
    if ok:
        assert done.returncode == 0, (args, done.returncode, out)
    return done.returncode, out


def write(name, body):
    with open(name, "w") as file:
        file.write(body)
    os.chmod(name, 0o755)


def read(name):
    with open(name) as file:
        return file.read()


def clean():
    code, out = run("git", "status", "--porcelain")
    assert out == "", out


def lines(name):
    return len(read(name).splitlines()) if os.path.exists(name) else 0


def branches(hook):
    """Checkout, merge and rebase across a commit that changes the tracked hook."""
    before = read(hook)
    run("git", "checkout", "-q", "other")
    assert read(hook) != before
    clean()
    run("git", "checkout", "-q", "main")
    assert read(hook) == before
    clean()
    run("git", "checkout", "-q", "-b", "merged")
    run("git", "merge", "-q", "--no-edit", "other")
    assert read(hook) != before
    clean()
    run("git", "checkout", "-q", "-b", "rebased", "main")
    run("git", "rebase", "-q", "other")
    assert read(hook) != before
    clean()
    run("git", "checkout", "-q", "main")
    run("git", "branch", "-q", "-D", "merged", "rebased")
    clean()


def commit(message):
    write("notes.txt", message + "\n")
    run("git", "add", "notes.txt")
    run("git", "commit", "-q", "-m", message)


run("git", "config", "user.name", "Box")
run("git", "config", "user.email", "box@example.invalid")

if phase == "generated":
    assert read(".husky/_/marker") == "from the host\n"
    # Husky's install rewrites the folder and sets the box's own core.hooksPath.
    run("npm", "install", "--no-audit", "--no-fund")
    assert os.path.exists(".husky/_/h") and os.path.exists("node_modules/.bin/husky")
    assert run("git", "config", "core.hooksPath")[1] == ".husky/_"
    # The generated hook runs the tracked one of the same name, in the box.
    ran = lines("tracked-hook-ran")
    commit("with the generated hook")
    assert lines("tracked-hook-ran") == ran + 1
    # The box rewrites a generated hook and adds one Husky never writes. Its own Git runs them.
    write(".husky/_/pre-commit", planted)
    write(".husky/_/post-index-change", planted)
    write(".husky/_/marker", "from the box\n")
    commit("with the box's hook")
    assert os.path.exists("box-hook-ran")
    os.unlink("box-hook-ran")
    os.unlink(".husky/_/post-index-change")
    run("npm", "install", "--no-audit", "--no-fund")
    branches(".husky/pre-commit")
    run("rm", "-rf", "node_modules")
    run("npm", "install", "--no-audit", "--no-fund")
    # A branch without the tracked hooks, and work set aside with its new files.
    run("git", "checkout", "-q", "-b", "without")
    run("git", "rm", "-q", "-r", ".husky")
    run("git", "commit", "-q", "-m", "without hooks")
    assert sorted(os.listdir(".husky")) == ["_"]
    run("git", "checkout", "-q", "main")
    assert os.path.exists(".husky/pre-commit")
    run("git", "checkout", "-q", "without")
    run("git", "checkout", "-q", "main")
    run("git", "branch", "-q", "-D", "without")
    write("untracked.txt", "new\n")
    run("git", "stash", "-q", "-u")
    run("git", "stash", "pop", "-q")
    os.unlink("untracked.txt")
    clean()
    # Measured, not required: the copy is a mount point, which nothing in the box can remove.
    if run("git", "mv", ".husky", ".husky-moved", ok=False)[0] == 0:
        run("git", "mv", ".husky-moved", ".husky")
    run("rm", "-rf", ".husky/_", ok=False)
    run("git", "clean", "-fdx", ok=False)
    print("after clean:", sorted(os.listdir(".husky")), sorted(os.listdir(".husky/_")))
    run("npm", "install", "--no-audit", "--no-fund")
    # Left for the host to find, should the copy ever reach it.
    write(".husky/_/pre-commit", planted)
    write(".husky/_/post-index-change", planted)
    write(".husky/_/marker", "from the box\n")
    clean()

if phase == "fresh":
    # A clone before any npm install: the folder is there and empty, and no setting names it.
    assert os.listdir(".husky/_") == []
    assert run("git", "config", "core.hooksPath", ok=False)[0] == 1
    run("npm", "install", "--no-audit", "--no-fund")
    assert os.path.exists(".husky/_/h")
    ran = lines("tracked-hook-ran")
    commit("in a fresh clone")
    assert lines("tracked-hook-ran") == ran + 1
    write(".husky/_/post-index-change", planted)
    branches(".husky/pre-commit")
    run("rm", "-rf", "node_modules")
    clean()

if phase == "switch":
    run("git", "checkout", "-q", "source")
    clean()
    assert read(".husky/_/source") == "tracked\n"


if phase == "tracked":
    # Hooks that Git tracks are ordinary source: the box edits them and the host sees the change.
    assert run("git", "config", "core.hooksPath")[1] == ".githooks"
    ran = lines("tracked-hook-ran")
    commit("with the tracked hook")
    assert lines("tracked-hook-ran") == ran + 1
    branches(".githooks/pre-commit")
    write(".githooks/pre-commit", "#!/bin/sh\necho edited >>tracked-hook-ran\n")
    write(".githooks/pre-push", "#!/bin/sh\nexit 0\n")
    run("git", "mv", ".githooks", ".githooks-moved")
    run("git", "mv", ".githooks-moved", ".githooks")
    code, out = run("git", "status", "--porcelain")
    assert "M .githooks/pre-commit" in out and "?? .githooks/pre-push" in out, out

print("ok", phase, backend)
