# Kargo step and subscription schemas

Copied unchanged from [akuity/kargo](https://github.com/akuity/kargo) (Apache-2.0)
at the tag in `VERSION`:

- `steps/` from `pkg/promotion/runner/builtin/schemas/` — one `<step>-config.json`
  per promotion step the platform's Stages use, plus the files they `$ref`.
- `subscriptions/` from `pkg/subscription/schemas/`.

`kargo_upgrade_test.go` checks what the Project and Application compositions
compose against them. Kargo validates a step's `config` only when a promotion
runs, so this is where a field an upgrade removed shows up before a cluster does.

When `packages/application/kargo/generate-manifests.sh` moves to a new Kargo,
copy the same files from the new tag and update `VERSION`;
`TestKargoVersionPinsAgree` fails until both agree. A Stage that starts using a
step not listed here needs that step's schema copied in too.
