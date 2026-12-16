"""Build an isolated binary containing the test control endpoints."""
import argparse
import json
from pathlib import Path
import subprocess
import tempfile

ROOT = Path(__file__).resolve().parents[1]


def replace_once(source, old, new):
    if source.count(old) != 1:
        raise ValueError(f"expected one occurrence of {old!r}")
    return source.replace(old, new)


def build(binary, rig=False, mutation=None):
    binary = Path(binary).resolve()
    if not binary.is_relative_to("/tmp") or binary.parent == Path("/tmp"):
        raise ValueError("use a private directory under /tmp")
    binary.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=binary.parent) as temp:
        directory = Path(temp)
        overlay = {}

        def add(path, target):
            key = str(path.resolve())
            if key in overlay:
                raise ValueError(f"overlay collision at {key}")
            overlay[key] = str(target.resolve()) if target else ""

        api = ROOT / "cmd/api"
        virtual = api / "e2e_control.go"
        if virtual.exists():
            raise ValueError("test control would shadow a source file")
        add(virtual, api / "test_callback_test.go")
        register = api / "register.go"
        marker = "registerAt(mux, bs)"
        source = replace_once(register.read_text(), marker, marker + "\n\tRegisterTestEndpoints(mux, bs)")
        if source.count("RegisterTestEndpoints(") != 1:
            raise ValueError("repeated endpoint registration")
        (directory / register.name).write_text(source)
        add(register, directory / register.name)
        if rig:
            bot = ROOT / "cmd/bot.go"
            source = replace_once(bot.read_text(), 'gotd "github.com/gotd/td/telegram"',
                                  '"github.com/Seraphli/tg-cli/internal/tgfake"')
            start = source.index("err := telegram.Run(")
            end = source.index("if err != nil && ctx.Err() == nil", start)
            source = source[:start] + """b, server, err := tgfake.Offline(ctx, config.GetConfigDir())
            if err == nil {
                defer b.ClosePending()
                server.Delay = 3 * time.Second
                err = runBotBusiness(ctx, b, watch, creds, port, startTime)
            }
            """ + source[end:]
            (directory / bot.name).write_text(source)
            add(bot, directory / bot.name)
        if mutation:
            for path, target in json.loads(Path(mutation).read_text())["Replace"].items():
                add(ROOT / path, ROOT / target if target else None)
        manifest = directory / "overlay.json"
        manifest.write_text(json.dumps({"Replace": overlay}))
        subprocess.run(["go", "build", f"-overlay={manifest}", "-o", binary, "."], cwd=ROOT, check=True)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary")
    parser.add_argument("--mutation")
    parser.add_argument("--rig", action="store_true")
    build(**vars(parser.parse_args()))
