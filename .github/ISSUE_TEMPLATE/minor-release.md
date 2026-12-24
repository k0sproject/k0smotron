---
name: Minor release
about: Track the work for a k0smotron minor release (maintainers)
title: Release vX.Y (Cluster API vA.B)
labels: 'release, keep'
assignees: ''
---

Each step is described in the [minor release process](https://docs.k0smotron.io/head/contributing/release-process/#minor-release-cycle).

- **Cluster API version:** vA.B
- **Migration guide:** <!-- link -->

### Before you start
- [ ] `main` was prepared after the previous release (step 8 of the process)

### Review Cluster API changes
- [ ] Migration guide reviewed, and changes that affect k0smotron added below

**Required for this release**
- [ ] <!-- change, PR -->

**Follow-up**
- [ ] <!-- change, PR or issue -->

### Bump and test
- [ ] Bump to beta / release candidate: <!-- PR -->
- [ ] Bump to the final version: <!-- PR -->
- [ ] Docker, AWS and smoke test configs and the shared metadata use the new version (same PR as each bump)
- [ ] e2e configs use `@vA.B` again, not `@latest-vA.B`, after the final bump
- [ ] Kubernetes versions used by the tests are supported by the new Cluster API version
- [ ] Tests pinned to an older Cluster API version, with the bug linked: <!-- or none -->
- [ ] Smoke and e2e tests pass on `main`
- [ ] Upgrade test includes the latest released minor and passes
- [ ] k0s versions in the `go.yml` test matrix reviewed

### Prepare the release
- [ ] Root `metadata.yaml` has the new series
- [ ] Compatibility table, docs and examples updated: <!-- PR -->
- [ ] Upgrade notes written
- [ ] Release candidate published, if needed
- [ ] Release meets the "ready" list in the process doc
- [ ] Follow-up items moved to their own issues

### Release
- [ ] Tag pushed, assets and images checked
- [ ] Release notes edited and release published
- [ ] Docs and install manifests published, and install checked with `clusterctl`

### Afterwards
- [ ] Upgrade tests, development version and `metadata.yaml` moved to the next series on `main`: <!-- PR -->
- [ ] Unsupported minors removed from the upgrade tests
- [ ] `backport/release-X.Y` label created
- [ ] Process doc and this template updated, if anything was missing
