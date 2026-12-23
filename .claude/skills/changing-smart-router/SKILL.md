---
name: changing-smart-router
description: Use when adding or changing a smart router counter, shadow comparison, scoring key, routing reason or router admin view in traefik-llmgateway, or when deciding whether classifier v3 should replace v2. Lists every file that one new counter touches, the checks before a push, and what the live numbers can prove. Not for rolling out a release to the home cluster (use operating-llmgateway in the home kubernetes repository) and not for provider, auth or limit code.
---

# Changing the smart router

The `smart-router` and `yaegi` rules hold the invariants. This skill holds the procedure.

## Add a counter

A counter that misses one of these places compiles and then shows nothing, or shows it for one instance only.

| Step | File |
|---|---|
| Compute the value while classifying | `smart_router_classify.go` |
| Copy it to the plan as a tier name | `smart_router_plan.go` |
| Per-instance map, add and snapshot | `smart_router_metrics.go`, counted in `recordRouterAttempt` |
| Shared key, key list, name list and read loop | `smart_router_shared.go` |
| Admin JSON | `admin_routers.go` |
| Types, panel model, panel and mock data | `webui/src/types/api.ts`, `webui/src/lib/router-panel.ts`, `webui/src/panels/RouterPanel.vue`, `webui/mock/scenarios.ts` |
| Interpreter probe | `tools/yaegi-check/router_v3.go` |
| User text | `README.md`, "Shadow comparison" and "Observability" |

`readRouterShared` reads values by position. The name list and the read loops must have the same order.

Test the instance scope and the shared scope. `newBehavioralRedisServer` gives a test a store.

A new field on `smartClassification` that only the shadow sets must be cleared in the two tests that compare whole
structs: `TestSmartV3ShadowNeverChangesLive` and `TestRouterV2DefaultsUnchanged`.

## Rebuild the admin panel

`make admin-ui` builds `webui/` and writes `admin_assets_gen.go`. Commit both together. CI does not build the panel. In an
interactive zsh here `npm` is an alias for pnpm, which has no `ci` command. The Makefile is not affected.

## Check before a push

1. `collab verify` runs vet, lint, all tests and the Yaegi check.
2. `cd webui && node_modules/.bin/vitest run` for a panel change.
3. `make yaegi-bench` for a change on the scoring path.
4. Rerun a failed timing test alone, and on `main`, before you call it unrelated. `TestReservationRefund`,
   `TestLimiter_SlowStore` and `tailwind-sources.spec.ts` failed under heavy machine load on 2026-12-23.

A push of a Go change to `main` starts a release. Push only when the operator asks. `semver.yaml` uses regex matching, and
only a `Semver-Major:` trailer starts a major release.

## Decide on v3

1. Let `shadowAsks` collect for about a week. v3 scores one request in eight.
2. Read the share and the direction of the differences. This shows how much traffic would move, not which answer is
   better.
3. Grade a sample of the asks where the two differ. The gateway stores no prompts, so the operator must approve a way to
   collect them.
4. Switch one router first, and compare its outcome counters before and after.
