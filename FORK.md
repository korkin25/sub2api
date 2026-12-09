# Fork maintenance

This fork tracks [Wei-Shaw/sub2api](https://github.com/Wei-Shaw/sub2api).

- `main` tracks upstream application code and retains only this fork's Helm
  chart and GHCR publishing workflow. Images for deployment are built only
  from `main`; each fork patch that is still needed lands on `main` as its own
  change, one at a time.
  Updating `main` does not update a deployment pinned to an image digest.
- Upstream workflows run on `main` without their `schedule` triggers, because
  scheduled runs inherited from upstream can make GitHub pause workflows on a
  fork. Every upstream sync removes any `schedule` trigger it brings back (at
  `87d122ded` only `security-scan.yml` had one).
- Upstream's macOS `shell` job in `backend-ci.yml` runs only in
  `Wei-Shaw/sub2api`: GitHub never assigns a hosted `macos-15` runner to this
  fork's jobs (no runner, no steps, cancelled after 15 minutes), and its
  deploy-script tests need macOS (BSD `stat`). This fork does not change those
  scripts. Every upstream sync keeps that `if:` guard.
- `integration/reset-policies` is frozen on upstream v0.2.15. It combined the
  reset policies, quota recovery and OAuth WebSocket creation defaults below;
  none of them is part of `main`.

The December 2026 refresh of `main` merges upstream
`87d122ded648e96a74bcdb1c5ab92fabd29cc1b5` (`v0.2.28-2-g87d122ded`: v0.2.28
plus two sponsors updates) without any application patch.

## Patches on `main`

| Change | Behavior | Upstream |
| --- | --- | --- |
| `feature/inf-195` | Codex credits: an OpenAI OAuth account with spendable credits is neither paused by quota (`auto_pause_*`, the reset-credit wait, the OpenAI scheduling threshold) nor frozen until the window reset by a 429 (gateway or account test); `x-codex-credits-*` response headers refresh `codex_credits_snapshot`. Spent credits keep the window freeze; accounts frozen or paused before credits become available again stay so until reset or a manual clear. Only the scheduler's wait for a reset credit is skipped: with auto reset-credit enabled the reset worker still redeems at its threshold (spending order is a separate change); there is no per-account opt-out yet | issue [#7882](https://github.com/Wei-Shaw/sub2api/issues/7882), PR [#7883](https://github.com/Wei-Shaw/sub2api/pull/7883) (429 only) |

## Patch ownership

Use upstream's HTTP Responses beta-header forwarding (#7617), Claude reset
status (#7684, replacing #7589), and manual Claude reset redemption (#7726,
adapting #7591). Do not reintroduce their old fork implementations.

The following proposals are not in `main`; each one returns, if still needed,
as its own change on top of the refreshed `main`:

| PR | Behavior | Dependency | Fork branch |
| --- | --- | --- | --- |
| [#7590](https://github.com/Wei-Shaw/sub2api/pull/7590) | Reset only after the eligible account cohort is exhausted | upstream | `feat/reset-exhausted-cohort` |
| [#7592](https://github.com/Wei-Shaw/sub2api/pull/7592) | Redeem expiring credits only with a measured quota benefit | #7590 | `feat/reset-expiring-useful` |
| [#7593](https://github.com/Wei-Shaw/sub2api/pull/7593) | Separate provider policies and Claude automation | #7590 and #7592; upstream native Claude redemption | `feat/reset-policy-controls` |
| [#7627](https://github.com/Wei-Shaw/sub2api/pull/7627) | Configurable WSv2 default for newly created OAuth accounts | upstream | `feat/oauth-ws-default` |

Global policy enforcement (`RESET_POLICY_*`) and recovery of stale account
cooldowns were integration-specific and are not in `main` either. Upstream's
manual reset implementation uses its own durable fence scope
(`claude_reset_org_fence`). Images built from `integration/reset-policies`
before its v0.2.15 refresh, including `eade602815d1`, wrote redemption records
under `claude_reset_account_fence`, which upstream does not read. Before
deploying `main` over such an image, check `idempotency_records` for rows of
that scope; an unresolved one must be reconciled first.

Refresh stacked proposals in dependency order, preserve upstream quota-query
backoff, and verify provider/group/model isolation and uncertain redemption
outcomes. Keep packaging changes out of upstream feature PRs.

## Earlier fork code

Patch work looks for its commits in these refs:

- `main` before the December 2026 refresh is `72a69cade`, the first parent of
  merge `048e35ac6`; it stays in the history of `main`.
- The image tagged `integration-reset-policies` and `sha-eade602`
  (`sha256:eaa9d13428c7df1b0a972034f8fd6b0d992bcefa39e243c6b93eb781685ba032`)
  is built from `eade602815d1`, which stays in the history of
  `integration/reset-policies`.
- Each proposal above keeps its fork branch.
