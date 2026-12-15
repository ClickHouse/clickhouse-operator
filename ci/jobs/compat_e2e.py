#!/usr/bin/env python3
"""
Driver for every compat-e2e matrix variant. The 6-way matrix is fanned out in
ci/workflows/job_configs.py (_COMPAT_E2E_MATRIX + Job.parametrize); each variant
invokes this script with a different K8S_IMAGE / CLICKHOUSE_VERSION /
DEPLOY_TARGET:

  - install the pinned Kind CLI + `kind create cluster` with the per-variant
    node image and ci/kind-cluster.config
  - `docker pull` (with retry) + `kind load docker-image` for each ClickHouse
    version
  - `make <target>` -> the actual compatibility test run

It is driven by three env vars so the same script serves every matrix variant
once parametrized:

  K8S_IMAGE          Kind node image tag, e.g. "v1.36.1"
  CLICKHOUSE_VERSION comma-separated ClickHouse versions to pre-pull / test
  DEPLOY_TARGET      Makefile target, e.g. "test-compat-e2e"
  FETCH_TAGS         if set, fetch release tags: the upgrade variant deploys the
                     latest release (found via `git tag --list`) first.

Go/helm/kubebuilder come from the go-env pre-hook (on PATH via /usr/local/bin);
Docker must be provided by the runner image. The Docker/Kind plumbing is shared
with the e2e job in ci/jobs/kind_env.py.

Reporting: Ginkgo writes a JUnit report per suite (`--ginkgo.junit-report`);
praktika's JUnit translator (ResultTranslator.from_junit) parses them into a
Result with one sub-result per test case and we `complete_job()` it, so the
report page shows a per-spec table. The job's verdict comes from the parsed
cases reconciled with the `make` exit code, so `enable_exit_code_result` is
only a last-resort fallback here. On failure, kind/kubectl diagnostics and the
suite's report dir (per-spec resource dumps and pod logs) are archived and
attached to the Result.
"""
import os
import subprocess
import sys

sys.path.insert(0, os.getcwd())  # ensure repo root is importable for ci.*
from ci.jobs import kind_env  # noqa: E402

from praktika.result import Result  # noqa: E402
from praktika.utils import Utils  # noqa: E402

REPORT_DIR = "test/deploy/report"


def main():
    sw = Utils.Stopwatch()
    # Each setup step is timed as its own sub-result so the report shows where the
    # pre-suite time goes (see ci/jobs/kind_env.py:stage). The two dominant costs
    # here are "Create kind cluster" and "Prepull ClickHouse images".
    stages = []
    try:
        node_image = os.environ["K8S_IMAGE"]
        clickhouse_version = os.environ["CLICKHOUSE_VERSION"]
        deploy_target = os.environ["DEPLOY_TARGET"]

        def _setup_tools():
            if os.environ.get("FETCH_TAGS"):
                kind_env.sh("git fetch --depth=1 --force origin 'refs/tags/v*:refs/tags/v*'")
            kind_env.require_docker()
            kind_env.install_kind()
            kind_env.install_kubectl(node_image)
            # Needed by the OLM deploy path; cheap no-ops for the others.
            kind_env.sh("make operator-sdk opm")

        kind_env.stage(stages, "Setup docker + kind", _setup_tools)
        kind_env.stage(stages, "Create kind cluster", kind_env.create_cluster, node_image)
        kind_env.stage(stages, "Prepull ClickHouse images", kind_env.prepull, clickhouse_version)
        # cert-manager / kube-network-policies / prometheus-operator are installed
        # in-cluster by the suite; prepull + kind-load them so no node pulls them.
        kind_env.stage(
            stages, "Prepull dependency images",
            lambda: kind_env.prepull_refs(kind_env.dependency_images(include_prometheus=True)),
        )

        # Run the suite without raising on failure: Ginkgo still writes the JUnit
        # report on test failures, and we want to parse it either way. The job
        # verdict comes from the parsed cases reconciled with this exit code.
        env = {**os.environ, "CLICKHOUSE_VERSION": clickhouse_version}
        print(f"+ make {deploy_target}", flush=True)
        suite_sw = Utils.Stopwatch()
        exit_code = subprocess.run(
            f"make {deploy_target}", shell=True, env=env
        ).returncode
    except Exception as e:  # setup/provisioning failure before the suite runs
        archive = kind_env.collect_diagnostics(REPORT_DIR)
        Result.create_from(
            results=stages,
            status=Result.Status.ERROR,
            stopwatch=sw,
            info=f"compat-e2e setup failed: {e}",
            files=[archive] if archive else [],
        ).complete_job()
        return

    extra_files = []
    if exit_code != 0:
        archive = kind_env.collect_diagnostics(REPORT_DIR)
        if archive:
            extra_files.append(archive)
    # Ginkgo writes report/junit-report.xml under each suite's package dir.
    suite = Result.from_junit_report(
        name="Test suite",
        report_glob=f"{REPORT_DIR}/junit-report.xml",
        stopwatch=suite_sw,
        process_exit_code=exit_code,
        files=extra_files,
    )
    # Setup stages + the test suite as siblings under the job result.
    result = Result.create_from(results=[*stages, suite], stopwatch=sw)
    result.complete_job()  # dumps the Result and exits with the matching code


if __name__ == "__main__":
    main()
