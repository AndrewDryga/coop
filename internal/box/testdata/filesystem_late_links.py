import errno
import json
import os
import subprocess
import sys
import time

# The box makes its links first. Then the host writes a late secret by each link's name, as
# `printf KEY=... > .env` does, which follows a symlink. Every outcome is printed before any is
# compared, so one run shows the whole table.
mismatches = []


def record(name, want, got):
    print("%-44s %s" % (name, got), flush=True)
    if got != want:
        mismatches.append("%s: want %s, got %s" % (name, want, got))


def step(name, want, call, *args):
    try:
        call(*args)
    except OSError as error:
        record(name, want, errno.errorcode.get(error.errno, str(error.errno)))
    else:
        record(name, want, "ok")


def read(path):
    try:
        with open(path) as file:
            return "readable" if file.read() else "empty"
    except OSError as error:
        return errno.errorcode.get(error.errno, str(error.errno))


# A link named like a secret may lead only to another listed name in its own folder or a folder
# above it, reached through . and .. alone: the host's later write by the link's name follows it,
# so any other target could send the secret somewhere the box reads, or through a folder the box
# can swap for a link. The cases come from testdata/link_rule_cases.json, which the Go copy of the
# rule (secretLinkTarget) checks too.
CASES = json.loads(sys.argv[1])
os.mkdir("id_rsa.d")
os.mkdir("certs")
for case in CASES:
    step("symlink %s -> %s" % (case["link"], case["target"]), "ok" if case["allowed"] else "EACCES", os.symlink, case["target"], case["link"])
# Any link with a public name still works.
step("symlink notes-link -> notes.txt", "ok", os.symlink, "notes.txt", "notes-link")
# A hardlink or a rename can't give a readable file or link a secret name either.
open("staged.txt", "w").close()
os.symlink("staged.txt", "staged-link")
step("hardlink staged.txt as id_rsa", "EACCES", os.link, "staged.txt", "id_rsa")
step("rename staged-link to id_ecdsa", "EACCES", os.rename, "staged-link", "id_ecdsa")


# Git checks out a tracked link by making it, so the same rule decides which links a checkout makes.
def git(*args, cwd="src", stdin=None):
    return subprocess.run(["git", "-c", "user.name=box", "-c", "user.email=box@example.invalid", *args], cwd=cwd, input=stdin, capture_output=True, text=True)


os.mkdir("src")
git("init", "-q")
for path, target in [("apps/web/.env", "../../.env"), (".env", "notes.txt")]:
    blob = git("hash-object", "-w", "--stdin", stdin=target).stdout.strip()
    git("update-index", "--add", "--cacheinfo", "120000,%s,%s" % (blob, path))
git("commit", "-q", "-m", "links")
clone = git("clone", "-q", "src", "clone", cwd=".")
record("git clone", "exit 128", "ok" if clone.returncode == 0 else "exit %d" % clone.returncode)
record("clone/apps/web/.env -> ../../.env", "made", "made" if os.path.lexists("clone/apps/web/.env") else "missing")
record("clone/.env -> notes.txt", "missing", "made" if os.path.lexists("clone/.env") else "missing")

open("linked", "w").close()
while not os.path.exists("written"):
    time.sleep(0.02)

for path in ["notes.txt", ".env.example", "id_rsa.d/notes.txt", "\u0130d_rsa", "staged.txt"]:
    record("read " + path, "empty" if path == "staged.txt" else "ENOENT", read(path))
allowed_targets = [os.path.normpath(os.path.join(os.path.dirname(c["link"]), c["target"])) for c in CASES if c["allowed"]]
for path in [c["link"] for c in CASES] + allowed_targets + ["id_rsa", "id_ecdsa"]:
    record("read " + path, "EACCES", read(path))

if mismatches:
    raise SystemExit("\n".join(["late secret links failed:"] + mismatches))
print("late secret links passed")
