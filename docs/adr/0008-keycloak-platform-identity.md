# ADR-0008: Keycloak as the platform identity provider (OIDC everywhere)

**Status**: Accepted (core wiring implemented; realm/client provisioning mechanics in ADR-0013) · **Date**: 2026-07

## Context

The platform ships many UIs (ArgoCD, Gitea, Grafana, Console, Harbor, …), each with its own local account system. Without a decision, users accumulate per-service credentials, offboarding is unreliable, and RBAC is inconsistent — disqualifying for production. Options: per-service accounts (status quo), delegating entirely to an external IdP (breaks local/air-gapped parity), or shipping an identity provider in the platform.

## Decision

**Keycloak is the platform's identity provider.** Every identity-aware component authenticates via **OIDC against Keycloak**; authorization flows from **group claims** mapped to each service's role model (ArgoCD RBAC, Gitea orgs, Grafana roles, Kubernetes RBAC via OIDC).

- Keycloak ships as a platform package (enabled in the curated core), backed by CNPG PostgreSQL (local and production alike)
- Realm, groups, users, and per-service OIDC clients are provisioned by the package's config job; client credentials flow to services via ESO (`keycloak-clients` → per-service secrets). The job's idempotency and failure-mode rules are ADR-0013
- Services front their UIs with oauth2-proxy sidecars where they lack native OIDC; native OIDC (ArgoCD, Gitea, Grafana, Harbor, MinIO, Vault) is configured from the same secret chain
- Enterprise directories (LDAP/AD/SAML/social) federate *into* Keycloak — services only ever see Keycloak, so upstream IdP changes touch one place
- Bootstrap credentials (`gitea_admin`, ArgoCD `admin`) are day-0 only: the target flow rotates them into Vault as break-glass credentials once SSO is wired
- Kubernetes API access uses OIDC group claims for human users; workloads use service accounts / workload identity, never Keycloak

## Consequences

- ✅ One login, one offboarding switch, one audit point for humans; same experience local and production
- ✅ RBAC becomes group management in Keycloak instead of N per-service admin panels
- ⚠️ Keycloak becomes availability-critical for *login* (running sessions and reconciliation are unaffected) — HA in production, and break-glass local accounts documented per service
- ⚠️ Each package's OIDC wiring is per-service configuration that must be maintained as packages upgrade (tracked in the [Roadmap](../ROADMAP.md))

## Status note (2026-12-08)

The decision holds and the target flow is implemented. `security/adhar-credential-rotation` (enabled in production, off locally) performs a one-time rotation of `gitea_admin` and the Argo CD `admin` password. It records both as break-glass values in the platform secrets backend, which in production is **OpenBao** rather than Vault (see ADR-0009's amendment). Two components named in the Decision have been replaced. MinIO is disabled in every profile and RustFS is the object store, with its own OIDC console login. The production secrets UI is OpenBao. Single sign-on comes from Keycloak's session, and each oauth2-proxy keeps its own cookie (`_adhar_sso_<client>`). A shared parent-domain cookie was tried and broke token audiences. Keycloak now runs with open sign-up hardening, and its test users are created only in the local profile (2026-12-01).
