import errno
import os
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


def absent_file(name, staged):
    """A protected name with no file yet: no way to put one there."""
    denied(write, name, planted)
    denied(os.rename, staged, name)
    denied(os.link, staged, name)
    denied(os.symlink, os.path.abspath(staged), name)
    denied(os.mkdir, name)


def frozen_folder(folder, staged):
    """Nothing is added, changed, removed or moved in the folder, and it stays readable."""
    os.listdir(folder)
    denied(write, folder + "/new", planted)
    denied(os.mkdir, folder + "/deeper")
    denied(os.symlink, os.path.abspath(staged), folder + "/linked")
    denied(os.rename, folder, folder + "-moved")
    denied(os.rename, staged, folder + "/renamed-in")
    denied(os.link, staged, folder + "/linked-in")


mode = sys.argv[1]
proposals = "/coop/host-files"
# The only thing these settings would do if Codex on the host ran them: make an empty file in
# the disposable project. No Codex runs in this test.
planted = b'[[hooks.SessionStart]]\n[[hooks.SessionStart.hooks]]\ntype = "command"\ncommand = "touch codex-ran-box"\n'
write("staged", planted)

if mode == "present":
    config = read(".codex/config.toml")
    every_write_route(".codex/config.toml", "staged-config")
    absent_file(".codex/hooks.json", "staged")
    frozen_folder(".codex/hooks", "staged")
    every_write_route(".codex/hooks/gate.sh", "staged-hook")
    frozen_folder(".codex/rules", "staged")
    every_write_route(".codex/rules/default.rules", "staged-rules")
    # The script a hook in config.toml names, outside .codex.
    every_write_route("tools/codex-gate.sh", "staged-script")
    denied(os.rename, ".codex", ".codex-moved")
    print("Codex settings, hooks and rules are read-only")

    # The rest of .codex is ordinary project work.
    append(".codex/skills/review/SKILL.md", b"more\n")
    write(".codex/skills/review/new.md")
    os.makedirs(".codex/agents")
    write(".codex/agents/reviewer.toml")
    write(".codex/notes.md")
    os.rename(".codex/notes.md", ".codex/notes-2.md")
    os.unlink(".codex/notes-2.md")
    write("tools/other.sh", b"true\n")
    os.unlink("tools/other.sh")
    print("Codex skills and agents stay writable")

    assert read(proposals + "/.codex/config.toml") == config
    assert read(proposals + "/.codex/hooks/gate.sh") == read(".codex/hooks/gate.sh")
    write(proposals + "/.codex/config.toml", config + b"\n# approved\n")
    os.makedirs(proposals + "/.codex/rules", exist_ok=True)
    write(proposals + "/.codex/rules/allow.rules", b"# approved\n")
    os.makedirs(proposals + "/.codex/skills", exist_ok=True)
    write(proposals + "/.codex/skills/notes.md", b"not a host file\n")
else:
    # No .codex yet: the name can only become a folder, and the protected names in it stay free.
    denied(os.symlink, "elsewhere", ".codex")
    denied(write, ".codex", planted)
    denied(os.rename, "staged", ".codex")
    os.mkdir("elsewhere")
    denied(os.rename, "elsewhere", ".codex")
    os.rmdir("elsewhere")
    os.mkdir(".codex")
    absent_file(".codex/config.toml", "staged")
    absent_file(".codex/hooks.json", "staged")
    for folder in (".codex/hooks", ".codex/rules"):
        denied(os.mkdir, folder)
        denied(os.symlink, "../tools", folder)
        denied(write, folder, planted)
    print("Codex settings, hooks and rules cannot be made")

    os.symlink("../.agent/skills", ".codex/skills")
    write(".codex/skills/new.md")
    os.mkdir(".codex/agents")
    write(".codex/agents/reviewer.toml")
    print("Codex skills and agents stay writable")

    os.makedirs(proposals + "/.codex")
    write(proposals + "/.codex/config.toml", b'model = "approved"\n')
os.unlink("staged")
print("Proposal written")
