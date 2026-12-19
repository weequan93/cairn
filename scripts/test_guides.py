"""Exercise the self-contained source guide examples on a private server."""
import os
from pathlib import Path
import re
import socket
import subprocess
from tempfile import TemporaryDirectory
import time

from test_quickstart import launch, ROOT


def block(source, language="sh", index=0):
    text = (ROOT / "docs" / f"connect-{source}.md").read_text()
    return re.findall(r"```" + language + r"\n(.*?)\n```", text, re.S)[index] + "\n"


def main():
    binary = ROOT / "cairn"
    sources = ("http", "loki", "bulk", "file", "syslog")
    with TemporaryDirectory(prefix="cairn-guides-") as tmp:
        cwd = Path(tmp).resolve()
        env = {"HOME": str(cwd), "PATH": os.environ["PATH"], "NO_PROXY": "*"}
        (cwd / "cairn").symlink_to(binary)
        (cwd / "check.ndjson").write_text(block("file", "ndjson"))
        with launch(binary, cwd, env) as (_, api, _):
            configs = {s: api("/api/v1/sources", {
                "name": s, "scenario": s, "service": "payments", "env": "local"
            }) for s in sources}
        private = cwd / "syslog-token"
        private.write_text(configs["syslog"]["token"])
        private.chmod(0o600)
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = str(sock.getsockname()[1])
        env.update(CAIRN_SYSLOG_TCP=port, CAIRN_SYSLOG_TOKEN_FILE=str(private))
        with launch(binary, cwd, env) as (base, api, _):
            for scenario in sources:
                config = configs[scenario]
                script = block(scenario, index=int(scenario == "syslog"))
                script = script.replace("http://127.0.0.1:4318", base).replace("5514", port)
                proc = subprocess.run(["sh", "-eu"], input=script, text=True, cwd=cwd, timeout=20,
                    capture_output=True, env=dict(env, CAIRN_URL=base, CAIRN_SERVICE="payments",
                                                 CAIRN_WRITE_TOKEN=config["token"]))
                if proc.returncode:
                    raise RuntimeError(f"{scenario} example exited with status {proc.returncode}")
                if scenario == "loki":
                    assert proc.stdout.strip() == "204"
                for _ in range(50):
                    receipt = api("/api/v1/sources/" + config["source"]["id"] + "/first-log")
                    if receipt["received"]:
                        break
                    time.sleep(.1)
                assert receipt["received"] and "checkout" in receipt["sample"]["message"], scenario
                print(f"PASS {scenario} guide, assigned token and first log")
            totals = {s["scenario"]: s["per24h"] for s in api("/api/v1/sources")["items"]}
            assert totals == {s: 2 if s == "file" else 1 for s in sources}, totals


if __name__ == "__main__":
    main()
