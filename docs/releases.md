# Releases

This page describes how we release and support k0smotron. [Mirantis Inc.](https://mirantis.com) can also provide [commercial support](commercial-support.md) for k0smotron.

## Upstream Cluster API release & support cycle

k0smotron provides Cluster API bootstrap, control plane and infrastructure
providers, and it follows the
[Cluster API release cycle](https://github.com/kubernetes-sigs/cluster-api/blob/main/docs/release/release-cycle.md):

- Cluster API publishes a new minor release roughly every 4 months (three per year).
- Each Cluster API minor is supported for roughly 12 months: 8 months of standard
  support, then 4 months of maintenance mode, then end of life.
- In maintenance mode, Cluster API does not backport fixes proactively. Emergency
  patches are considered case by case.

The support rules and the current status of each Cluster API minor are in the
[Cluster API version support](https://cluster-api.sigs.k8s.io/reference/versions) docs.

## k0smotron release and support model

Just as k0s follows the Kubernetes release cycle, k0smotron follows the Cluster API release cycle.

### Minor releases

- k0smotron publishes a new minor release for every Cluster API minor release,
  built on that Cluster API version, within 6 weeks of the Cluster API `.0`
  release.
- Work on the new Cluster API version starts with the first Cluster API beta.
- Maintainers may publish additional minor releases between Cluster API releases.
  These stay on the same Cluster API minor as the previous k0smotron minor.

### Supported releases

- A k0smotron minor is supported until the Cluster API minor it is built on
  reaches end of life. If that happens before k0smotron ships its minor for the
  next Cluster API release, support continues until that minor ships.
- While that Cluster API minor is in standard support, the k0smotron minor gets
  bug fixes and security fixes.
- Once that Cluster API minor is in maintenance mode, the k0smotron minor gets
  only critical bug fixes and security fixes.
- When several k0smotron minors are built on the same Cluster API minor, only the
  newest of them gets patch releases.

### Patch releases

- Patch releases are published monthly for each supported minor when there are
  fixes to ship.
- Fixes are merged to `main` first. Adding a `backport/release-X.Y` label to the
  pull request opens a backport pull request against the `release-X.Y` branch.
- A `release-X.Y` branch is created when a supported minor needs a patch after
  `main` has moved on to the next minor.
- Critical bugs and security fixes can be released out of band, without waiting
  for the monthly patch.

## New features and enhancements

New features are delivered in minor releases. Patch releases contain bug fixes,
security fixes and dependency updates.

## Version numbers

k0smotron uses [semantic versioning](https://semver.org/): `vMAJOR.MINOR.PATCH`.

- **Major:** breaking changes, such as moving to a new Cluster API contract
  (`v1beta1` to `v1beta2` in k0smotron v2.0).
- **Minor:** a new Cluster API minor, or new features.
- **Patch:** fixes and dependency updates.

## Compatibility

| k0smotron | Cluster API | Cluster API contract |
|---|---|---|
| v2.3.x | v1.13 | v1beta2 |
| v2.2.x | v1.13 | v1beta2 |
| v2.1.x | v1.12 | v1beta2 |
| v2.0.x | v1.11 | v1beta2 |
| v1.10.3 and later | v1.11 | v1beta1 |
| v1.10.0 to v1.10.2 | v1.10 | v1beta1 |

The Cluster API contract of each minor is also listed in
[`metadata.yaml`](https://github.com/k0sproject/k0smotron/blob/main/metadata.yaml).

### Transition to the Cluster API release cycle

k0smotron v2.3 is built on Cluster API v1.13. To align with the Cluster API
cycle, k0smotron v2.4 is built on Cluster API v1.15, skipping v1.14. Until
k0smotron v2.6 ships, there are two supported minors instead of three: v2.3 and
v2.4, then v2.4 and v2.5.
