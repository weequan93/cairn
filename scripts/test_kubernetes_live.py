#!/usr/bin/env python3
"""Run a bounded live smoke test for the Cairn Kubernetes agent chart.

This script deliberately requires an operator-provided kube context and endpoint.
It never invents cluster evidence and cleans up only resources it created unless
--keep is supplied.
"""
from __future__ import annotations

import argparse
import json
import os
import shutil
import subprocess
import sys
import time
import uuid
from urllib.parse import urlparse
from pathlib import Path
from typing import Any


ROOT = Path(__file__).resolve().parents[1]
CHART = ROOT / "deploy" / "cairn-agent"


def valid_endpoint(value: str) -> bool:
    parsed = urlparse(value)
    return (parsed.scheme == "https" and bool(parsed.netloc)
            and parsed.path in ("", "/") and not parsed.query and not parsed.fragment)


def run(cmd: list[str], *, timeout: int = 120, check: bool = True) -> subprocess.CompletedProcess[str]:
    print("$", " ".join(cmd), flush=True)
    return subprocess.run(cmd, text=True, capture_output=True, timeout=timeout, check=check)


def output(cmd: list[str], *, timeout: int = 120) -> str:
    result = run(cmd, timeout=timeout)
    return result.stdout.strip()


def selected_context(k: list[str], requested: str | None) -> str:
    """Return the context kubectl will actually use, including --context overrides."""
    if requested:
        return requested
    return output(k + ["config", "current-context"], timeout=15)


def ready_replacement(k: list[str], namespace: str, selector: str, victim: str, deadline: float) -> tuple[list[str], str | None]:
    """Poll until a new Ready pod exists, returning names and any fatal reason."""
    while time.monotonic() < deadline:
        pods = json.loads(output(k + ["get", "pods", "-n", namespace, "-l", selector, "-o", "json"], timeout=30))
        ready: list[str] = []
        for pod in pods.get("items", []):
            name = pod["metadata"]["name"]
            if name == victim or pod["metadata"].get("deletionTimestamp"):
                continue
            for container in pod.get("status", {}).get("containerStatuses", []):
                reason = container.get("state", {}).get("waiting", {}).get("reason", "")
                if reason in {"CrashLoopBackOff", "CreateContainerConfigError", "CreateContainerError", "ImagePullBackOff"}:
                    return [], f"replacement pod {name} is unhealthy: {reason}"
            conditions = {item["type"]: item["status"] for item in pod.get("status", {}).get("conditions", [])}
            if conditions.get("Ready") == "True":
                ready.append(name)
        if ready:
            return ready, None
        time.sleep(2)
    return [], None


def fail(message: str) -> int:
    print(f"FAIL kubernetes live smoke: {message}", file=sys.stderr)
    return 2


def parse_args() -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--namespace", default=f"cairn-live-{uuid.uuid4().hex[:8]}")
    parser.add_argument("--release", default="cairn-agent-live")
    parser.add_argument("--endpoint", default=os.environ.get("CAIRN_K8S_ENDPOINT"))
    parser.add_argument("--service", default=os.environ.get("CAIRN_K8S_SERVICE", "kubernetes-live-smoke"))
    parser.add_argument("--existing-secret", default=os.environ.get("CAIRN_K8S_SECRET"))
    parser.add_argument("--secret-key", default=os.environ.get("CAIRN_K8S_SECRET_KEY", "token"))
    parser.add_argument("--context", default=os.environ.get("KUBE_CONTEXT"))
    parser.add_argument("--timeout", type=int, default=180)
    parser.add_argument("--keep", action="store_true", help="keep the namespace and release for inspection")
    parser.add_argument("--skip-restart", action="store_true", help="only check rollout and node architecture")
    return parser.parse_args()


def kubectl_base(args: argparse.Namespace) -> list[str]:
    cmd = ["kubectl"]
    if args.context:
        cmd += ["--context", args.context]
    return cmd


def main() -> int:
    args = parse_args()
    kubectl = shutil.which("kubectl")
    helm = shutil.which("helm") or (ROOT / ".tools" / "bin" / "helm")
    if not kubectl:
        return fail("kubectl is not installed or not on PATH")
    if not Path(helm).exists():
        return fail("helm is not installed or not on PATH")
    missing = [name for name, value in (("--endpoint", args.endpoint), ("--existing-secret", args.existing_secret)) if not value]
    if missing:
        return fail(f"missing required values {', '.join(missing)}")
    if not valid_endpoint(args.endpoint):
        return fail("--endpoint must be an HTTPS origin without a path, query or fragment")

    k = kubectl_base(args)
    try:
        context = selected_context(k, args.context)
        cluster = output(k + ["cluster-info"], timeout=20)
    except (subprocess.CalledProcessError, subprocess.TimeoutExpired) as exc:
        detail = getattr(exc, "stderr", "") or str(exc)
        return fail(f"no reachable Kubernetes context. Configure KUBECONFIG or KUBE_CONTEXT. {detail.strip()}")

    created_namespace = False
    release_attempted = False
    result: dict[str, Any] = {"context": context, "namespace": args.namespace, "release": args.release}
    try:
        ns_check = run(k + ["get", "namespace", args.namespace], check=False)
        if ns_check.returncode != 0:
            run(k + ["create", "namespace", args.namespace])
            created_namespace = True
        secret_check = run(k + ["get", "secret", args.existing_secret, "-n", args.namespace], check=False)
        if secret_check.returncode != 0:
            return fail(f"secret {args.existing_secret!r} does not exist in namespace {args.namespace!r}")
        secret_json = json.loads(output(k + ["get", "secret", args.existing_secret, "-n", args.namespace, "-o", "json"]))
        if args.secret_key not in secret_json.get("data", {}):
            return fail(f"secret {args.existing_secret!r} has no key {args.secret_key!r}")
        existing_release = run([str(helm), "status", args.release, "--namespace", args.namespace], check=False)
        if existing_release.returncode == 0:
            return fail(f"release {args.release!r} already exists in namespace {args.namespace!r}. Choose a fresh --release")
        values = [
            f"endpoint={args.endpoint}",
            f"service={args.service}",
            f"existingSecret={args.existing_secret}",
            f"secretKey={args.secret_key}",
            "bufferType=disk",
        ]
        release_attempted = True
        run([str(helm), "upgrade", "--install", args.release, str(CHART), "--namespace", args.namespace,
             "--create-namespace", "--wait", "--timeout", f"{args.timeout}s", *sum((["--set-string", value] for value in values), [])])
        ds = output(k + ["get", "daemonset", "-n", args.namespace, "-l", "app.kubernetes.io/instance=" + args.release, "-o", "json"])
        daemon = json.loads(ds)
        daemon_name = daemon["metadata"]["name"]
        desired = daemon["status"].get("desiredNumberScheduled", 0)
        ready = daemon["status"].get("numberReady", 0)
        if desired < 1 or ready != desired:
            return fail(f"DaemonSet is not Ready ({ready}/{desired})")
        nodes = json.loads(output(k + ["get", "nodes", "-o", "json"]))
        result["node_architectures"] = sorted({n.get("metadata", {}).get("labels", {}).get("kubernetes.io/arch", "unknown") for n in nodes.get("items", [])})
        pods = json.loads(output(k + ["get", "pods", "-n", args.namespace, "-l", "app.kubernetes.io/instance=" + args.release, "-o", "json"]))
        pod_names = [p["metadata"]["name"] for p in pods.get("items", [])]
        result["pods_before"] = pod_names
        if not pod_names:
            return fail("no agent pods were scheduled")
        if not args.skip_restart:
            victim = pod_names[0]
            run(k + ["delete", "pod", victim, "-n", args.namespace, "--wait=false"])
            run(k + ["rollout", "status", "daemonset", daemon_name, "-n", args.namespace, "--timeout", f"{args.timeout}s"])
            replacement_pods, unhealthy = ready_replacement(
                k, args.namespace, "app.kubernetes.io/instance=" + args.release, victim,
                time.monotonic() + args.timeout,
            )
            if unhealthy:
                return fail(unhealthy)
            result["pods_after"] = replacement_pods
            if not replacement_pods:
                return fail("no Ready replacement pod became visible after restart")
            result["restarted_pod"] = victim
        result["cluster_info"] = cluster
        print(json.dumps({"status": "passed", **result}, indent=2, sort_keys=True))
        return 0
    except (subprocess.CalledProcessError, subprocess.TimeoutExpired, json.JSONDecodeError) as exc:
        detail = getattr(exc, "stderr", "") or str(exc)
        return fail(detail.strip())
    finally:
        if not args.keep and release_attempted:
            # Helm has no delete subcommand in older versions, so use uninstall.
            run([str(helm), "uninstall", args.release, "--namespace", args.namespace], check=False)
            if created_namespace:
                run(k + ["delete", "namespace", args.namespace, "--wait=false"], check=False)


if __name__ == "__main__":
    raise SystemExit(main())
