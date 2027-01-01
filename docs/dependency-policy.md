# Dependency policy

## MongoDB driver: intentionally staying on 7.x

**As of January 1, 2027, NeoHabitat intentionally stays on the Node.js `mongodb`
driver 7.x in `/pushserver`, `/habibots` and `/db`.**

### Why

- Past MongoDB version changes broke compatibility with Elko, which reads the
  same records through its own Java driver.
- Driver 8 requires Node.js 22.24 or newer. Our images use Node 20.
- Driver 8 brings a stricter BSON library (`bson` 8), BSON being the format
  the shared records are stored in.

### Policy

Upgrade the driver only when a security fix requires it. When that happens, do
a full compatibility check against Elko before merging.

Merging to `master` deploys to production, so the check has to come first.

### Deferred Dependabot PRs

| PR | Directory | Bump |
| --- | --- | --- |
| [#783](https://github.com/frandallfarmer/neohabitat/pull/783) | `/pushserver` | `mongodb` 7.10.0 → 8.0.0 |
| [#787](https://github.com/frandallfarmer/neohabitat/pull/787) | `/habibots` | `mongodb` 7.10.0 → 8.0.0 |
| [#788](https://github.com/frandallfarmer/neohabitat/pull/788) | `/db` | `mongodb` 7.10.0 → 8.0.0 |

There is deliberately no `ignore` rule for `mongodb` in
[`.github/dependabot.yml`](../.github/dependabot.yml), because it could also
suppress the security updates this policy depends on.
