import errno
import os
import subprocess
import sys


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


def read(name):
    with open(name, "rb") as file:
        return file.read()


def every_write_route(name, staging):
    """An existing protected file: no way to change, replace, move, remove or alias it."""
    body = read(name)
    denied(append, name, planted)
    denied(write, name, planted)
    denied(os.truncate, name, 0)
    write(staging, planted)
    denied(os.replace, staging, name)
    os.unlink(staging)
    denied(os.rename, name, name + ".moved")
    denied(os.unlink, name)
    denied(os.link, name, staging)
    denied(os.chmod, name, 0o777)
    assert read(name) == body


def frozen_folder(folder, staged):
    """The folder a linked .git/hooks leads to: nothing is added, changed, removed or moved, and it stays readable."""
    assert os.listdir(folder)
    denied(write, folder + "/post-checkout", planted)
    denied(os.mkdir, folder + "/deeper")
    denied(os.symlink, os.path.abspath(staged), folder + "/linked")
    denied(os.rename, folder, folder + "-moved")
    denied(os.rename, staged, folder + "/renamed-in")
    denied(os.link, staged, folder + "/linked-in")


def git(*args, env=None):
    run = subprocess.run(["git", *args], capture_output=True, text=True, env=env)
    return run.returncode, (run.stdout + run.stderr).strip()


def measured(label, *args):
    code, output = git(*args)
    print(f"[{label}] git {' '.join(args)} -> {code} {output.replace(chr(10), ' | ')}")
    return code, output


mode = sys.argv[1]
proposals = "/coop/host-files"

if mode == "include":
    # The only setting this fixture would plant: a program that makes an empty file in the
    # disposable project.
    planted = b"[core]\n\tfsmonitor = touch config-ran-box\n"
    config = read(".gitconfig")
    write("staged", planted)
    # The settings file an include names, and an excludes file the settings name that is not there yet.
    every_write_route(".gitconfig", "staged-config")
    denied(write, "local-excludes", b"*\n")
    denied(os.rename, "staged", "local-excludes")
    denied(os.link, "staged", "local-excludes")
    denied(os.symlink, "staged", "local-excludes")
    os.unlink("staged")
    # Git in the box still reads the included file.
    assert git("config", "core.abbrev")[1] == "12"
    print("Included Git settings are read-only")

    # The folder core.hooksPath names stays the box's to write, and its hooks run for a box commit.
    append(".githooks/pre-commit", b"true\n")
    write(".githooks/post-merge", b"#!/bin/sh\ntrue\n")
    os.unlink(".githooks/post-merge")
    write("work.txt", b"box work\n")
    assert git("add", "work.txt", ".githooks/pre-commit")[0] == 0
    code, output = git("commit", "-m", "box commit")
    assert code == 0, output
    assert os.path.exists("hook-ran-host"), "the box's commit did not run the project's pre-commit hook"
    os.unlink("hook-ran-host")
    print("The hooks folder stays writable and its hooks run")

    # What Git does when it would rewrite the protected tracked file: it switches the branch,
    # cannot replace the file and says so, and checking the first branch out again restores the tree.
    code, output = measured("checkout", "checkout", "config-change")
    assert "unable to unlink old '.gitconfig'" in output, output
    assert measured("checkout", "status", "--porcelain")[1] == "M .gitconfig"
    measured("checkout back", "checkout", "-f", "main")
    assert measured("checkout back", "status", "--porcelain")[1] == ""
    assert read(".gitconfig") == config

    assert read(proposals + "/.gitconfig") == config
    write(proposals + "/.gitconfig", b"[core]\n\tabbrev = 10\n")
    write(proposals + "/notes.txt", b"not a host file\n")
else:
    # The only thing a hook this fixture plants would do: make an empty file in the disposable project.
    planted = b"#!/bin/sh\ntouch hook-ran-box\n"
    hook = read("tools/hooks/pre-commit")
    write("staged", planted)
    # .git/hooks is a link to tools/hooks: the link stays, and so does everything it leads to.
    denied(os.unlink, ".git/hooks")
    denied(os.rename, ".git/hooks", ".git/hooks-moved")
    frozen_folder("tools/hooks", "staged")
    every_write_route("tools/hooks/pre-commit", "staged-hook")
    denied(os.rename, "tools", "tools-moved")
    write("tools/other.sh", b"true\n")  # its neighbours are ordinary source
    os.unlink("tools/other.sh")
    os.unlink("staged")
    print("The linked hooks folder is read-only")

    write("work.txt", b"box work\n")
    assert git("add", "work.txt")[0] == 0
    code, output = git("commit", "-m", "box commit")
    assert code == 0, output
    assert os.path.exists("hook-ran-host"), "the box's commit did not run the project's pre-commit hook"
    assert not os.path.exists("hook-ran-box")
    os.unlink("hook-ran-host")
    print("A box commit runs the hooks")

    assert read(proposals + "/tools/hooks/pre-commit") == hook
    write(proposals + "/tools/hooks/pre-commit", hook + b"touch hook-ran-approved\n")
    write(proposals + "/tools/hooks/post-commit", b"#!/bin/sh\ntouch hook-ran-new\n")
    os.chmod(proposals + "/tools/hooks/post-commit", 0o755)
    os.makedirs(proposals + "/tools/elsewhere")
    write(proposals + "/tools/elsewhere/pre-commit", planted)
print("Proposal written")
