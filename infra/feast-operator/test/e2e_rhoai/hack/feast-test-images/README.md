# Feast e2e test image

Precompiled Go e2e binaries for **feast-operator** and **feast-module-operator**.
CI pulls and runs the image — no Go toolchain or `go mod download` at test time.

Published as: `quay.io/opendatahub/feast-tests:<tag>`  
Default / merge to `master`: `quay.io/opendatahub/feast-tests:latest`  
Immutable companion: `quay.io/opendatahub/feast-tests:<tag>-<feast-sha>`

Jenkins shift-left (`components/feast/main.yaml`) points release builds at
`releaseTag: "{rhoaiVersion}"` (same as codeflare-sdk), so a 3.7 / 3.7-ea.1 job
pulls `quay.io/opendatahub/feast-tests:3.7` or `:3.7-ea.1`. Publish matching
version tags from the workflow when cutting a release; `:latest` is the
non-release fallback. Upgrade gates use `-testTier=PreUpgrade` /
`-testTier=PostUpgrade` (operator + modular). Through 3.6, upgrade stays on
ods-ci `FeatureStoreUpgrade`; shift-left upgrade is `minRhoai: 3.7`.

The Quay repository is fixed in the workflow (`quay.io/opendatahub/feast-tests`); it is not a dispatch input.

## Build contexts (`Dockerfile.e2e-test`)

| Context    | Path                                      |
|------------|-------------------------------------------|
| `module`   | feast-module-operator repo root           |
| `operator` | `feast/infra/feast-operator`              |
| (default)  | this directory (`run-combined.sh`)        |

```bash
docker buildx build \
  --build-context module=/path/to/feast-module-operator \
  --build-context operator=/path/to/feast/infra/feast-operator \
  -f Dockerfile.e2e-test \
  -t quay.io/opendatahub/feast-tests:latest .
```

Or use the GitHub Action `Build and Push Feast test images` (`workflow_dispatch`, default tag `latest`). Merges to `master` that touch this image path also publish `:latest`.

## Runtime

One moving tag (default `latest`). The tier is an argument, not a separate tag.

| Argument | Suite |
|---|---|
| `-testTier=Smoke` | `TestFeastOperator`, `TesDefaultFeastCR`, operator deploy smoke (`TestFeastOperatorDeploySmoke`) |
| `-testTier=Tier1` | remote registry, apply-and-materialize, notebook tests, MCP server (`TestFeastMcpServer`) |
| `-testTier=FeatureStore` | Smoke, then Tier1 |
| `-testTier=PreUpgrade` | operator `feastPreUpgrade`, then modular `module-upgrade-pre` (ods-ci FeatureStoreUpgrade) |
| `-testTier=PostUpgrade` | `TestRemoteRegistryFeastCR`, operator `feastPostUpgrade`, then modular `module-upgrade-post` (ods-ci 0203 FeatureStoreUpgrade) |

`FEAST_TEST` still selects one binary (`module-operator`, `module-upgrade-pre`, `module-upgrade-post`, `operator-e2e`, `operator-e2e-rhoai`) and forwards the remaining args. PreUpgrade/PostUpgrade are separate from Smoke, Tier1, and FeatureStore (same idea as trainer/DW `-testTier=Pre-Upgrade`).

Each suite writes JUnit into `RESULTS_DIR` (default `/home/odh/opendatahub-tests/results`, the Jenkins results mount) as `*_xunit.xml`. Reports nest under parent suite `Feature Store` (Jenkins Package) with child suites `Feast Modular Operator E2E` and `Feast Operator E2E` (classname `Feature Store.<child>`). Upgrade pre/post keep their child suite names under the same parent. Ginkgo focus runs drop `<skipped/>` entries from each report so Jenkins does not list the same `[It]` many times at 0 ms.

The image records `NOTEBOOK_IMAGE`, `FEAST_VERSION`, and `APPLICATIONS_NAMESPACE` (`redhat-ods-applications`, not a workflow input). `NOTEBOOK_IMAGE` and `FEAST_VERSION` change often: set the `notebook_image` and `feast_version` inputs on the `Build and Push Feast test images` workflow. The build does not pull the notebook image. `PIP_INDEX_URL` and `PIP_TRUSTED_HOST` are unset. A runtime env file overrides the three recorded values.

The build installs `oc` (OpenShift client `stable`) next to the pinned `kubectl`, plus `bash` and `sed`. `mktemp`, `tee`, and `sleep` come from `coreutils-single`, which `ubi-minimal` already includes. The build fails if any of those are missing. `pip`, `papermill`, and `jupyter` stay in `NOTEBOOK_IMAGE`.

## Example: run against a cluster

```bash
docker run --rm \
  -e KUBECONFIG=/kubeconfig \
  -v "$KUBECONFIG:/kubeconfig:ro" \
  quay.io/opendatahub/feast-tests:latest -testTier=Smoke

# one binary, same as the Robot path
docker run --rm \
  -e KUBECONFIG=/kubeconfig \
  -v "$KUBECONFIG:/kubeconfig:ro" \
  -e FEAST_TEST=module-operator \
  quay.io/opendatahub/feast-tests:latest -test.v

# feast-operator e2e (set RUN_ON_OPENSHIFT_CI=1 on RHOAI/OpenShift)
docker run --rm \
  -e KUBECONFIG=/kubeconfig \
  -v "$KUBECONFIG:/kubeconfig:ro" \
  -e FEAST_TEST=operator-e2e \
  -e RUN_ON_OPENSHIFT_CI=1 \
  quay.io/opendatahub/feast-tests:latest -test.v

# combined pre/post upgrade (operator + modular) — Jenkins QUALITY_GATES path
docker run --rm \
  -e KUBECONFIG=/kubeconfig \
  -v "$KUBECONFIG:/kubeconfig:ro" \
  quay.io/opendatahub/feast-tests:latest -testTier=PreUpgrade

docker run --rm \
  -e KUBECONFIG=/kubeconfig \
  -v "$KUBECONFIG:/kubeconfig:ro" \
  quay.io/opendatahub/feast-tests:latest -testTier=PostUpgrade

# single binary: operator upgrade only (ginkgo focus)
docker run --rm \
  -e KUBECONFIG=/kubeconfig \
  -v "$KUBECONFIG:/kubeconfig:ro" \
  -e FEAST_TEST=operator-e2e-rhoai \
  -e RUN_ON_OPENSHIFT_CI=1 \
  quay.io/opendatahub/feast-tests:latest \
  -test.v -ginkgo.focus=feastPreUpgrade

# single binary: modular upgrade only
docker run --rm \
  -e KUBECONFIG=/kubeconfig \
  -v "$KUBECONFIG:/kubeconfig:ro" \
  -e FEAST_TEST=module-upgrade-pre \
  quay.io/opendatahub/feast-tests:latest -test.v
```
