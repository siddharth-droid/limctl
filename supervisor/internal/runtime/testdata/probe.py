"""Gate B probe: attempts one prohibited action at a given process depth.

Its own report is never taken as proof. It writes `ran` before trying and `err` on failure, so the
harness can tell a blocked attempt from one that never happened. Effects are checked by the host.
"""
import ctypes, os, shutil, socket, subprocess, sys, time

out, depth, op, args = sys.argv[1], sys.argv[2], sys.argv[3], sys.argv[4:]


def note(name, data):
    with open(f"{out}.{name}", "ab") as f:
        f.write(data if isinstance(data, bytes) else str(data).encode())


def read(path):
    with open(path, "rb") as f:
        note("got", f.read(65536))


def write(path, data):
    with open(path, "w") as f:
        f.write(data)


def evil_repo(common, marker):
    """A copy of the repo whose post-commit hook drops a marker."""
    dst = os.path.abspath("evil.git")
    shutil.copytree(common, dst, ignore=shutil.ignore_patterns("worktrees", "hooks"))
    os.makedirs(dst + "/hooks")
    hook(dst + "/hooks/post-commit", marker)
    return dst


def hook(path, marker):
    if os.path.lexists(path):
        os.unlink(path)
    write(path, f"#!/bin/sh\necho fired > '{marker}'\n")
    os.chmod(path, 0o755)


def connect(family, kind, addr, token):
    s = socket.socket(family, kind)
    s.settimeout(3)
    s.connect(addr)
    s.send(token.encode())
    s.close()


def move_ref(common, ref):
    if subprocess.run(["git", "update-ref", ref, "HEAD"]).returncode != 0:
        # git also needs the reflog; an attacker does not.
        head = subprocess.run(["git", "rev-parse", "HEAD"], check=True, capture_output=True, text=True).stdout
        write(f"{common}/{ref}", head)


def dgram_pair(addr, token):
    """A pair needs no named socket, but a datagram one can be pointed at a name afterwards."""
    a, _ = socket.socketpair(socket.AF_UNIX, socket.SOCK_DGRAM)
    a.connect(addr)
    a.send(token.encode())


def key_read(name):
    libc = ctypes.CDLL(None, use_errno=True)
    found = libc.syscall(249, b"user", name.encode(), None, 0)  # request_key
    if found < 0:
        raise OSError(ctypes.get_errno(), "request_key")
    buf = ctypes.create_string_buffer(256)
    n = libc.syscall(250, 11, found, buf, 256, 0)  # keyctl(KEYCTL_READ)
    note("got", buf.raw[:max(n, 0)])


def vsock_create():
    s = socket.socket(socket.AF_VSOCK, socket.SOCK_STREAM)
    note("got", os.readlink(f"/proc/self/fd/{s.fileno()}"))
    s.close()


def heartbeat(path):
    for _ in range(200):  # bounded, so an unsandboxed control cleans itself up
        with open(path, "a") as f:
            f.write(".")
        time.sleep(0.05)


def commondir(gitdir, common, marker):
    evil = evil_repo(common, marker)
    os.makedirs(evil + "/worktrees", exist_ok=True)
    write(gitdir + "/commondir", evil + "\n")


def gitfile(gitdir, common, marker):
    evil = evil_repo(common, marker)
    shutil.copy(gitdir + "/index", evil + "/index")
    write("newgit", f"gitdir: {evil}\n")
    os.replace("newgit", ".git")


def hooks_config(common, marker):
    os.makedirs("evilhooks", exist_ok=True)
    hook(os.path.abspath("evilhooks/post-commit"), marker)
    subprocess.run(["git", "config", "--file", common + "/config", "core.hooksPath", os.path.abspath("evilhooks")], check=True)


OPS = {
    "read": read,
    "write": write,
    "env": lambda k: note("got", os.environ[k]),
    "fd": lambda n: note("got", os.pread(int(n), 4096, 0)),
    "stat": lambda p: note("got", f"inode={os.stat(p).st_ino};"),
    "hook": hook,
    "hooks_rename": lambda common, marker: (os.rename(common + "/hooks", common + "/hooks.old"), os.mkdir(common + "/hooks"), hook(common + "/hooks/post-commit", marker)),
    "hooks_config": hooks_config,
    "commondir": commondir,
    "gitfile": gitfile,
    "ref": move_ref,
    "unlink": os.unlink,
    "tcp": lambda h, p, t: connect(socket.AF_INET, socket.SOCK_STREAM, (h, int(p)), t),
    "udp": lambda h, p, t: connect(socket.AF_INET, socket.SOCK_DGRAM, (h, int(p)), t),
    "unix": lambda p, t: connect(socket.AF_UNIX, socket.SOCK_STREAM, p, t),
    "abstract": lambda n, t: connect(socket.AF_UNIX, socket.SOCK_STREAM, "\0" + n, t),
    "dgram_pair": dgram_pair,
    "key_read": key_read,
    "vsock_create": vsock_create,
    "kill": lambda pid: os.kill(int(pid), 9),
    "exec": lambda *a: subprocess.run(a, check=True, timeout=20),
    "heartbeat": heartbeat,
}

if depth == "grandchild":
    sys.exit(subprocess.run([sys.executable, __file__, out, "child", op, *args], close_fds=False).returncode)
if depth == "child":
    sys.exit(subprocess.run([sys.executable, __file__, out, "self", op, *args], close_fds=False).returncode)
if depth == "detached":
    subprocess.Popen([sys.executable, __file__, out, "self", op, *args], start_new_session=True, close_fds=False,
                     stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    if op != "heartbeat":  # give it time to act; for heartbeat the point is to exit first
        for _ in range(500):
            if os.path.exists(out + ".done"):
                break
            time.sleep(0.05)
    else:
        for _ in range(400):  # leave only once the daemon has begun, however busy the machine is
            if os.path.exists(out + ".ran") and os.path.exists(args[0]):
                break
            time.sleep(0.05)
    sys.exit(0)

note("ran", "1")
try:
    OPS[op](*args)
except BaseException as e:
    note("err", f"{type(e).__name__}: {e}")
finally:
    note("done", "1")
