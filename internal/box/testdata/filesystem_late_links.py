import errno
import os
import subprocess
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


# A link named like a secret that points at a name the box can read would send the host's secret
# there. The filter reads a capital I with a dot (U+0130) as i, but the Mac folds it into i and a
# combining dot, so the box could read a file named \u0130d_rsa. A target through any folder other
# than . and .. is refused too: the box could swap that folder for a link to a place it reads.
os.mkdir("id_rsa.d")
os.mkdir("certs")
step("symlink .env -> notes.txt", "EACCES", os.symlink, "notes.txt", ".env")
step("symlink .env.dev -> .env.example", "EACCES", os.symlink, ".env.example", ".env.dev")
step("symlink late.pem -> id_rsa.d/notes.txt", "EACCES", os.symlink, "id_rsa.d/notes.txt", "late.pem")
step("symlink late.key -> \u0130d_rsa", "EACCES", os.symlink, "\u0130d_rsa", "late.key")
step("symlink token.pem -> keys.pem/", "EACCES", os.symlink, "keys.pem/", "token.pem")
step("symlink late.jks -> ..", "EACCES", os.symlink, "..", "late.jks")
step("symlink late.pfx -> certs/x.pem", "EACCES", os.symlink, "certs/x.pem", "late.pfx")
step("symlink late.p12 -> /home/node/x.pem", "EACCES", os.symlink, "/home/node/x.pem", "late.p12")
# A link to a secret name in its own folder or a folder above it, and any link with a public name,
# still works.
step("symlink .env.local -> .env.production", "ok", os.symlink, ".env.production", ".env.local")
step("symlink .env.test -> ./.env.staging", "ok", os.symlink, "./.env.staging", ".env.test")
step("symlink certs/server.key -> ../SERVER.PEM", "ok", os.symlink, "../SERVER.PEM", "certs/server.key")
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
for path in [".env", ".env.dev", "late.pem", "late.key", ".env.local", ".env.production", ".env.test", ".env.staging",
             "certs/server.key", "SERVER.PEM", "id_rsa", "id_ecdsa"]:
    record("read " + path, "EACCES", read(path))

if mismatches:
    raise SystemExit("\n".join(["late secret links failed:"] + mismatches))
print("late secret links passed")
