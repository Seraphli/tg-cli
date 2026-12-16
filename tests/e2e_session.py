"""Copy only the dedicated test bot's verified authorization across isolated runs."""
import json
import os
from pathlib import Path
import re
import stat
import sys
import tempfile

def private_dir(path):
    if path.resolve() != path or not path.is_dir() or path.stat().st_uid != os.getuid():
        raise ValueError
    path.chmod(0o700)

def read(path):
    info = path.lstat()
    if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1 or info.st_uid != os.getuid():
        raise ValueError
    with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW), "rb") as file:
        if path.name == "session.json":
            os.fchmod(file.fileno(), 0o600)
        return file.read()

def session(root, bot):
    for name in ("mtproto", bot):
        root = root / name
        root.mkdir(mode=0o700, exist_ok=True)
        private_dir(root)
    path = root / "session.json"
    if os.path.lexists(path) and not stat.S_ISREG(path.lstat().st_mode):
        raise ValueError
    return path

def copy(action, run):
    shared = Path.home() / ".tg-cli-test"
    if action not in ("restore", "save") or Path("/tmp") not in run.parents or run == shared:
        raise ValueError
    private_dir(run)
    private_dir(shared)
    token = json.loads(read(shared / "credentials.json"))["botToken"]
    bot, _, secret = token.partition(":")
    if not secret or not re.fullmatch("[1-9][0-9]{0,18}", bot) or int(bot) >= 2**63:
        raise ValueError
    local = run / "credentials.json"
    if os.path.lexists(local) and json.loads(read(local))["botToken"] != token:
        raise ValueError
    source, target = session(shared, bot), session(run, bot)
    if action == "save":
        source, target = target, source
    if action == "restore" and not os.path.lexists(source):
        return
    data = read(source)
    if not data:
        raise ValueError
    if os.path.lexists(target) and read(target) == data:
        return
    fd, name = tempfile.mkstemp(dir=target.parent)
    try:
        with os.fdopen(fd, "wb") as tmp:
            tmp.write(data)
        os.replace(name, target)
    finally:
        Path(name).unlink(missing_ok=True)


if __name__ == "__main__":
    try:
        copy(sys.argv[1], Path(sys.argv[2]))
    except (OSError, ValueError, RuntimeError, AttributeError, KeyError, TypeError):
        sys.exit("Invalid or inaccessible test bot authorization")
