# Changelog

All notable changes to this project are documented here. The format is based on
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project
adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Changed

- `POST /api/install` checks its caller: a JSON body, no cross-origin browser
  requests, and (in `oidc` mode, the default with an auth-enabled `NebariApp`)
  a Keycloak access token forwarded by the gateway, verified against the realm
  JWKS and required to carry a `catalog.auth.adminGroups` group. Without an
  auth mode, commits are refused and previews still work.
- Install requests are validated (published version, DNS-1123 namespace,
  integer sync wave, values as a YAML mapping) and the Application is built as
  a typed object marshalled with `sigs.k8s.io/yaml` instead of a text template.
- Generated Applications default to the `nebari-apps` project.
- The Argo CD Role grants `patch` only on the root app.
- New ingress `NetworkPolicy`, rendered with the `NebariApp`, admitting the
  gateway and the landing page's health prober.

### Added

- Initial release of `nebari-catalog-pack`.
- Registry discovery: enumerate packs from a Quay/OCI registry (default
  `quay.io/nebari/charts`) with best-effort `pack-metadata.yaml` enrichment.
- GitOps install: generate an ArgoCD `Application` (OCI or git source) and commit
  it into the cluster's GitOps repo, then nudge ArgoCD and poll for health.
- templ/htmx card gallery served by a single Go binary.
- Helm chart packaging the service as a Nebari software pack (gated `NebariApp`,
  scoped RBAC, admin-only auth default).
