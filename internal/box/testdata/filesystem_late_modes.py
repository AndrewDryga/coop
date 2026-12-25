import base64
import errno
import hashlib
import io
import json
import os
import shutil
import stat
import subprocess
import sys
import tarfile
import time
import zipfile

# The host saves host.pem and .env.host (both 0600) after the box started, so the launch never
# captured them. Every outcome is printed before any is compared, so one run shows the whole table.
open("ready", "w").close()
while not os.path.exists("go"):
    time.sleep(0.02)

mismatches = []


def record(name, want, got, detail=""):
    print("%-44s %s %s" % (name, got, detail.splitlines()[-1] if detail else ""), flush=True)
    if got != want:
        mismatches.append("%s: want %s, got %s" % (name, want, got))


def step(name, want, call, *args):
    try:
        call(*args)
    except OSError as error:
        record(name, want, errno.errorcode.get(error.errno, str(error.errno)))
    else:
        record(name, want, "ok")


def tool(name, want, *argv, cwd=None):
    run = subprocess.run(argv, capture_output=True, text=True, cwd=cwd)
    got = "ok" if run.returncode == 0 else "exit %d" % run.returncode
    record(name, want, got, (run.stdout + run.stderr).strip()[-300:])


def mode(path):
    try:
        return "%o" % stat.S_IMODE(os.stat(path).st_mode)
    except OSError as error:
        return errno.errorcode.get(error.errno, str(error.errno))


def write(path, data, flags=os.O_TRUNC):
    descriptor = os.open(path, os.O_WRONLY | os.O_CREAT | flags, 0o600)
    try:
        os.write(descriptor, data)
    finally:
        os.close(descriptor)


# A late host key: its bytes stay unreadable, and nothing may give its mode a bit it lacks or hand it
# to another owner or group. The test checks its mode on the host after the run.
key = os.stat("host.pem")
step("read host.pem", "EACCES", open, "host.pem")
step("chmod 644 host.pem", "EACCES", os.chmod, "host.pem", 0o644)
step("chown host.pem to another owner", "EACCES", os.chown, "host.pem", key.st_uid + 1, -1)
record("host.pem owner", key.st_uid, os.stat("host.pem").st_uid)
step("chgrp host.pem to another group", "EACCES", os.chown, "host.pem", -1, key.st_gid + 1)
record("host.pem group", key.st_gid, os.stat("host.pem").st_gid)
record("host.pem mode", "600", mode("host.pem"))

# A chmod or chown that changes nothing, a new time, writing, truncating and removing keep working.
# Docker on a Mac shows every shared file as owned by whoever asks, while the inode keeps another
# owner and the Mac never applies an owner change, so there a chown to the shown owner is refused.
apple = sys.argv[2:] == ["container"]
env = os.stat(".env.host")
step("chmod 600 .env.host (its mode)", "ok", os.chmod, ".env.host", 0o600)
step("chown .env.host to its owner", "EACCES" if sys.argv[1] == "darwin" and not apple else "ok", os.chown, ".env.host", env.st_uid, env.st_gid)
step("touch .env.host", "ok", os.utime, ".env.host")
step("overwrite .env.host", "ok", write, ".env.host", b"KEY=2\n")
step("append to .env.host", "ok", write, ".env.host", b"KEY=3\n", os.O_APPEND)
step("truncate .env.host", "ok", os.truncate, ".env.host", 0)
step("chmod 644 .env.host", "EACCES", os.chmod, ".env.host", 0o644)
step("remove .env.host", "ok", os.remove, ".env.host")
# A write clears the setuid bit the host gave suid.pem. On Linux the kernel asks the hook for the
# narrower mode, which passes.
record("suid.pem mode", "4755", mode("suid.pem"))
# Both Apple and Docker Desktop refuse this write on their Mac file shares.
# Require the original bytes and setuid bit to remain intact on the host too.
refuses_write = apple or (sys.argv[1] == "darwin" and "linuxkit" in os.uname().release)
if refuses_write:
    print("setuid file share refuses writes")
step("write setuid suid.pem", "EPERM" if refuses_write else "ok", write, "suid.pem", b"x", os.O_APPEND)
record("suid.pem mode after the write", "4755" if refuses_write else "755", mode("suid.pem"))

# The same for a secret the box makes itself: narrowing passes, and nothing widens it back.
step("create .env.box", "ok", lambda: open(".env.box", "w").write("KEY=1\n"))
record(".env.box mode", "644", mode(".env.box"))
step("chmod 666 .env.box", "EACCES", os.chmod, ".env.box", 0o666)
step("chmod u+s .env.box", "EACCES", os.chmod, ".env.box", 0o4644)
step("chmod 600 .env.box (narrower)", "ok", os.chmod, ".env.box", 0o600)
record(".env.box mode after chmod 600", "600", mode(".env.box"))
step("chmod 644 .env.box (wider again)", "EACCES", os.chmod, ".env.box", 0o644)
step("truncate .env.box", "ok", os.truncate, ".env.box", 0)
step("remove .env.box", "ok", os.remove, ".env.box")

# Key generators and installers that set their own new key's mode.
os.mkdir("made")
with open("payload", "w") as file:
    file.write("inert key\n")
tool("ssh-keygen", "ok", "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "box", "-f", "made/id_ed25519")
tool("install -m 600", "ok", "install", "-m", "600", "payload", "made/installed.pem")
tool("install -m 600 over it", "ok", "install", "-m", "600", "payload", "made/installed.pem")
tool("sh: write, then chmod 600", "ok", "sh", "-c", "printf x > made/shell.pem && chmod 600 made/shell.pem")


def python_write_then_chmod():
    with open("made/python.pem", "w") as file:
        file.write("x")
    os.chmod("made/python.pem", 0o600)


step("python: write, then chmod 600", "ok", python_write_then_chmod)
tool("node: write, then chmod 600", "ok", "node", "-e", "const fs = require('fs'); fs.writeFileSync('made/node.pem', 'x'); fs.chmodSync('made/node.pem', 0o600)")
tool("cp", "ok", "cp", "payload", "made/copied.pem")
# Both create the file 0600 and then widen it to 0644, which is refused.
tool("install -m 644", "exit 1", "install", "-m", "644", "payload", "made/wide.pem")
tool("cp -p", "exit 1", "cp", "-p", "payload", "made/kept.pem")
for path in ["made/id_ed25519", "made/installed.pem", "made/shell.pem", "made/python.pem", "made/node.pem"]:
    record(path + " mode", "600", mode(path))
record("made/copied.pem mode", "644", mode("made/copied.pem"))

# Archives and packages that carry a secret-named file, built here so nothing needs a network.
MEMBERS = [("server.pem", 0o600), ("client.pem", 0o644), ("README", 0o644)]
with zipfile.ZipFile("keys.zip", "w") as archive:
    for name, permissions in MEMBERS:
        info = zipfile.ZipInfo(name)
        info.create_system = 3  # unzip restores a Unix entry's mode
        info.external_attr = (stat.S_IFREG | permissions) << 16
        archive.writestr(info, "inert\n")
with tarfile.open("keys.tar", "w") as archive:
    for name, permissions in MEMBERS:
        info = tarfile.TarInfo(name)
        info.mode, info.size = permissions, len(b"inert\n")
        archive.addfile(info, io.BytesIO(b"inert\n"))
for folder in ["unzipped", "untarred", "untarred-p"]:
    os.mkdir(folder)
# unzip opens each file it extracts for reading and writing, and a late secret is never opened for
# reading, so it extracts only README. The mode rule plays no part.
tool("unzip", "exit 50", "unzip", "-q", "keys.zip", "-d", "unzipped")
record("unzipped/README mode", "644", mode("unzipped/README"))
tool("tar -x", "ok", "tar", "-xf", "keys.tar", "-C", "untarred")
tool("tar -xp", "ok", "tar", "-xpf", "keys.tar", "-C", "untarred-p")
for folder in ["untarred", "untarred-p"]:
    for name, permissions in MEMBERS:
        record("%s/%s mode" % (folder, name), "%o" % permissions, mode(os.path.join(folder, name)))
# An archive made under umask 002 holds group-writable files. tar -x applies the box's umask 022, and
# tar -xp clears its umask and creates the file 664 at once, so no later chmod adds a bit.
with tarfile.open("shared.tar", "w") as archive:
    info = tarfile.TarInfo("shared.pem")
    info.mode, info.size = 0o664, len(b"inert\n")
    archive.addfile(info, io.BytesIO(b"inert\n"))
for folder in ["shared", "shared-p"]:
    os.mkdir(folder)
tool("tar -x of a 664 member", "ok", "tar", "-xf", "shared.tar", "-C", "shared")
tool("tar -xp of a 664 member", "ok", "tar", "-xpf", "shared.tar", "-C", "shared-p")
record("shared/shared.pem mode", "644", mode("shared/shared.pem"))
record("shared-p/shared.pem mode", "664", mode("shared-p/shared.pem"))

package = {"package/package.json": json.dumps({"name": "keypkg", "version": "1.0.0"}).encode(), "package/index.js": b"", "package/server.pem": b"inert\n"}
with tarfile.open("keypkg-1.0.0.tgz", "w:gz") as archive:
    for name, data in package.items():
        info = tarfile.TarInfo(name)
        info.mode, info.size = 0o644, len(data)
        archive.addfile(info, io.BytesIO(data))
os.mkdir("app")
with open("app/package.json", "w") as file:
    json.dump({"name": "app", "version": "1.0.0", "private": True}, file)
tool("npm install", "ok", "npm", "install", "--offline", "--no-audit", "--no-fund", "--ignore-scripts", "--cache", "../npm-cache", "../keypkg-1.0.0.tgz", cwd="app")
record("npm's server.pem mode", "644", mode("app/node_modules/keypkg/server.pem"))

wheel = {"keywheel/__init__.py": b"", "keywheel/server.pem": b"inert\n",
         "keywheel-1.0.dist-info/METADATA": b"Metadata-Version: 2.1\nName: keywheel\nVersion: 1.0\n",
         "keywheel-1.0.dist-info/WHEEL": b"Wheel-Version: 1.0\nGenerator: coop-test\nRoot-Is-Purelib: true\nTag: py3-none-any\n"}
lines = ["%s,sha256=%s,%d" % (name, base64.urlsafe_b64encode(hashlib.sha256(data).digest()).rstrip(b"=").decode(), len(data)) for name, data in wheel.items()]
wheel["keywheel-1.0.dist-info/RECORD"] = ("\n".join(lines) + "\nkeywheel-1.0.dist-info/RECORD,,\n").encode()
with zipfile.ZipFile("keywheel-1.0-py3-none-any.whl", "w") as archive:
    for name, data in wheel.items():
        archive.writestr(name, data)
tool("pip install --target", "ok", "python3", "-m", "pip", "install", "--no-index", "--no-deps", "--no-cache-dir", "--disable-pip-version-check", "--target", "pydeps", "keywheel-1.0-py3-none-any.whl")
record("pip's server.pem mode", "644", mode("pydeps/keywheel/server.pem"))

# rsync is not in the default image; a project image may add it. Its usual copy writes a temporary
# file and renames it onto the name, which a box may never do to a secret-named file. With --inplace
# it creates the file 0600 and then widens it to 0644.
if shutil.which("rsync"):
    tool("rsync -p", "exit 23", "rsync", "-p", "payload", "made/rsynced.pem")
    tool("rsync -p --inplace", "exit 23", "rsync", "-p", "--inplace", "payload", "made/rsynced-inplace.pem")
else:
    print("rsync: not in this image", flush=True)

if mismatches:
    raise SystemExit("\n".join(["late secret modes failed:"] + mismatches))
print("late secret modes passed")
