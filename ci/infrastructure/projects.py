import base64

from praktika.infrastructure import (
    CloudInfrastructure,
    Components,
    ImageBuilder,
    Storage,
    VPC,
)
from praktika.settings import Settings

from ci.infrastructure import image_builder


# Per-trust-tier runner S3 scopes, as positive allow-lists (no Deny carve-outs):
# a tier simply isn't granted what it must not touch, so the boundary reads off
# these lists directly. The artifact and report buckets are the same bucket here,
# so one set of prefixes covers both.
#
#   - Untrusted (pr-*) pools run fork PR code: WRITE only their own PRs/ tier +
#     the shared ci_cache; READ-ONLY the trusted REFs/ tier (restore snapshots)
#     and runs/ (poll state.json). They are NOT granted REFs/ write (can't poison
#     a trusted run), runs/ write (can't forge orchestrator state), or the
#     DockerProxy's zot/ mirror cache (can't poison images consumed by trusted
#     jobs) -- none are in their allow-list.
#   - Trusted (non-pr) pools run push/main: WRITE REFs/ + ci_cache; READ-ONLY
#     runs/. Not granted PRs/ -- but the bucket is public-read (report viewer), so
#     omitting PRs/ from the identity allow-list is NOT enough: the public bucket
#     policy would still authorize an authenticated GetObject of a PR artifact.
#     Trusted pools therefore ALSO carry an explicit Deny on PRs/ (below) so they
#     cannot consume untrusted artifacts (e.g. a PR-authored go-env bundle).
#
# Untrusted pools need no Deny: public grants read, not write, so writes to
# REFs//runs/ are blocked by omission; reading REFs/ read-only is intended.
# zot/ (the DockerProxy registry cache) is intentionally in NO runner list: only
# the proxy instance role writes it, and runners consume the mirror over HTTP.
_B = Settings.S3_ARTIFACT_BUCKET
_UNTRUSTED_RUNNER_S3_PREFIXES = [f"{_B}/PRs", f"{_B}/ci_cache"]
_UNTRUSTED_RUNNER_S3_PREFIXES_READONLY = [f"{_B}/REFs", f"{_B}/runs"]
_TRUSTED_RUNNER_S3_PREFIXES = [f"{_B}/REFs", f"{_B}/ci_cache"]
_TRUSTED_RUNNER_S3_PREFIXES_READONLY = [f"{_B}/runs"]
# Explicit Deny on the PRs/ (untrusted) tier for TRUSTED pools. Required because
# the bucket is public-read: a positive allow-list that just omits PRs/ cannot
# stop a trusted role's authenticated GetObject of a public PR object; only a Deny
# (or a non-public prefix) can. Untrusted pools don't get this -- reading their own
# PRs/ tier and the trusted REFs/ tier read-only is intended.
_TRUSTED_DENY_ACCESS_UNTRUSTED = {
    "Sid": "DenyTrustedAccessToUntrusted",
    "Effect": "Deny",
    "Action": [
        "s3:GetObject",
        "s3:GetObjectTagging",
        "s3:PutObject",
        "s3:PutObjectTagging",
        "s3:DeleteObject",
        "s3:AbortMultipartUpload",
    ],
    "Resource": [f"arn:aws:s3:::{_B}/PRs/*"],
}


# until published in pip
_PRAKTIKA_PACKAGE_BASE_URL = "https://praktika-artifacts-eu-north-1.s3.amazonaws.com/packages"
PRAKTIKA_VERSION="0.1.35.dev0+g4ee7ef4ca32a"
# The "+" local-version separator must be %2B in the S3 URL (a literal "+" 403s
# on S3; pip decodes %2B back to "+").
_VERSION_URL = PRAKTIKA_VERSION.replace("+", "%2B")
_PRAKTIKA_WHL = f"{_PRAKTIKA_PACKAGE_BASE_URL}/praktika-{_VERSION_URL}-py3-none-any.whl"
_PRAKTIKA_CONTROLLER_WHL = f"{_PRAKTIKA_PACKAGE_BASE_URL}/praktika_controller-{_VERSION_URL}-py3-none-any.whl"

_NODE_MAJOR = "20"


# Dedicated DockerHub pull-through cache (Components.DockerProxy: one zot instance
# backed by S3). Runners reach it in the project VPC via a praktika-owned private
# zone and use it as their docker registry-mirror (baked into the runner image,
# see _image_builders). Modeled on clickhouse-private's docker_proxy, but stores
# under the /zot prefix of this project's artifact bucket (per `use artifact
# bucket`) and reuses the shared robotclickhouse read-only PAT SSM parameter.
_DOCKER_MIRROR_ZONE = "ci.internal"
_DOCKER_MIRROR_HOST = f"dockerhub-proxy.{_DOCKER_MIRROR_ZONE}"
_DOCKER_MIRROR_ENDPOINT = f"{_DOCKER_MIRROR_HOST}:5000"
_DOCKER_PROXY = Components.DockerProxy(
    # Small Graviton box: this repo's proxy load is light (two ClickHouse images,
    # a handful of concurrent compat/e2e jobs) and redirect_blob_url offloads the
    # multi-GB layer bytes straight to S3, so the instance only fronts manifests +
    # 307 redirects. No need for the network-optimized c7gn.xlarge the high-load
    # clickhouse-private proxy uses, nor the c7g.large default.
    instance_type="c7g.medium",
    s3_bucket=Settings.S3_ARTIFACT_BUCKET,
    s3_region=Settings.AWS_REGION,
    dockerhub_pat_ssm="/ci/docker/robotclickhouse-readonly-token",
    dns_zone=_DOCKER_MIRROR_ZONE,
    dns_record=_DOCKER_MIRROR_HOST,
)


def _doc_lint_tools_component():
    """Build-phase Image Builder component installing Vale and Node + linkspector
    for the documentation-lint jobs."""
    commands = [
        # Resolve the Debian CPU arch once (arm64 / amd64) for arch-specific URLs.
        "arch=$(dpkg --print-architecture)",
        # --- Vale (latest release, matching vale-action's default) ---
        # amd64 release assets use the `64-bit` arch token; arm64 uses `arm64`.
        'if [ "$arch" = "amd64" ]; then vale_arch="64-bit"; else vale_arch="arm64"; fi',
        "vale_ver=$(curl -fsSL https://api.github.com/repos/errata-ai/vale/releases/latest | jq -r .tag_name | sed 's/^v//')",
        'curl -fsSL "https://github.com/errata-ai/vale/releases/download/v${vale_ver}/vale_${vale_ver}_Linux_${vale_arch}.tar.gz" -o /tmp/vale.tgz',
        "tar -xzf /tmp/vale.tgz -C /usr/local/bin vale && rm -f /tmp/vale.tgz",
        "vale --version",
        # --- Node + linkspector (docs link checker) ---
        f"curl -fsSL https://deb.nodesource.com/setup_{_NODE_MAJOR}.x | bash -",
        "DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends nodejs",
        "npm install -g @umbrelladocs/linkspector",
        "linkspector --version",
    ]
    return {
        "name": "docs-lint-tools",
        "platform": "Linux",
        "phase": "build",
        "description": "Install docs-lint toolchain: Vale, Node + linkspector",
        "commands": commands,
    }


def _kind_host_setup_component():
    """Build-phase component that prepares the host for the Docker+Kind jobs
    (bundle, compat-e2e, e2e). Two fixes, both applied to the AMI:

    1. Disable Docker's containerd image store so `kind load docker-image` works.
       praktika's base setup installs docker-ce and writes /etc/docker/daemon.json;
       this component runs afterwards (custom components are appended last) and
       merges `features.containerd-snapshotter = false` into it, preserving
       praktika's keys. `kind load docker-image` exports each image with
       `docker save` and re-imports it via `ctr ... --all-platforms --digests`.
       With the containerd image store enabled, even a single-arch `docker pull`
       keeps a multi-platform image index, so the import fails on the other
       platforms' / attestation blobs ("content digest ... not found"). The
       classic image store emits a flat single-platform archive, matching
       GitHub-hosted runners where `kind load` works.

    2. Raise the kernel inotify limits via a persistent /etc/sysctl.d drop-in.
       Each Kind node runs as a container whose kubelet + cAdvisor open many
       inotify instances (static-manifest watcher, CA-file watcher, dynamic
       plugin prober, raw container factory). The default max_user_instances
       (128) is exhausted when several nodes start concurrently on one host, so
       the nodes that lose the race crash-loop with "inotify_init: too many open
       files" and never go healthy -> `kind create cluster` fails its
       kubelet-check at the --wait timeout. The drop-in takes effect on runner
       boot from the AMI (no runtime `sysctl -p` needed).

    The image-builder component YAML escaper only escapes double quotes, so the
    JSON-heavy script is base64-wrapped (same technique as praktika's docker
    registry-mirror component).
    """
    script = """#!/usr/bin/env bash
set -euo pipefail
f=/etc/docker/daemon.json
[ -f "$f" ] || echo '{}' > "$f"
tmp=$(mktemp)
jq '.features."containerd-snapshotter" = false' "$f" > "$tmp"
mv "$tmp" "$f"
jq -e '.features."containerd-snapshotter" == false' "$f"
cat > /etc/sysctl.d/99-kind-inotify.conf <<'EOF'
fs.inotify.max_user_instances=8192
fs.inotify.max_user_watches=1048576
EOF
"""
    b64 = base64.b64encode(script.encode()).decode()
    return {
        "name": "kind-host-setup",
        "platform": "Linux",
        "phase": "build",
        "description": "Prep host for kind: classic image store + inotify limits",
        "commands": [f"printf '%s' '{b64}' | base64 -d | bash"],
    }


def _image_builders():
    # Bump whenever the recipe/components change so Image Builder creates a new
    # recipe + component versions and rebuilds the AMI. The full recipe (OS
    # packages, controller runtime, image tests, parent-OS choice) is project-
    # owned in ci/infrastructure/image_builder.py.
    image_recipe_version = "1.1.2"
    prebuilt_venvs = [
        # The `infrastructure` extra pulls Praktika's runtime deps
        # (boto3/PyJWT/cryptography/requests) automatically; pytest and the
        # Bedrock AI SDK are optional extras, so list them explicitly. The
        # orchestrator's AI advisor (AI_PROVIDER="bedrock-anthropic") imports
        # `anthropic[bedrock]` lazily at decide() time; baking it into this shared
        # venv keeps it present on every AMI (harmless on job runners).
        ImageBuilder.PrebuiltVenv(
            name=Settings.PRAKTIKA_BASE_VENV,
            packages=[
                "pytest>=7.0.0",
                "pytest-reportlog>=0.4.0",
                "anthropic[bedrock]",
                f"praktika[infrastructure] @ {_PRAKTIKA_WHL}",
            ],
            description="CI runtime venv (+ Bedrock AI SDK for the orchestrator)",
        ),
    ]
    custom_components = [
        # Build-phase: install the docs-lint toolchain (Vale + Node/linkspector).
        # Go tooling is provisioned per job via the go-env pre-hook, not baked.
        _doc_lint_tools_component(),
        # Build-phase: prep host for kind (classic image store + inotify limits).
        _kind_host_setup_component(),
        # Build-phase: point docker at the DockerHub pull-through cache (the
        # component's own `jq -e` self-check fails the build if the mirror is not
        # written, so no separate test-phase assertion is needed).
        image_builder.docker_registry_mirror_component(_DOCKER_MIRROR_ENDPOINT),
        # Test-phase: validate the image after build.
        image_builder.create_image_test_component(
            name="project-image-test",
            commands=[
                "test -d /opt/praktika/work",
                "test -w /opt/praktika/work",
                "vale --version",
                "linkspector --version",
            ],
        ),
    ]
    # The Ubuntu 26.04 parent AMI ships an 8 GB gp3 root volume on /dev/sda1;
    # double it to 16 GB so the baked tooling + Docker layers have room.
    block_device_mappings = [
        {
            "deviceName": "/dev/sda1",
            "ebs": {
                "volumeSize": 16,
                "volumeType": "gp3",
                "deleteOnTermination": True,
            },
        }
    ]
    builders = [
        image_builder.build_ubuntu_image(
            name="ci-arm64-image",
            version=image_recipe_version,
            controller_package=_PRAKTIKA_CONTROLLER_WHL,
            prebuilt_venvs=prebuilt_venvs,
            components=custom_components,
            instance_types=["c7g.2xlarge"],
        ),
        image_builder.build_ubuntu_image(
            name="ci-x86_64-image",
            version=image_recipe_version,
            controller_package=_PRAKTIKA_CONTROLLER_WHL,
            prebuilt_venvs=prebuilt_venvs,
            components=custom_components,
            instance_types=["c7i.2xlarge"],
        ),
    ]
    for builder in builders:
        builder.block_device_mappings = block_device_mappings
    return builders


_GH_TOKEN_MINTER = Components.GitHubTokenMinter(
    permissions={
        "checks": "write",
        "contents": "write",
        "issues": "write",
        "metadata": "read",
        "pull_requests": "write",
        "statuses": "write",
    },
    repositories=[Settings.PROJECT_NAME],
)
_IMAGE_BUILDERS = _image_builders()
_IMAGE_BUILDERS_BY_NAME = {builder.name: builder for builder in _IMAGE_BUILDERS}


# The Code Review job (`praktika review`) calls an OpenAI model on Bedrock via
# the Converse API, which requires bedrock:InvokeModel. Only the dedicated
# code-review runner pool below carries this grant (scoped to Bedrock
# foundation-model / inference-profile resources) — general job runners stay
# Bedrock-less, so an arbitrary job cannot reach the model API.
_CODE_REVIEW_BEDROCK_IAM_STATEMENT = {
    "Sid": "BedrockRuntimeInference",
    "Effect": "Allow",
    "Action": ["bedrock:InvokeModel"],
    "Resource": [
        "arn:aws:bedrock:*::foundation-model/*",
        "arn:aws:bedrock:*:*:inference-profile/*",
    ],
}


# The orchestrator's AI advisor (AI_PROVIDER="bedrock-anthropic") reaches Claude
# through Bedrock Runtime via `anthropic[bedrock]`, so the orchestrator instance
# role must be allowed to invoke the model. Scoped to Bedrock foundation-model /
# inference-profile resources (covers the global.anthropic.* inference profiles
# the advisor targets).
_ORCHESTRATOR_BEDROCK_IAM_STATEMENT = {
    "Sid": "BedrockRuntimeInference",
    "Effect": "Allow",
    "Action": ["bedrock:InvokeModel"],
    "Resource": [
        "arn:aws:bedrock:*::foundation-model/*",
        "arn:aws:bedrock:*:*:inference-profile/*",
    ],
}


def _runner_pool(name, instance_type, image_builder, untrusted, capacity_reserve=0, extra_iam=None, volume_size_gb=100):
    """A job runner pool. `untrusted=True` pools back the PR (pr-*) fleet and get
    the untrusted positive S3 allow-list (write own PRs/ tier + ci_cache, read-only
    REFs//runs/); the rest back trusted main/dispatch runs (write REFs/)."""
    s3_rw = _UNTRUSTED_RUNNER_S3_PREFIXES if untrusted else _TRUSTED_RUNNER_S3_PREFIXES
    s3_ro = (
        _UNTRUSTED_RUNNER_S3_PREFIXES_READONLY
        if untrusted
        else _TRUSTED_RUNNER_S3_PREFIXES_READONLY
    )
    # Trusted pools carry an explicit Deny on the PRs/ tier (the bucket is
    # public-read, so the positive allow-list alone can't block an authenticated
    # read of a public PR object).
    iam_statements = list(extra_iam or [])
    if not untrusted:
        iam_statements.append(_TRUSTED_DENY_ACCESS_UNTRUSTED)
    ext = {"iam_statements": iam_statements} if iam_statements else {}
    return Components.RunnerPool(
        name=name,
        instance_type=instance_type,
        scaling=Components.RunnerPool.Scaling.Auto,
        size=0,
        max_size=50,
        capacity_reserve=capacity_reserve,
        volume_size_gb=volume_size_gb,
        # Job setup is IO-bound (unpacking the ~1.3 GB go-env bundle, docker image
        # loads into kind), so lift the gp3 root volume well above its 125 MiB/s /
        # 3000 IOPS baseline. Throughput is capped at IOPS/4 by AWS, so 750 MiB/s
        # needs >= 3000 IOPS. Instance size is unchanged.
        volume_iops=4000,
        volume_throughput=750,
        image_builder=_IMAGE_BUILDERS_BY_NAME[image_builder],
        allowed_ssm_parameters=[],
        allowed_secrets=[],
        allowed_s3_prefixes=list(s3_rw),
        allowed_s3_prefixes_readonly=list(s3_ro),
        allow_all_ssm_parameters=False,
        allow_all_secrets=False,
        allow_all_s3_prefixes=False,
        allow_ssm_debug=False,
        ext=ext,
    )


# Trusted fleet backs the Main (push) workflow; the pr-* untrusted fleet backs
# the PR workflow (via its runs_on_label_prefix="pr-"). Both reference the same
# job labels, so each label needs a pool in both fleets. The AI Code Review job
# is PR-only, so the bedrock grant lives only on the untrusted bedrock pool.
_ARM, _AMD = "ci-arm64-image", "ci-x86_64-image"
_RUNNER_POOLS = [
    _runner_pool("arm-2cpu-4g", "c7g.large", _ARM, untrusted=False),
    _runner_pool("amd-2cpu-4g", "c7a.large", _AMD, untrusted=False),
    _runner_pool("arm-8cpu-16g", "c7g.2xlarge", _ARM, untrusted=False),
    # The amd-8cpu-16g pools run the Docker/Kind jobs (compat-e2e, e2e, bundle):
    # docker image layers + kind node images + ClickHouse images fill the disk, so
    # give them +20% root volume (100 -> 120 GB).
    _runner_pool("amd-8cpu-16g", "c7a.2xlarge", _AMD, untrusted=False, volume_size_gb=120),
    _runner_pool("pr-arm-2cpu-4g", "c7g.large", _ARM, untrusted=True, capacity_reserve=2),
    _runner_pool("pr-amd-2cpu-4g", "c7a.large", _AMD, untrusted=True, capacity_reserve=2),
    _runner_pool("pr-arm-8cpu-16g", "c7g.2xlarge", _ARM, untrusted=True),
    _runner_pool("pr-amd-8cpu-16g", "c7a.2xlarge", _AMD, untrusted=True, volume_size_gb=120),
    _runner_pool(
        "pr-arm-2cpu-4g-bedrock", "c7g.large", _ARM, untrusted=True,
        extra_iam=[_CODE_REVIEW_BEDROCK_IAM_STATEMENT],
    ),
]


PROJECTS = [
    CloudInfrastructure.Config(
        name=Settings.PROJECT_NAME,
        min_praktika_version="0.1.35",
        vpcs=[
            VPC.Config(
                subnets=[
                    VPC.Subnet(availability_zone="eu-north-1a"),
                ],
            )
        ],
        storages=[
            Storage.Config(
                name="artifacts-eu-north-1",
                retention_days=30,
                public=True,
            ),
        ],
        report_pages=[Components.report_page_config],
        image_builders=_IMAGE_BUILDERS,
        github_token_minters=[_GH_TOKEN_MINTER],
        docker_proxy=_DOCKER_PROXY,
        orchestrator_pool=Components.OrchestratorPool(
            instance_type="t4g.xlarge",
            scaling=Components.OrchestratorPool.Scaling.Auto,
            size=0,
            max_size=50,
            volume_size_gb=100,
            capacity_reserve=4,
            image_builder=_IMAGE_BUILDERS_BY_NAME["ci-arm64-image"],
            ext={
                "allowed_push_branches": ['main'],
                "allowed_pr_base_branches": ['main'],
                "allowed_users": [],
                # The orchestrator's AI advisor calls Bedrock, so its role needs
                # a scoped bedrock:InvokeModel grant.
                "iam_statements": [_ORCHESTRATOR_BEDROCK_IAM_STATEMENT],
            },
        ),
        runner_pools=_RUNNER_POOLS,
    )
]
