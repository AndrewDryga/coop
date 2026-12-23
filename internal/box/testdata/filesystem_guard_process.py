import ctypes
import errno
import os
import platform

CONTROL = "/.coop-fs"

# The guard checks its manifest and then becomes the workload. Nothing of it stays in the box as a
# process the workload could signal, trace or read.
seen = []
for name in os.listdir("/proc"):
    if not name.isdigit():
        continue
    try:
        exe = os.readlink(f"/proc/{name}/exe")
        with open(f"/proc/{name}/cmdline", "rb") as file:
            argv = file.read().split(b"\0")
    except OSError:
        continue
    seen.append((name, exe))
    assert not exe.startswith(CONTROL + "/"), ("a guard process is still running", name, exe)
    assert not argv[0].decode(errors="replace").startswith(CONTROL + "/"), ("a guard process is still running", name, argv)
assert any(name == "1" for name, _ in seen), seen
assert any(name == str(os.getpid()) for name, _ in seen), seen

# What the guard was started from is read-only to the workload.
for target in (CONTROL + "/guard", CONTROL + "/manifest.json", CONTROL + "/planted"):
    try:
        with open(target, "ab"):
            pass
    except OSError as error:
        assert error.errno in (errno.EROFS, errno.EACCES, errno.EPERM), (target, error)
    else:
        raise AssertionError(f"{target} is writable from the box")

# The rules live in the kernel and outlast the guard: a protected write is still refused.
try:
    with open(".git/config", "ab"):
        pass
except OSError as error:
    assert error.errno == errno.EACCES, error
else:
    raise AssertionError(".git/config is writable after the guard became the workload")

# The workload cannot reach the kernel's policy objects: bpf(2) is refused.
numbers = {"x86_64": 321, "aarch64": 280}
libc = ctypes.CDLL(None, use_errno=True)
attr = ctypes.create_string_buffer(64)
BPF_PROG_GET_NEXT_ID = 11
result = libc.syscall(numbers[platform.machine()], BPF_PROG_GET_NEXT_ID, attr, len(attr))
assert result == -1 and ctypes.get_errno() in (errno.EPERM, errno.EACCES), (result, ctypes.get_errno())
print("processes in the box:", sorted(seen))
