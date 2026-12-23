---
paths:
  - "smart_router*.go"
  - "admin_routers.go"
  - "testdata/router_*/**"
  - "tools/router-train/**"
---

# Smart router invariants

- **A new behaviour starts off.** The default config must route as before. `TestRouterV2DefaultsUnchanged` and
  `TestRouterFixturesV1Unchanged` pin this. Do not regenerate a golden file to make them pass.
- **A shadow never changes routing.** It must not change the live rank, reason, score or stored session.
- **No request text in labels, counters or logs.** Labels come from config names or a closed list.
- **Compare classifiers on `shadowAsks`, not on `shadow`.** Session pins, tool-loop steps, floors and keyword rules lift the
  shadow to the live tier, so `shadow` overstates agreement.
- **Agreement is not quality.** A language model wrote the fixture asks and labels, and nobody graded an answer.
- **Do not tune on `router_fixtures_holdout4`.** Its results were read, so it proves nothing new. A new claim needs a new
  blind set.
- **The session changes a score.** v2 reads the last score for a short follow-up, and a pin drops one tier at a time. A
  test of a single score needs a fresh session or a long, clear ask.
- **v3 stays opt-in.** On ask sources that it did not see it under-routes 20.4%, against 17.7% for v2.
