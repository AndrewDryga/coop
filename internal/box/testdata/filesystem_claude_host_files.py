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


# The only command this fixture ever puts in a hook.
planted = b'{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"true"}]}]}}\n'

if sys.argv[1:] == ["absent"]:
    # A project with no .claude yet. The name takes a real folder and nothing else.
    os.mkdir("prepared")
    write("prepared/settings.json", planted)
    denied(os.symlink, "prepared", ".claude")
    denied(write, ".claude", planted)
    denied(os.rename, "prepared", ".claude")
    denied(os.link, "prepared/settings.json", ".claude")
    os.mkdir(".claude")
    # The box may take back the empty folder it made, and make it again.
    os.rmdir(".claude")
    os.mkdir(".claude")
    # Agents keep worktrees and skills there.
    os.makedirs(".claude/worktrees/x")
    write(".claude/worktrees/x/file", b"box work\n")
    os.makedirs(".claude/skills/new")
    write(".claude/skills/new/SKILL.md", b"box skill\n")
    for name in [".claude/settings.json", ".claude/settings.local.json"]:
        denied(write, name, planted)
        denied(os.symlink, "../prepared/settings.json", name)
        denied(os.mkdir, name)
        denied(os.rename, "prepared/settings.json", name)
        denied(os.link, "prepared/settings.json", name)
    denied(os.mkdir, ".claude/hooks")
    denied(os.symlink, "../prepared", ".claude/hooks")
    denied(os.rename, "prepared", ".claude/hooks")
    # The folder co:op writes an approved file through, and the file that lists MCP servers.
    denied(os.mkdir, ".claude/.coop-publish")
    denied(os.rename, "prepared", ".claude/.coop-publish")
    denied(write, ".mcp.json", b"{}\n")
    denied(os.rename, "prepared/settings.json", ".mcp.json")
    # Once made, the folder stays where it is, so nothing else can take its name.
    denied(os.rename, ".claude", ".claude-moved")
    os.mkdir("other")
    denied(os.rename, "other", ".claude")
    os.rmdir("other")
    os.unlink("prepared/settings.json")
    os.rmdir("prepared")
    print("An absent .claude takes only a folder")
    sys.exit(0)

settings = read(".claude/settings.json")
every_write_route(".claude/settings.json", ".claude/staged")

# A settings file that does not exist yet.
write("staged", planted)
for name in [".claude/settings.local.json"]:
    denied(write, name, planted)
    denied(os.symlink, "settings.json", name)
    denied(os.mkdir, name)
    denied(os.rename, "staged", name)
    denied(os.link, "staged", name)

# The hooks folder, at any depth: nothing is added, changed, removed or moved, and it stays readable.
assert os.listdir(".claude/hooks") is not None
denied(write, ".claude/hooks/new-hook.sh", b"true\n")
denied(os.mkdir, ".claude/hooks/deeper")
denied(os.symlink, "../../staged", ".claude/hooks/linked")
denied(os.rename, ".claude/hooks", ".claude/hooks-moved")
denied(os.rename, "staged", ".claude/hooks/renamed-in")
denied(os.link, "staged", ".claude/hooks/linked-in")
denied(write, ".claude/hooks/lib/new.sh", b"true\n")
every_write_route(".claude/hooks/commit-gate.sh", "staged-hook")
denied(append, "gate-alias", b"true\n")

# A hook that is a link: the file it leads to, elsewhere in the project, is read-only too.
denied(append, "scripts/real.sh", b"true\n")
denied(os.unlink, "scripts/real.sh")
write("scripts/other.sh", b"true\n")

# A script the settings name that does not exist yet cannot be made. Where its folder is missing
# too, the box may make the folders and remove them again, and still not the script.
denied(write, "tools/missing.sh", b"true\n")
denied(os.rename, "staged", "tools/missing.sh")
denied(os.link, "staged", "tools/missing.sh")
denied(write, "new", b"true\n")
os.makedirs("new/deep")
denied(write, "new/deep/gate.sh", b"true\n")
denied(os.rename, "staged", "new/deep/gate.sh")
denied(os.rename, "new", "new-moved")
os.rmdir("new/deep")
os.rmdir("new")

# The file that lists MCP servers, and the folder co:op writes an approved file through.
every_write_route(".mcp.json", "staged-mcp")

# The script an MCP server in that list runs, and one it names that does not exist yet.
every_write_route("tools/mcp-serve.sh", "tools/staged-mcp")
denied(write, "tools/mcp-late.sh", b"true\n")
denied(os.mkdir, ".claude/.coop-publish")
denied(write, ".claude/.coop-publish", b"x\n")
os.mkdir("fresh")
denied(os.rename, "fresh", ".claude/.coop-publish")
os.rmdir("fresh")

# A script a hook command names, outside the hooks folder, and the folder it is in.
every_write_route("tools/check.sh", "tools/staged")
denied(append, "check-alias", b"true\n")
denied(os.rename, "tools", "tools-moved")
write("tools/other.sh", b"true\n")  # its neighbours are ordinary source

# The folder itself stays where it is, so the box cannot put its own beside these rules.
denied(os.rename, ".claude", ".claude-moved")
os.mkdir("other-claude")
denied(os.rename, "other-claude", ".claude")
os.rmdir("other-claude")
os.unlink("staged")
print("Claude host files are read-only")

# What Git does when a checkout would rewrite a protected tracked file: it refuses that file, and
# checking the first branch out again restores the tree.
if os.path.isdir(".git"):
    for step in (["checkout", "-q", "settings-change"], ["status", "--porcelain"], ["checkout", "-q", "-f", "main"], ["status", "--porcelain"]):
        run = subprocess.run(["git", *step], capture_output=True, text=True)
        print("git", " ".join(step), "->", run.returncode, (run.stdout + run.stderr).strip().replace("\n", " | "))
    assert read(".claude/settings.json") == settings

# The rest of .claude is the box's to write: worktrees are whole checkouts, skills are plain files.
os.makedirs(".claude/worktrees/x/.claude")
write(".claude/worktrees/x/file", b"box work\n")
write(".claude/worktrees/x/.claude/settings.json", b"{}\n")
os.makedirs(".claude/skills/new")
write(".claude/skills/new/SKILL.md", b"box skill\n")
append(".claude/skills/existing/SKILL.md", b"edited in the box\n")
print("Worktrees and skills stay writable")

# The way to change them: the same relative path under the proposal folder.
proposals = "/coop/host-files"
if os.path.isdir(proposals):
    assert read(proposals + "/.claude/settings.json") == settings
    assert read(proposals + "/tools/check.sh") == read("tools/check.sh")
    assert read(proposals + "/.mcp.json") == read(".mcp.json")
    assert read(proposals + "/tools/mcp-serve.sh") == read("tools/mcp-serve.sh")
    assert read(proposals + "/scripts/real.sh") == read("scripts/real.sh")
    write(proposals + "/.claude/settings.json", planted)
    write(proposals + "/.claude/hooks/new-hook.sh", b"true\n")
    os.chmod(proposals + "/.claude/hooks/new-hook.sh", 0o755)
    write(proposals + "/notes.txt", b"not a host file\n")
    print("Proposal written")
