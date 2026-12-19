"""Loopback-only Ollama service for trace investigations and local incident drills."""
from contextlib import contextmanager
import json
import os
from pathlib import Path
import re
import socket
import subprocess
import tempfile
import time
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler, ProxyHandler, build_opener


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def local_http():
    """Keep local test traffic and test credentials off proxies and redirects."""
    return build_opener(ProxyHandler({}), NoRedirect())


def loopback_url(value, service="Ollama"):
    url = urlsplit(value)
    if (url.scheme != "http" or url.hostname not in ("127.0.0.1", "::1") or not url.port
            or url.username is not None or url.path not in ("", "/") or url.query or url.fragment):
        raise ValueError(f"Use a loopback {service} HTTP address with an explicit port.")
    # Rebuild the origin from validated components only.
    host = "[::1]" if url.hostname == "::1" else "127.0.0.1"
    return f"http://{host}:{url.port}"


def check_model(tags, model):
    if not isinstance(tags, dict) or not isinstance(tags.get("models"), list):
        raise ValueError("Invalid model list from the local Ollama service.")
    tag = model if ":" in model.rsplit("/", 1)[-1] else model + ":latest"
    for entry in tags.get("models", []):
        if isinstance(entry, dict) and entry.get("name") in (model, tag):
            if any(entry.get(field) for field in ("remote_host", "remote_model", "remote_name")):
                raise ValueError("Select a model installed locally, without cloud routing.")
            return
    raise ValueError(f"{model} is missing from the local cache. Set CAIRN_TEST_LOCAL_MODEL to an installed model.")


def get_tags(url):
    with local_http().open(url + "/api/tags", timeout=3) as reply:
        return json.load(reply)


def test_endpoint(model):
    return local_model(model, os.getenv("CAIRN_TEST_LOCAL_ENDPOINT"), "CAIRN_TEST_LOCAL_ENDPOINT")


@contextmanager
def local_model(model, endpoint=None, setting="CAIRN_LOCAL_ENDPOINT"):
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}", model) or "cloud" in model.lower():
        raise ValueError("Select an installed local Ollama model.")
    tools = Path(__file__).resolve().parents[1] / ".tools"
    executable = tools / "ollama-bin/ollama"
    models = tools / "ollama-home/models"
    if endpoint is not None or not executable.is_file() or not models.is_dir():
        url = loopback_url(endpoint if endpoint is not None else "http://127.0.0.1:11434")
        try:
            tags = get_tags(url)
        except (OSError, ValueError) as error:
            raise RuntimeError(f"No local Ollama service at {url}. Start Ollama or set {setting}.") from error
        check_model(tags, model)
        yield url
        return

    # A development checkout may contain an offline runtime and model cache.
    # Give tests their own listener and HOME, never install or prune models.
    with tempfile.TemporaryDirectory(prefix="cairn-ollama-") as home:
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            host = f"127.0.0.1:{sock.getsockname()[1]}"
        url = "http://" + host
        env = dict(PATH=os.environ.get("PATH", os.defpath), HOME=home, TMPDIR=home,
                   OLLAMA_HOST=host, OLLAMA_MODELS=str(models), OLLAMA_NO_CLOUD="1",
                   OLLAMA_NOPRUNE="1", OLLAMA_NUM_PARALLEL="1", OLLAMA_MAX_LOADED_MODELS="1")
        with subprocess.Popen([executable, "serve"], cwd=home, env=env,
                              stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL) as process:
            try:
                ready_by = time.monotonic() + 45
                while process.poll() is None and time.monotonic() < ready_by:
                    try:
                        tags = get_tags(url)
                        break
                    except OSError:
                        time.sleep(.2)
                else:
                    raise RuntimeError("Could not start the workspace Ollama service")
                check_model(tags, model)
                yield url
            finally:
                if process.poll() is None:
                    process.terminate()
                    try:
                        process.wait(timeout=20)
                    except subprocess.TimeoutExpired:
                        process.kill()
