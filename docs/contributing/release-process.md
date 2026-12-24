# Release process

This document describes the steps required to make a new release of k0smotron. It covers tagging in Git, creating a GitHub Release, building and publishing assets (container images, CRD and install manifests) and publishing documentation.

## Minor release cycle

k0smotron publishes a minor release for every Cluster API minor release (see [Releases](../releases.md)). This section describes the work from a new Cluster API minor to the k0smotron release built on it.

- A minor published between Cluster API releases stays on the same Cluster API version, so it only needs steps 5 to 8.
- Patch releases only need the steps from [Preparation](#preparation) onwards.

### 1. Open the tracking issue

When the first Cluster API beta is out, open an issue from the **Minor release** template. It holds the checklist for the release and links every related pull request.

Check that [step 8](#8-prepare-main-for-the-next-minor) was done after the previous release. If it wasn't, do it now, so that the upgrade test covers the latest released minor.

### 2. Review what changed in Cluster API

Read the [Cluster API migration guide](https://main.cluster-api.sigs.k8s.io/reference/releases/migrations/overview) for the new version. The link goes to the docs for Cluster API's `main` branch, because the guide isn't on the stable site until the final release. If k0smotron skipped a Cluster API minor, read the guide for each version in between.

| In the guide | What to check in k0smotron |
|---|---|
| Go version and dependencies | Go, controller-runtime and Kubernetes library versions, and any new Cluster API Go module |
| Graduated feature gates | Feature flags that our tests, examples and docs set |
| Removals and moved packages | Code that no longer compiles |
| Deprecations and scheduled removals | Calls to replace before they are removed |
| Contract changes | Fields, conditions and labels our control plane, bootstrap and infrastructure providers must support |
| API and runtime hook changes | New behavior to support, including in the in-place update extension (`extensions/`) |
| Suggested changes for providers | Anything not covered above |

Add a checklist item to the tracking issue for each change that affects k0smotron, and mark it as **required** for this release or **follow-up**. Anything the contract requires is always required.

### 3. Bump Cluster API

Bump to the beta first, then to each release candidate and the final version as they come out. In the bump pull request:

- Update all `sigs.k8s.io/cluster-api` modules in `go.mod` together, and add any new module that the migration guide lists. This also moves controller-runtime and most `k8s.io` modules to the versions that Cluster API uses.
- Update `k8s.io/kubernetes` to the matching Kubernetes minor. It doesn't move with Cluster API, and the build can fail if it is left behind. Do the same for any other `k8s.io` module that the build reports as out of step.
- Run `go mod tidy`.
- Fix the code for removed and moved APIs. Some code is only compiled with a build tag, so `go build ./...` doesn't cover it. Check all of it with `go vet -tags <tags> ./...`, using the tags in `GO_LINT_ENVTEST_TAGS` in the `Makefile`.
- Run `make generate-all` and commit the result: generated code, CRDs, RBAC and reference docs. CI fails if anything is out of date.
- Make the changes from [step 4](#4-test-against-the-new-version) in the same pull request, so that CI tests the new code against the new Cluster API version.

If the new version needs newer tools, update them in the same pull request:

| Tool | Where it is set |
|---|---|
| Go | `go.mod`, `Makefile.variables`, `inttest/Makefile.variables`, `Tiltfile`, and the `lint.yml` and `release.yml` workflows (`release.yml` also sets the build image) |
| controller-gen | `CONTROLLER_TOOLS_VERSION` in `Makefile.variables` |
| envtest | `ENVTEST_K8S_VERSION` and the `setup-envtest` release branch in `Makefile` |

Keep the bump to what is needed to build and pass the tests. Put new features and deprecation cleanups in separate pull requests, so each can be reviewed on its own.

### 4. Test against the new version

Update the Cluster API version that the tests install:

| File | What it sets |
|---|---|
| `e2e/config/docker.yaml` | Cluster API core and Docker provider for the e2e tests |
| `e2e/config/aws.yaml` | Cluster API core and AWS provider for the nightly tests |
| `e2e/data/shared/v1beta1_capi/metadata.yaml` | Cluster API minor and its contract, used by both files above |
| `.github/workflows/capi-smoke-tests.yml` | `clusterctl`, Cluster API core, and the kubeadm and Docker providers for the smoke tests |

Change the first three together. If the metadata file doesn't list the minor that a config installs, `clusterctl init` fails.

The e2e configs select the version with a marker such as `{go://sigs.k8s.io/cluster-api@vX.Y}`, which only finds final releases. While only a beta or release candidate exists, write it as `@latest-vX.Y`. Change it back to `@vX.Y` after the final release, because `latest-` keeps selecting the newest release candidate even when a final release exists.

Check that the Kubernetes versions the tests use are supported by the new Cluster API version, for management and for workload clusters (see [Cluster API version support](https://main.cluster-api.sigs.k8s.io/reference/versions)). They are set in the `variables` section of both e2e configs and by the `kind` version in `capi-smoke-tests.yml`.

If the AWS provider version changes, also update `e2e/data/shared/v1beta1_aws/metadata.yaml` and the `clusterawsadm` version in `e2e-nightly.yml`.

If a Cluster API bug means a test has to stay on an older version, pin it and link the bug in the tracking issue.

Then confirm that:

- Smoke and e2e tests pass on `main`.
- `TestK0smotronUpgrade` passes. It starts from the oldest minor in its list and upgrades through each one to the code on `main`, so check that the list includes the latest released minor.
- The k0s versions in the `go.yml` test matrix are still the ones we want to cover.

### 5. Prepare the release

- Check that the root `metadata.yaml` has the new release series with the right contract. The release workflow fails if the series is missing. If you add it now, also set the development version in both e2e configs to that series (`vX.Y.99`).
- Add the new minor to the compatibility table in `docs/releases.md`.
- Update the docs and examples that mention a Cluster API version.
- Write upgrade notes for anything users must do or will notice, such as a new minimum Cluster API version, removed fields or changed defaults.

If the release moves to a new Cluster API contract, also add the label for that contract to the API types in `api/`.

From this point, merge only fixes, tests and docs for the release into `main`, because the release is tagged from `main`. Other work waits until the tag is pushed.

If the release needs testing outside CI, for example after a contract change, publish a release candidate first (`vX.Y.0-rc.0`). The release workflow marks it as a pre-release, and it doesn't become the `stable` docs version.

### 6. Decide that it is ready

The release is ready when:

- It is built on a final Cluster API release, not a beta or release candidate.
- Every required item in the tracking issue is done.
- The smoke, e2e and upgrade tests pass on the commit that will be tagged.
- No known bug breaks upgrades or existing clusters.
- The upgrade notes are written and the compatibility table is merged.

Move unfinished follow-up items to their own issues.

### 7. Tag and publish

Follow [Create a Git tag](#create-a-git-tag), [Draft GitHub Release](#draft-github-release) and [Publish documentation](#publish-documentation), including the checks in each. For a minor release, also:

- Start the release notes with the Cluster API version, the highlights and the upgrade notes, above the change list.
- After you publish, install the new version with `clusterctl` on a clean cluster to confirm that it works.

### 8. Prepare `main` for the next minor

In one pull request:

- Copy the root `metadata.yaml` to `e2e/data/shared/vX.Y/` for the minor you just released.
- Add that minor to the `k0sproject-k0smotron` control plane and bootstrap providers in `e2e/config/docker.yaml`, and to `k0smotronMinorVersionsToCheckUpgrades` in `e2e/k0smotron_upgrade_test.go`.
- Add the next release series to the root `metadata.yaml`, and move the development version in `e2e/config/docker.yaml` and `e2e/config/aws.yaml` to it. For example, after v2.3 is released, `v2.3.99` becomes `v2.4.99`.
- Remove minors that are no longer supported from the upgrade test, the e2e configs and `e2e/data/shared/`. Remove only from the oldest end of the list, so that the upgrade test never skips a minor.

Then:

- Create the `backport/release-X.Y` label. The `release-X.Y` branch itself is created when the first patch needs it (see [Patch releases](../releases.md#patch-releases)).
- Update this process and the issue template with anything that was missing, and close the tracking issue.

## Preparation

Before starting a release, ensure that:

1. All planned changes have been merged into the branch you release from: `main`, or `release-X.Y` for a patch release when that branch exists.
2. CI is passing on that branch.
3. The [`metadata.yaml`](https://github.com/k0sproject/k0smotron/blob/main/metadata.yaml) files have been updated for the new release series if you are making a new **major** or **minor** release.

## Create a Git tag

Tag the branch you release from, following semantic versioning (for example `v1.6.0`). Then push the tag to GitHub. For a patch release from a release branch, use `release-X.Y` instead of `main`:

```shell
git checkout main
git pull --ff-only origin main
git tag vX.Y.Z
git push origin vX.Y.Z
```

If the `release-X.Y` branch doesn't exist yet, create it from the latest tag of that minor before you backport fixes to it:

```shell
git branch release-X.Y vX.Y.Z
git push origin release-X.Y
```

## Draft GitHub Release

Pushing the tag triggers the GitHub Actions workflow defined in [`.github/workflows/release.yml`](https://github.com/k0sproject/k0smotron/blob/main/.github/workflows/release.yml). This workflow:

- Creates a **draft** GitHub Release for the new tag.
- Builds and pushes multi-architecture container images to `quay.io/k0sproject/k0smotron` and `ghcr.io/k0sproject/k0smotron`.
- Generates and uploads release assets:
  - `metadata.yaml`
  - `bootstrap-components.yaml`
  - `control-plane-components.yaml`
  - `infrastructure-components.yaml`
  - `cluster-template.yaml`
  - `cluster-template-hcp.yaml`
  - `convert-v1beta1-to-v1beta2-*` binaries

!!! note

    Draft releases allow you to review and edit the release notes before publishing.

After the workflow completes, go to the draft release on GitHub. Before you publish it:

- Check that the workflow succeeded, that all release assets are attached, and that the image can be pulled from `quay.io`, which the install manifests use.
- Write the release notes. The draft is created with empty notes, so click **Generate release notes** for the change list, then add highlights and known issues.
- For a patch release of an older minor, untick **Set as the latest release**. The latest release must stay on the newest minor, because the docs link to files under `releases/latest`.

Then click **Publish release**.

## Publish documentation

Once the GitHub Release is published, the documentation workflow (`.github/workflows/publish-docs.yml`) will automatically:

1. Build and deploy the site using [mike](https://github.com/jimporter/mike).
2. Publish the newly tagged version.
3. Update version aliases (`stable`, `main`) and set `stable` as the default.
4. Commit `install.yaml`, `install-standalone.yaml` and `install-extension-webhook.yaml` to the `gh-pages` branch, in a directory named after the version.

After the workflow completes, check at https://docs.k0smotron.io/ that the new docs version is live and that its `install.yaml`, `install-standalone.yaml` and `install-extension-webhook.yaml` can be downloaded. Release candidates are not published to the docs site.
