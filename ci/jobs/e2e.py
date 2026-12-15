#!/usr/bin/env python3
"""
Driver for one e2e shard. The 4-way shard matrix is fanned out in
ci/workflows/job_configs.py (Job.parametrize); each shard invokes this script
with a different E2E_SHARD ("index/total", e.g. "2/4"):

  - install the pinned Kind CLI + `kind create cluster` (ci/jobs/kind_env.py)
  - `make test-e2e` -> the sharded e2e run

Sharding is round-robin: the Go harness (test/testutil/sharding.go) hashes each
spec name to a shard, so no pre-computed plan is needed.

Env:
  E2E_SHARD   "index/total" for the Go harness, e.g. "2/4" (passed to `make`)
  K8S_IMAGE   Kind node image tag (default kind_env.K8S_LATEST)

Reporting: Ginkgo writes report/junit-report.xml; praktika's JUnit translator
(ResultTranslator.from_junit) parses it into a Result with one sub-result per
spec, which we complete_job(). On failure, kind/kubectl diagnostics and the
suite's report dir (per-spec resource dumps and pod logs) are archived and
attached to the Result. Unlike compat-e2e, there is no image pre-pull and no
operator-sdk/opm.
"""
import os
import subprocess
import sys

sys.path.insert(0, os.getcwd())  # ensure repo root is importable for ci.*
from ci.jobs import kind_env  # noqa: E402

from praktika.result import Result  # noqa: E402
from praktika.utils import Utils  # noqa: E402

REPORT_DIR = "test/e2e/report"


def main():
    sw = Utils.Stopwatch()
    # Each setup step is timed as its own sub-result so the report shows where the
    # pre-suite time goes (see ci/jobs/kind_env.py:stage).
    stages = []
    try:
        node_image = os.environ.get("K8S_IMAGE") or kind_env.K8S_LATEST

        def _setup_tools():
            kind_env.require_docker()
            kind_env.install_kind()
            kind_env.install_kubectl(node_image)

        kind_env.stage(stages, "Setup docker + kind", _setup_tools)
        kind_env.stage(stages, "Create kind cluster", kind_env.create_cluster, node_image)
        # cert-manager / kube-network-policies are installed in-cluster by the
        # suite; prepull + kind-load them so no node pulls them (no prometheus here).
        kind_env.stage(
            stages, "Prepull dependency images",
            lambda: kind_env.prepull_refs(kind_env.dependency_images(include_prometheus=False)),
        )

        # Run the suite without raising on failure: Ginkgo still writes the JUnit
        # report on test failures, and we want to parse it either way. E2E_SHARD
        # is already in the environment (set by the job command) and inherited by
        # `make`.
        print("+ make test-e2e", flush=True)
        suite_sw = Utils.Stopwatch()
        exit_code = subprocess.run("make test-e2e", shell=True).returncode
    except Exception as e:  # setup/provisioning failure before the suite runs
        archive = kind_env.collect_diagnostics(REPORT_DIR)
        Result.create_from(
            results=stages,
            status=Result.Status.ERROR,
            stopwatch=sw,
            info=f"e2e setup failed: {e}",
            files=[archive] if archive else [],
        ).complete_job()
        return

    extra_files = []
    if exit_code != 0:
        archive = kind_env.collect_diagnostics(REPORT_DIR)
        if archive:
            extra_files.append(archive)
    # Ginkgo's JSON report (if present) carries per-spec timings for future
    # duration-weighted sharding; attach it for download.
    ginkgo_json = f"{REPORT_DIR}/ginkgo-report.json"
    if os.path.isfile(ginkgo_json):
        extra_files.append(ginkgo_json)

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
