#!/usr/bin/env python3
"""Shared Docker + Kind provisioning for the praktika Docker/Kind jobs
(bundle, compat-e2e, e2e).

Kind + kubectl are installed here (not baked into the go-env bundle) because
only the Docker/Kind jobs need them; Docker itself must be provided by the
runner image.
"""
import os
import re
import subprocess
import sys
from pathlib import Path

from praktika.result import Result
from praktika.utils import Utils

KIND_VERSION = "v0.33.0"
# Default node image of KIND_VERSION; bump both together.
K8S_LATEST = "v1.37.0"
INSTALL_DIR = "/usr/local/bin"
KIND_CONFIG = "ci/kind-cluster.config"
DEFAULT_CLUSTER = "kind"
CLICKHOUSE_IMAGES = (
    "clickhouse/clickhouse-keeper",
    "clickhouse/clickhouse-server",
)
DIAG_DIR = "failure-diagnostics"
DIAG_ARCHIVE = "failure-diagnostics.tgz"
# DockerHub pull-through cache endpoint (host:port). In-cluster containerd pulls
# of docker.io images are routed here so they hit the warm S3 cache instead of
# docker.io. Must match the DockerProxy dns_record:listen_port in
# ci/infrastructure/projects.py (_DOCKER_MIRROR_ENDPOINT).
DOCKER_MIRROR_ENDPOINT = "dockerhub-proxy.ci.internal:5000"


def sh(cmd, check=True, **kwargs):
    print(f"+ {cmd}", flush=True)
    return subprocess.run(cmd, shell=True, check=check, **kwargs)


def stage(results, name, func, *args, **kwargs):
    """Run a setup step, recording it as a timed praktika sub-result appended to
    ``results``, so the report shows where the pre-suite setup time goes (tool
    install, `kind create cluster`, image prepull) instead of one opaque bar.
    On failure, records a FAILed stage and re-raises so the caller's except path
    still collects diagnostics."""
    sw = Utils.Stopwatch()
    try:
        out = func(*args, **kwargs)
    except Exception:
        results.append(Result.create_from(name=name, stopwatch=sw, status=Result.Status.FAIL))
        raise
    results.append(Result.create_from(name=name, stopwatch=sw, status=Result.Status.OK))
    return out


def arch():
    # kind/kubectl release assets use the Go arch tokens amd64 / arm64, which is
    # exactly what `dpkg --print-architecture` returns on Ubuntu.
    return subprocess.check_output(["dpkg", "--print-architecture"], text=True).strip()


def require_docker():
    try:
        sh("docker version")
    except subprocess.CalledProcessError:
        print(
            "ERROR: Docker daemon not available on this runner. Kind-in-Docker "
            "needs a working Docker daemon provided by the runner image.",
            file=sys.stderr,
        )
        raise


def install_kind(a=None):
    a = a or arch()
    url = f"https://github.com/kubernetes-sigs/kind/releases/download/{KIND_VERSION}/kind-linux-{a}"
    sh(f'curl -fsSL "{url}" -o {INSTALL_DIR}/kind && chmod +x {INSTALL_DIR}/kind')
    sh("kind version")


def install_kubectl(node_image=K8S_LATEST, a=None):
    """Install the kubectl release of the cluster's node image, whose tag is the
    Kubernetes version: kubectl supports one minor of skew with the API server.
    kubectl is not strictly required by the Go test harness (it uses client-go),
    but several deploy/diagnostic helpers shell out to it."""
    a = a or arch()
    url = f"https://dl.k8s.io/release/{node_image}/bin/linux/{a}/kubectl"
    sh(f'curl -fsSL "{url}" -o {INSTALL_DIR}/kubectl && chmod +x {INSTALL_DIR}/kubectl')
    sh("kubectl version --client")


def create_cluster(node_image=None, name=DEFAULT_CLUSTER, config=KIND_CONFIG):
    """Create a Kind cluster. node_image=None uses Kind's default image for the
    installed version; config=None creates a plain single-node cluster (no
    ci/kind-cluster.config topology)."""
    # Tear down any leftover cluster of the same name first: autoscaled runners
    # are reused, so a prior job's cluster can still be present, and `kind create`
    # refuses to clobber it ("node(s) already exist"). `kind delete` is idempotent.
    sh(f"kind delete cluster --name {name}", check=False)
    # `kind delete` can leave the node containers behind when they are only
    # stopped (e.g. after a Docker daemon restart), which still trips the
    # "already exist" check. Force-remove any container carrying this cluster's
    # kind label as a backstop.
    sh(
        f"ids=$(docker ps -aq --filter label=io.x-k8s.kind.cluster={name}); "
        f'[ -n "$ids" ] && docker rm -f $ids || true',
        check=False,
    )
    # --retain keeps the node containers alive when creation fails (e.g. a worker's
    # kubelet never goes healthy during `kubeadm join`). Without it kind tears the
    # partial cluster down on failure, and the later `kind export logs` in
    # collect_diagnostics finds nothing ("unknown cluster"), so the kubelet journal
    # is lost. The idempotent teardown above cleans the retained cluster next run.
    cmd = f"kind create cluster --name {name} --retain --wait 120s"
    if node_image:
        cmd += f" --image kindest/node:{node_image}"
    if config:
        cmd += f" --config {config}"
    sh(cmd)
    _configure_registry_mirror(name)


def _configure_registry_mirror(name=DEFAULT_CLUSTER):
    """Drop a containerd certs.d hosts.toml on every node so in-cluster docker.io
    pulls go through the DockerHub pull-through cache (DOCKER_MIRROR_ENDPOINT).

    The kind config sets registry config_path=/etc/containerd/certs.d; this writes
    the per-registry hosts.toml there (containerd reads it live per pull, no
    restart). The proxy serves plain HTTP, hence the http:// endpoint. Best-effort:
    a node we cannot configure just pulls from docker.io directly."""
    hosts_toml = (
        f'[host."http://{DOCKER_MIRROR_ENDPOINT}"]\n'
        '  capabilities = ["pull", "resolve"]\n'
    )
    try:
        nodes = subprocess.check_output(
            ["kind", "get", "nodes", "--name", name], text=True
        ).split()
    except subprocess.CalledProcessError as e:
        print(f"WARNING: could not list kind nodes for registry mirror: {e}", flush=True)
        return
    for node in nodes:
        print(
            f"+ configure docker.io registry-mirror on {node} -> {DOCKER_MIRROR_ENDPOINT}",
            flush=True,
        )
        try:
            subprocess.run(
                ["docker", "exec", "-i", node, "sh", "-c",
                 "mkdir -p /etc/containerd/certs.d/docker.io && "
                 "cat > /etc/containerd/certs.d/docker.io/hosts.toml"],
                input=hosts_toml, text=True, check=True,
            )
        except subprocess.CalledProcessError as e:
            print(
                f"WARNING: registry-mirror setup failed on {node} ({e}); "
                "node will pull from docker.io",
                flush=True,
            )


def prepull(versions, cluster=DEFAULT_CLUSTER):
    """Pull each ClickHouse image (comma-separated versions) and load it into the
    Kind cluster, so the test pods don't pull from docker.io in-cluster."""
    for version in (v.strip() for v in versions.split(",") if v.strip()):
        for image in CLICKHOUSE_IMAGES:
            ref = f"docker.io/{image}:{version}"
            # Retry: the public registry occasionally rate-limits / flakes.
            sh(
                f"for i in 1 2 3; do docker pull {ref} && break || sleep 15; done; "
                f"docker image inspect {ref} >/dev/null"
            )
            sh(f"kind load docker-image {ref} --name {cluster}")


# Single source of truth for the dependency versions is the Go test harness
# (test/testutil/utils.go); read them from there so this prepull never drifts.
_UTILS_GO = "test/testutil/utils.go"
_CERT_MANAGER_URL = "https://github.com/cert-manager/cert-manager/releases/download/{v}/cert-manager.yaml"
_NETPOL_URL = "https://raw.githubusercontent.com/kubernetes-sigs/kube-network-policies/{v}/install.yaml"
# Mirrors the chart + flags in test/deploy/deploy_test.go (compat only).
_PROMETHEUS_CHART = "oci://ghcr.io/prometheus-community/charts/kube-prometheus-stack"
_PROMETHEUS_SETS = [
    "alertmanager.enabled=false",
    "pushgateway.enabled=false",
    "nodeExporter.enabled=false",
    "grafana.enabled=false",
    "kube-state-metrics.enabled=false",
    "server.enabled=false",
]


def _go_const(name):
    """Read a `name = "value"` string const from the Go test harness."""
    m = re.search(rf'{name}\s*=\s*"([^"]+)"', Path(_UTILS_GO).read_text())
    if not m:
        raise RuntimeError(f"const {name} not found in {_UTILS_GO}")
    return m.group(1)


def _extract_images(manifest_text):
    """Container image refs (registry/repo:tag) from a rendered k8s manifest."""
    return sorted(set(re.findall(r'image:\s*["\']?(\S+/\S+:[^"\'\s]+)', manifest_text)))


def _curl(url):
    return subprocess.check_output(["curl", "-fsSL", url], text=True)


def dependency_images(include_prometheus=False):
    """The non-ClickHouse test-dependency images (cert-manager, kube-network-
    policies, and optionally the prometheus-operator), extracted from the exact
    manifests/chart the Go suite installs. Best-effort: a source that fails to
    render is skipped (its images just fall back to an in-cluster pull)."""
    sources = [
        _CERT_MANAGER_URL.format(v=_go_const("certmanagerVersion")),
        _NETPOL_URL.format(v=_go_const("networkPolicyControllerVersion")),
    ]
    images = set()
    for url in sources:
        try:
            images.update(_extract_images(_curl(url)))
        except Exception as e:
            print(f"WARNING: could not extract images from {url}: {e}", flush=True)
    if include_prometheus:
        try:
            sets = " ".join(f"--set {s}" for s in _PROMETHEUS_SETS)
            rendered = subprocess.check_output(
                f"helm template prometheus {_PROMETHEUS_CHART} {sets}",
                shell=True, text=True,
            )
            images.update(_extract_images(rendered))
        except Exception as e:
            print(f"WARNING: could not render prometheus chart images: {e}", flush=True)
    return sorted(images)


def prepull_refs(refs, cluster=DEFAULT_CLUSTER):
    """Pull each image on the host and `kind load` it into the cluster so the test
    pods don't pull it in-cluster (these are non-DockerHub, so they bypass the
    registry-mirror either way; loading once beats a per-node in-cluster pull —
    e.g. the kube-network-policies DaemonSet otherwise pulls on every node).
    Best-effort per image: a failure is logged, not fatal (falls back to the
    in-cluster pull)."""
    for ref in refs:
        try:
            sh(
                f"for i in 1 2 3; do docker pull {ref} && break || sleep 15; done; "
                f"docker image inspect {ref} >/dev/null"
            )
            sh(f"kind load docker-image {ref} --name {cluster}")
        except subprocess.CalledProcessError as e:
            print(f"WARNING: prepull of {ref} failed ({e}); leaving it to an in-cluster pull", flush=True)


def collect_diagnostics(report_dir, cluster=DEFAULT_CLUSTER):
    """Archive kind logs, cluster-wide pods/jobs/events and the suite's report dir
    (per-spec resource dumps and pod logs); return the archive path or None.
    Best-effort: every command is allowed to fail."""
    sh(f"mkdir -p {DIAG_DIR}", check=False)
    sh(f"kind export logs --name {cluster} {DIAG_DIR}/kind", check=False)
    sh(f"kubectl get pods,jobs -A -o wide > {DIAG_DIR}/pods-jobs.txt 2>&1", check=False)
    sh(
        f"kubectl get events -A --sort-by=.metadata.creationTimestamp "
        f"> {DIAG_DIR}/events.txt 2>&1",
        check=False,
    )
    sh(f"cp -r {report_dir} {DIAG_DIR}/report", check=False)
    proc = sh(f"tar czf {DIAG_ARCHIVE} {DIAG_DIR}", check=False)
    return DIAG_ARCHIVE if proc.returncode == 0 and os.path.isfile(DIAG_ARCHIVE) else None
