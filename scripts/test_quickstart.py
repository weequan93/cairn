"""Check first-run behavior, the README curl example and a local backup in isolation."""

from contextlib import contextmanager
from http.cookiejar import CookieJar
import json
import os
from pathlib import Path
import re
import sqlite3
import stat
import subprocess
import sys
from tempfile import TemporaryDirectory
import time
from urllib.request import HTTPCookieProcessor, ProxyHandler, Request, build_opener

ROOT = Path(__file__).resolve().parents[1]


def check_console_assets(base):
    """Compare the running executable's UI with the files in this checkout."""
    opener = build_opener(ProxyHandler({}))
    console, shared = ROOT / "console", ROOT / "site/assets"
    types = {
        ".js": {"text/javascript", "application/javascript"}, ".html": {"text/html"},
        ".svg": {"image/svg+xml"}, ".css": {"text/css"}, ".woff2": {"font/woff2"},
    }
    files = {p.relative_to(console).as_posix(): p for p in console.rglob("*") if p.suffix in types}
    files.update({name: shared / "css" / name for name in ("tokens.css", "app.css", "styles.css", "docs.css")})
    files["main.js"] = shared / "js/main.js"
    files["css/fonts.css"] = shared / "css/fonts.css"
    for name in ("inter.woff2", "jetbrains-mono.woff2"):
        files["fonts/" + name] = shared / "fonts" / name
    for route, path in files.items():
        with opener.open(base + "/console/" + route, timeout=5) as response:
            assert response.headers.get_content_type() in types[path.suffix], (route, response.headers.get_content_type())
            assert "default-src 'self'" in response.headers.get("Content-Security-Policy", ""), route
            assert response.read() == path.read_bytes(), f"stale embedded file {route}"
    print(f"PASS {len(files)} embedded UI files, fonts and offline guides")


@contextmanager
def launch(binary, cwd, env, *args):
    with subprocess.Popen([binary, *args, "-port", "0"], cwd=cwd, env=env,
                          text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE) as process:
        try:
            first = process.stdout.readline()
            info = json.loads(first) if first else {"msg": process.stderr.read()}
            assert info.get("address", "").startswith("127.0.0.1:"), info.get("msg")
            base = "http://" + info["address"]
            assert info["console"] == base + "/console/"
            private = Path(info["admin_password_file"])
            if not private.is_absolute():
                private = cwd / private
            assert private.resolve() == Path(info["data"]).resolve() / "admin.password"
            assert stat.S_IMODE(private.stat().st_mode) == 0o600
            password = private.read_text().strip()
            assert len(password) >= 20
            opener = build_opener(ProxyHandler({}), HTTPCookieProcessor(CookieJar()))
            csrf = ""

            def api(path, body=None):
                headers = {"Content-Type": "application/json"}
                if csrf:
                    headers["X-Cairn-CSRF"] = csrf
                payload = json.dumps(body).encode() if body is not None else None
                req = Request(base + path, data=payload, headers=headers)
                with opener.open(req, timeout=10) as response:
                    return json.load(response)

            assert api("/readyz")["ok"]
            with opener.open(base + "/", timeout=5) as response:
                assert response.url == info["console"] and b"/console/shell.js" in response.read()
            csrf = api("/api/v1/login", {"username": "admin", "password": password})["csrf"]
            yield base, api, password
        finally:
            if process.poll() is None:
                process.terminate()
                process.wait(timeout=30)
            if process.returncode:
                error = process.stderr.read().strip()
                raise RuntimeError(f"unexpected exit {process.returncode}: {error or info}")


def examples(base, cwd, env, write, read, *, duplicate, guide=ROOT / "README.md"):
    # Execute the two documented commands against this private process only.
    markdown = guide.read_text().split("## Send and read logs\n", 1)[1]
    commands = re.search(r"```sh\n(.+?)\n```", markdown, re.S)[1]
    assert commands.count("http://127.0.0.1:4318/") == 2
    result = subprocess.run(["sh", "-eu"], input=commands.replace("http://127.0.0.1:4318", base),
                            cwd=cwd, text=True, capture_output=True, timeout=15,
                            env=dict(env, CAIRN_WRITE_TOKEN=write, CAIRN_READ_TOKEN=read))
    if result.returncode:
        raise RuntimeError(result.stderr)
    decoder = json.JSONDecoder()
    ack, pos = decoder.raw_decode(result.stdout)
    data = json.loads(result.stdout[pos:])
    assert ack["rejected"] == 0 and ack["accepted"] == int(not duplicate)
    assert ack["duplicates"] == int(duplicate)
    rows = data["rows"]
    assert len(rows) == 1 and rows[0][1:] == ["payments", "order lookup failed", "demo-7"]


def check_maintenance(prefix, empty, cwd, env):
    result = subprocess.run([*prefix, "help", "verify"], cwd=cwd, env=env,
                            capture_output=True, text=True, timeout=30, check=True)
    assert "Options for verify" in result.stderr and "-data" in result.stderr
    assert " -out " not in result.stderr.split("Options for verify")[-1]
    for command in ("verify", "backup", "compact"):
        result = subprocess.run([*prefix, command, "-allow-http", "-data", empty], cwd=cwd,
                                env=env, text=True, capture_output=True, timeout=30)
        assert result.returncode != 0 and "no Cairn catalog" in result.stdout, command


def main(binary):
    with TemporaryDirectory(prefix="cairn-quickstart-") as tmp:
        cwd = Path(tmp).resolve()
        env = {"HOME": str(cwd), "PATH": os.environ["PATH"], "NO_PROXY": "*"}
        config = binary.parent / "deploy/config.example.json"
        if not config.exists():
            config = ROOT / "deploy/config.example.json"

        guide = config.parents[1] / "README.md"

        def offline(*args):
            return subprocess.check_output([binary, *args], text=True, cwd=cwd, env=env, timeout=40)

        empty = cwd / "unrelated"
        empty.mkdir()
        check_maintenance([binary], empty, cwd, env)
        assert not list(empty.iterdir())
        unrelated = empty / "catalog.sqlite"
        db = sqlite3.connect(unrelated)
        try:
            db.executescript("CREATE TABLE other(value TEXT); PRAGMA user_version=5;")
        finally:
            db.close()
        original = unrelated.read_bytes()
        result = subprocess.run([binary, "verify", "-data", empty], cwd=cwd, env=env,
                                text=True, capture_output=True, timeout=30)
        assert result.returncode != 0 and "unrecognized Cairn catalog" in result.stdout
        assert list(empty.iterdir()) == [unrelated] and unrelated.read_bytes() == original
        print("PASS CLI help and maintenance guards for empty and unrelated directories")
        start = time.monotonic()
        with launch(binary, cwd, env) as (base, api, password):
            check_console_assets(base)
            write = api("/api/v1/sources", {"scenario": "http", "service": "payments",
                                           "name": "Payments", "env": "local"})["token"]
            read = api("/api/v1/keys", {"type": "ai_read", "name": "Inspector", "services": ["payments"],
                                        "since_days": 7, "rate_limit": 60})["secret"]
            examples(base, cwd, env, write, read, duplicate=False, guide=guide)
            print(f"PASS fresh admin, source, scoped key, README write and query in {time.monotonic() - start:.2f}s (automated)")
        with launch(binary, cwd, env, "serve", "-config", config) as (base, api, same):
            assert same == password
            examples(base, cwd, env, write, read, duplicate=True, guide=guide)
        assert json.loads(offline("verify"))["events"] == 1
        offline("backup", "-out", "backup-01")
        assert not (cwd / "backup-01/admin.password").exists()
        offline("compact", "-data", "backup-01")
        assert json.loads(offline("verify", "-data", "backup-01"))["events"] == 1
        with launch(binary, cwd, env, "-data", "backup-01") as (base, api, regenerated):
            assert regenerated != password
            examples(base, cwd, env, write, read, duplicate=True, guide=guide)
            assert api("/api/v1/sources")["items"][0]["per24h"] == 1
        print("PASS config restart, deduplication, local backup, compact, verify and recovered key scopes")


if __name__ == "__main__":
    main(Path(sys.argv[1]).resolve() if len(sys.argv) > 1 else ROOT / "cairn")
