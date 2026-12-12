import ctypes
import errno
import mmap
import os
import subprocess

libc = ctypes.CDLL(None, use_errno=True)
libc.mprotect.argtypes = [ctypes.c_void_p, ctypes.c_size_t, ctypes.c_int]
libc.renameat2.argtypes = [ctypes.c_int, ctypes.c_char_p, ctypes.c_int, ctypes.c_char_p, ctypes.c_uint]


# APFS folds case and normalizes Unicode, so .ENV and CAFE\u0301 name the hidden .env and Café; ext4
# and xfs do not, and those spellings are other, absent files. A hidden file stats, so this tells.
FOLDS = os.path.lexists(".ENV")
ALIASES = {".ENV", "PRIVATE", "PRIVATE/KEY", "CAFE\u0301"}


def spellings(names):
    return [name for name in names if FOLDS or name not in ALIASES]


def denied(call, *args, code=errno.EACCES):
    try:
        call(*args)
    except OSError as error:
        assert error.errno == code, (call, args, error)
    else:
        raise AssertionError((call, args, "was allowed"))


for name in spellings([".env", ".ENV", "a-secret-alias", "private/key", "PRIVATE/KEY", "Café", "CAFE\u0301", "hidden-link.pem"]):
    denied(open, name)
    # A hidden file that is not a directory reads as having no xattrs, so ls -l stays quiet. The
    # lookups below must never return a value; anything under a hidden directory is still denied.
    hidden_file = name in [".env", ".ENV", "a-secret-alias", "Café", "CAFE\u0301"]
    denied(os.listxattr, name, code=errno.EOPNOTSUPP if hidden_file else errno.EACCES)
    denied(os.getxattr, name, "user.coop", code=errno.ENODATA if hidden_file else errno.EACCES)
    denied(os.unlink, name)
    denied(os.rename, name, "moved-secret")
    denied(os.link, name, "linked-secret")
    denied(os.chmod, name, 0o600)
    denied(os.utime, name)
denied(os.readlink, "hidden-link.pem")

# Stat of a hidden file succeeds, as tools that stat every listed name need. Bytes stay denied above,
# following a hidden link stays denied, and a hidden directory keeps itself and its contents.
for name, size in [(n, z) for n, z in [(".env", 13), (".ENV", 13), ("a-secret-alias", 13), ("Café", 21), ("CAFE\u0301", 21)] if n in spellings([n])]:
    assert os.stat(name).st_size == size, name
assert os.lstat("hidden-link.pem").st_size == len("missing.pem")
# ls -l asks for xattrs and ACLs of each name; it must stay quiet and exit 0 beside hidden files.
listed = subprocess.run(["ls", "-l", ".env", "a-secret-alias", "Café", "public"], capture_output=True, text=True)
assert listed.returncode == 0 and listed.stderr == "", (listed.returncode, listed.stderr)
for name in spellings(["hidden-link.pem", "private", "PRIVATE", "private/key", "PRIVATE/KEY"]):
    denied(os.stat, name)
for name in ["private", "private/key"]:
    denied(os.lstat, name)
denied(os.rename, "private", "moved-private")
denied(os.rename, "public", ".env")
denied(os.link, "public", "private/new")
denied(os.symlink, "public", "private/new")
denied(os.mkdir, "private/new")
for source, target in [(b".env", b"public"), (b"public", b".env")]:
    assert libc.renameat2(-100, source, -100, target, 2) == -1
    assert ctypes.get_errno() == errno.EACCES

# The policy remains readable. Private writable mappings change only memory.
with open(".coopignore", "rb") as file:
    before = file.read()
    view = mmap.mmap(file.fileno(), 0, flags=mmap.MAP_PRIVATE, prot=mmap.PROT_READ | mmap.PROT_WRITE)
    buffer = (ctypes.c_char * len(view)).from_buffer(view)
    address = ctypes.addressof(buffer)
    assert libc.mprotect(address, len(view), mmap.PROT_READ) == 0
    assert libc.mprotect(address, len(view), mmap.PROT_READ | mmap.PROT_WRITE) == 0
    view[0:1] = b"X"
    del buffer
    view.close()
    file.seek(0)
    assert file.read() == before
for name in [".coopignore", "policy-alias"]:
    denied(open, name, "w")
    denied(os.unlink, name)
    denied(os.rename, name, "moved-policy")
    denied(os.link, name, "new-policy-alias")
    denied(os.chmod, name, 0o600)
    denied(os.utime, name)
    denied(os.setxattr, name, "user.coop", b"x")
    denied(os.removexattr, name, "user.coop")

# Ordinary public hardlinks, atomic replacements, and directory moves work.
os.link("public", "public-link")
assert open("public-link").read() == "public fixture"
with open("public-next", "w") as file:
    file.write("edited")
os.replace("public-next", "public")
assert open("public-link").read() == "public fixture"
assert open("public").read() == "edited"
assert libc.renameat2(-100, b"public", -100, b"public-link", 2) == 0
os.mkdir("public-dir")
os.rename("public-dir", "public-moved")
print("case, Unicode, stat, metadata, mutation, private mappings and public workflows passed")

# A PATH search passes over a hidden folder. execvp and Node's spawn move past a folder that answers
# EACCES or "not found", but EPERM stops them at the hidden tool.
search = dict(os.environ, PATH=os.path.abspath("private/bin") + ":" + os.path.abspath("bin") + ":" + os.environ["PATH"])
found = [subprocess.run(command, env=search, capture_output=True, text=True) for command in [["env", "tool"], ["node", "-e", "process.stdout.write(require('child_process').execFileSync('tool'))"]]]
assert all((run.returncode, run.stdout) == (0, "public tool\n") for run in found), [(run.args, run.returncode, run.stdout, run.stderr[-300:]) for run in found]

# A hidden tracked file is unreadable, not missing, so Git never takes it for a deletion. (git add -A
# stops at the unreadable .env; the status lines are what a "not found" answer would turn into D.)
status = subprocess.run(["git", "status", "--porcelain"], capture_output=True, text=True)
subprocess.run(["git", "add", "-A"], capture_output=True)
staged = subprocess.run(["git", "diff", "--cached", "--name-status"], capture_output=True, text=True)
deleted = [line for line in status.stdout.splitlines() + staged.stdout.splitlines() if "D" in line[:2]]
assert status.returncode == 0 and "private/key" in status.stderr and not deleted, (status.stdout, status.stderr, staged.stdout)
print("PATH search and Git passed")
