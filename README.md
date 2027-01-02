# traefik-llmgateway

A [Traefik](https://traefik.io) middleware plugin that turns a Traefik
instance into a multi-provider LLM gateway: one endpoint, several upstream
providers, per-user API keys organised into groups, request/token/cost
limits, and a registry plus authenticated proxy for in-cluster MCP servers
and A2A agents.

It runs in either of two forms from this one codebase — as a
[Yaegi](https://github.com/traefik/yaegi)-interpreted Traefik middleware
plugin, the same way [`traefikoidc`](https://github.com/lukaszraczylo/traefikoidc)
does, configured per-middleware in Traefik's dynamic configuration; or as
a standalone compiled binary behind any reverse proxy. The plugin form needs
no sidecar and no companion service; the binary form exists because
streaming arrives token-by-token there and buffered in the plugin. See
[Deployment modes](#deployment-modes).

**Status:** stable at **v1.0**. Configuration keys, endpoints, and
behaviour now follow semver — breaking changes wait for a major release
instead of landing between patches, as they could before 1.0.

Feature-complete, all gates green (unit tests, `-race`, `yaegi-check`,
integration), and published to the Traefik Plugin Catalog. One behaviour
worth knowing before you deploy: [streaming is delivered buffered rather
than token-by-token](#known-limitations) under the current Traefik + Yaegi
combination — which is exactly what running the [standalone
binary](#deployment-modes) instead fixes.

## What it is

- A unified, OpenAI-compatible surface (`/v1/chat/completions`,
  `/v1/embeddings`, `/v1/rerank`, `/v1/models`) that translates requests and
  responses to and from Anthropic's and Google Gemini's own wire formats, so
  any OpenAI-SDK-compatible client can talk to all three providers through
  one API shape.
- An Anthropic-compatible surface (`POST /v1/messages`) for Anthropic SDK
  clients — including Claude Code — to talk to any configured provider in
  Anthropic's own Messages API shape; see [Anthropic Messages API
  (`/v1/messages`)](#anthropic-messages-api-v1messages).
- Native passthrough per provider (`/{provider}/...`) for callers that want
  a provider's own wire format untouched, with the gateway injecting that
  provider's own API key and still enforcing auth and limits.
- Per-user API keys, organised into groups that control which providers,
  models, MCP servers, and agents a user can reach, plus request/token/cost
  limits enforced per user and per group.
- A registry and authenticated reverse proxy for MCP servers and A2A
  agents, so those can sit behind the same gateway, the same auth, and the
  same group-based visibility rules as the LLM traffic.

<details>
<summary><b>Request flow diagram</b> (mermaid — renders on GitHub)</summary>

```mermaid
flowchart LR
    Req["incoming request"] --> Route{"route<br/>ServeHTTP: path+method dispatch"}
    Route -->|"a recognized route:<br/>/v1/models, /v1/chat/completions,<br/>/v1/embeddings, /v1/rerank,<br/>/v1/mcp/servers,<br/>/v1/agents, /mcp (federated),<br/>/mcp/name/...,<br/>/a2a/name/..., or /providerName/...<br/>for a known provider"| Auth["auth (per branch)<br/>identify(): key digest lookup"]
    Route -->|"no route matches"| Fallback["passthroughUnknown ? next : 404<br/>never calls identify()"]
    Auth -->|"no match"| E401["401 authentication_error"]
    Auth -->|"user, group"| Branch{"branch"}
    Branch --> Models["GET /v1/models"]
    Branch --> Unified["POST /v1/chat/completions<br/>POST /v1/embeddings<br/>POST /v1/rerank"]
    Branch --> Registry["GET /v1/mcp/servers, /v1/agents"]
    Branch --> MCP["MCP/A2A proxy"]
    Branch --> Federated["POST /mcp (federated JSON-RPC)"]
    Branch --> Passthrough["native passthrough"]
    Unified --> Resolve["resolve model<br/>registry.resolve"]
    Resolve -->|"unknown/denied"| E404["404 / 403"]
    Resolve --> Limit1["limiter.checkAndCount"]
    MCP --> Limit2["limiter.checkAndCount"]
    Federated --> Limit4["limiter.checkAndCount"]
    Passthrough --> Limit3["limiter.checkAndCount"]
    Limit1 -->|"over budget"| E429["429 / 503"]
    Limit2 -->|"over budget"| E429
    Limit3 -->|"over budget"| E429
    Limit4 -->|"over budget"| E429
    Limit1 --> Exec["execute: translate + call adapter"]
    Limit2 --> ExecProxy["execute: reverse proxy"]
    Limit3 --> ExecProxy
    Limit4 --> ExecFed["execute: answer locally, or<br/>JSON-RPC call(s) to backend server(s)"]
    Exec --> Account["account: usage, cost"]
    Account --> Resp["respond to client"]
    ExecProxy --> Resp
    ExecFed --> Resp
    Models --> Resp
    Registry --> Resp
```

</details>

Every route the plugin recognises is handled entirely inside the
middleware — `next` (the router's configured backing service) is only
reached when a request matches none of the plugin's routes and
`passthroughUnknown` is `true`.

## Deployment modes

The same codebase runs in two forms. Pick one; they are not deployed
together.

| | **(A) Traefik plugin** | **(B) Standalone binary** |
|---|---|---|
| How it runs | Yaegi-interpreted inside Traefik | compiled process behind a reverse proxy |
| Configured by | `Middleware` CR / dynamic config | a YAML or JSON config file |
| **Streaming** | **buffered** ([why](#known-limitations)) | **incremental** |
| Config hot-reload | automatic, on CR change | automatic, on file change or SIGHUP ([how](#config-reload-in-the-binary)) |
| Extra moving parts | none | one Deployment + Service + image |
| Distribution | Traefik Plugin Catalog | release image and binaries ([below](#running-the-binary)) |

**Form (A) is still the default** and nothing about it changed. Choose form
(B) for one reason: SSE arrives token-by-token. Traefik hands the
interpreted plugin a synthetic `http.ResponseWriter` that does not carry
`http.Flusher` across Yaegi's reflect boundary, so every flush the plugin
performs is a no-op and the whole response lands at once when the handler
returns ([traefik/traefik#10269](https://github.com/traefik/traefik/issues/10269)).
Compiled, the identical assertion in `statusTrackingWriter.Flush`
(`errors.go`) succeeds against a real `*http.response` and chunks reach
the client as they are produced.

Everything else is the same code: the same routing, auth, limits,
accounting, admin API and MCP/A2A proxy, and the same `literal` /
`env:NAME` / `file:/path` [secret forms](#secret-forms).

### Running the binary

Each release publishes a signed multi-arch image (linux/amd64, linux/arm64)
and `llmgateway_v<version>_<os>_<arch>.tar.gz` binaries for linux and darwin.
GoReleaser builds both from `cmd/gateway`:

```sh
docker run -p 8080:8080 -v "$PWD/config:/etc/llmgateway:ro" \
  ghcr.io/lukaszraczylo/traefik-llmgateway:<version>
cosign verify ghcr.io/lukaszraczylo/traefik-llmgateway:<version> \
  --certificate-identity-regexp 'https://github.com/lukaszraczylo/' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

For Kubernetes, [`examples/standalone/`](examples/standalone/) is a complete
kustomization: a 3-replica Deployment with restart draining, a Service, a
PodDisruptionBudget, the config as a `configMapGenerator` (an edit rolls
the pods), placeholder Secrets for provider keys and users, and an optional
Traefik IngressRoute with a long response timeout. Apply it with
`kubectl apply -k examples/standalone`.

To build from source:

```sh
make build-binary                  # -> bin/llmgateway
make docker-build IMAGE=registry.example/llmgateway:v1 PLATFORMS=linux/amd64,linux/arm64
./bin/llmgateway -config /etc/llmgateway/config.yaml
```

#### Binary quickstart

This starts one gateway with the dashboard on. It needs an OpenAI key in
`OPENAI_API_KEY`.

```sh
export LLMGW_ADMIN_KEY="sk-llmgw-$(openssl rand -hex 24)"
cat > config.yaml <<'EOF'
providers:
  openai:
    type: openai
    apiKey: env:OPENAI_API_KEY
    discovery: true
groups:
  admins:
    providers: []
users:
  inline:
    - name: admin
      group: admins
      apiKey: env:LLMGW_ADMIN_KEY
      admin: true
admin:
  enabled: true
EOF
./bin/llmgateway -config config.yaml -check
./bin/llmgateway -config config.yaml -listen 127.0.0.1:8080
```

Build the binary first with `make build-binary`, or take one from a release.
Open `http://127.0.0.1:8080/admin` and sign in with the value of
`LLMGW_ADMIN_KEY`. The listen address is local only, because the binary
serves plain HTTP. Put a TLS proxy in front of it before you expose it.

#### Check a config

`-check` decodes the file with the strict decoder, runs the construction
checks, prints the result and exits with `0` or `1`. It serves nothing. It
contacts no provider, Redis, identity provider or telemetry endpoint. It
reads every `env:` and `file:` reference and the users file, so run it where
those exist. It does not print secret values in its errors.

Plugin users can use it too. Traefik ignores unknown keys, and `-check`
reports them. Save the `spec.plugin.llmgateway` block to a file and check it:

```sh
kubectl get middleware llmgateway -n traefik \
  -o jsonpath='{.spec.plugin.llmgateway}' > llmgateway.json
llmgateway -config llmgateway.json -check
```

Every flag has a matching `LLMGW_*` environment variable. An explicitly
passed flag always beats the environment.

| Flag | Env | Default |
|---|---|---|
| `-config` | `LLMGW_CONFIG` | `/etc/llmgateway/config.yaml` |
| `-listen` | `LLMGW_LISTEN` | `:8080` |
| `-name` | `LLMGW_NAME` | `gateway` (the `llmgw[<name>]` log prefix) |
| `-log-level` | `LLMGW_LOG_LEVEL` | `info` |
| `-shutdown-timeout` | `LLMGW_SHUTDOWN_TIMEOUT` | `30s` |
| `-drain-delay` | `LLMGW_DRAIN_DELAY` | `5s` |
| `-health-path` | `LLMGW_HEALTH_PATH` | `/healthz` |
| `-ready-path` | `LLMGW_READY_PATH` | `/readyz` |
| `-reload-interval` | `LLMGW_RELOAD_INTERVAL` | `5s` (`0` turns polling off) |
| `-reload-drain-timeout` | `LLMGW_RELOAD_DRAIN_TIMEOUT` | `10m` |
| `-check` | none | off (see [Check a config](#check-a-config)) |

`-log-level` filters **only the binary's own lifecycle lines**. The
gateway's own `INFO`/`WARN`/`ERROR` output is written unconditionally to
stderr by the root package (`logger.go`) and is never filtered.

The config file is the same structure as the plugin's `plugin.llmgateway`
block, hoisted to the top level — so a `Middleware` CR's `spec.plugin.llmgateway`
can be lifted into a `ConfigMap` unchanged. `.json` is accepted directly.
The file must hold one document. The binary refuses data after the JSON value
and a second YAML document with content. An empty or `null` document, for
example after a closing `---` line, is accepted.

### Config reload in the binary

The binary reads the config file every `-reload-interval` and on `SIGHUP`.
When the content changes, it builds a new gateway from the file. A polled
change applies after two identical reads one interval apart, so it takes up
to two intervals. Startup and `SIGHUP` read the file twice with a 200ms
pause, and repeat until two reads agree. They refuse a file that keeps
changing. A writer that stops for longer than the pause can still leave a
partial file that loads. Only an atomic rename over the config file gives
full protection. If the build
succeeds, new requests go to the new gateway at once. Requests already
running finish on the old gateway, which then closes. The old gateway
stays open, with its Redis client, until its last request ends, however
long that takes. No request is cancelled. A replaced gateway that still has
requests after `-reload-drain-timeout` logs a warning with the running
count, and repeats it every `-reload-drain-timeout`. `-reload-drain-timeout`
must be positive.

- **A bad file changes nothing.** A file that does not parse, has an
  unknown key or fails validation is logged at error level. The old
  gateway keeps serving. The binary tries again on every check, because
  the cause can be outside the file, such as a secret file that is not
  mounted yet. It logs each distinct error once.
- **A failed reload shows on `/metrics`.** `llmgateway_config_reload_failed`
  is `1` until a reload succeeds or the file again holds the serving config.
- **`SIGHUP` always rebuilds**, even when the content is unchanged. Use it
  after you rotate a secret that a `file:/path` reference reads. A `SIGHUP`
  during startup rebuilds once the binary serves. A shutdown signal during a
  rebuild discards the new gateway.
- **The check compares content, not timestamps.** A Kubernetes `ConfigMap`
  mount, which swaps a symlink, reloads within two intervals.
- **A rebuilt gateway starts with fresh in-process state.** Without Redis,
  this resets the counters, breakers and learned limits. With Redis, they
  are shared and survive. The users file (`usersFile`) reloads by itself
  and needs no config change.

### Things that differ from the plugin, and will bite you

- **`metrics.allowedCIDRs` inverts from closed to open.** This is the one
  that matters. Behind Traefik, every request's `RemoteAddr` is Traefik's
  own pod IP — inside the pod CIDR that `allowedCIDRs` is meant to be
  narrowed to — so the keyless-scrape allowlist starts admitting anyone
  who can reach Traefik. **Drop `metrics.allowedCIDRs` from a binary
  config** and require an admin key. The binary logs this warning at
  warn level on startup whenever `metrics.allowedCIDRs` is non-empty
  (`metricsCIDRWarning`, `cmd/gateway/main.go`). Full explanation under
  [Metrics](#metrics).

- **An unrecognized config key refuses to start, not silently ignored.**
  The binary's own JSON decode (after the YAML round-trip, `loadConfig`)
  uses `encoding/json`'s `DisallowUnknownFields`, so a typo like
  `alowedCIDRs` for `allowedCIDRs` is a startup error (key matching stays
  case-insensitive, so `allowedCidrs` still binds to `allowedCIDRs`), not a config that
  boots with that setting silently off. This applies only to the
  standalone binary's own decode — the Traefik-plugin form stays on
  Traefik's own, more lenient decoder.

- **Set `responseHeaderTimeout` on the Traefik side, or long generations
  die at the proxy.** Traefik now talks to this gateway over HTTP as a
  normal upstream, which means the router's `ServersTransport` timeouts
  apply — and a non-streaming completion can take **minutes** to produce
  its first response header. Set it explicitly to `0` (no limit) or to
  something longer than your slowest generation:

  ```yaml
  apiVersion: traefik.io/v1alpha1
  kind: ServersTransport
  metadata:
    name: llmgateway
  spec:
    forwardingTimeouts:
      dialTimeout: 10s
      responseHeaderTimeout: 0   # a long completion returns no header for minutes
      idleConnTimeout: 90s
  ```

  Do not set `idleConnTimeout` low either: it reaps pooled connections
  between requests, but a short value churns them under streaming load.
  The correct per-request bound is the gateway's own
  [`requestTimeout`](#request-timeout) — a progress-based watchdog, five
  minutes by default — not a proxy deadline.

- **Config changes reload on their own.** Traefik rebuilds the plugin
  automatically on a CR change. The binary reloads when the file content
  changes and on `SIGHUP`; see [Config reload in the binary](#config-reload-in-the-binary).
  A checksum of the `ConfigMap` in the Deployment's pod annotations, so an
  ArgoCD sync restarts the pods, is optional.

  **The users file is the exception and needs none of this.** It still
  hot-reloads on its own 5-second mtime poll from the request path, exactly
  as in the plugin form. Do not add a watcher for it — it would race the
  existing one.

- **Provider keys resolve once per gateway build.** In the binary, `SIGHUP`
  rebuilds the gateway and picks up a rotated `file:` provider key. In the
  plugin form, a rebuild is the only way. Only file-sourced *user* keys
  re-resolve on the users-file reload.

- **Mount the same secret volumes.** A `file:/llmgw/providers/openai`
  `apiKey` reads that exact path in the binary too. Reproduce the volumes,
  or the gateway fails construction.

- **`passthroughUnknown` has no meaning.** Traefik is in front of this
  process, not behind it, so there is no downstream. The binary logs a
  warning and returns a clean OpenAI-shaped 404 for unknown routes. Route
  non-gateway paths in Traefik instead.

- **The binary closes the connection after an early refusal.** This applies to
  an HTTP/1 request with a body. The reply can come before the gateway reads
  the whole body. If that reply is a refusal (`400` or above), the connection
  closes. It also closes after any such reply to `GET` or `HEAD`. The rest of
  the body has 5 seconds to arrive.

### Health, readiness and shutdown

The binary adds `GET /healthz` and `GET /readyz`; the gateway package
itself has no health route. Liveness is unconditional — making it depend
on a provider or on Redis would turn any upstream outage into a restart
loop. Readiness is true from a successful construction until shutdown
begins, and deliberately does **not** depend on discovery or Redis:
warm-fill failures are non-fatal by design, and `redis.failOpen` means a
Redis loss degrades to in-process counters rather than failing requests.

Startup blocks on a synchronous discovery warm-fill for every provider
with `discovery: true`, which on a large provider set runs for **minutes**
before the listener opens. Size a `startupProbe` for it rather than a
short readiness `initialDelaySeconds`, or the pod flaps through every
rollout.

Shutdown fails readiness first, waits `-drain-delay` so the load balancer
drops the endpoint, then stops accepting and waits up to
`-shutdown-timeout` for in-flight requests. When that time ends, the binary
cancels the requests that still run and logs how many it cut. It gives them
5 seconds to record their usage, then closes their connections. Raise
`-shutdown-timeout` and `terminationGracePeriodSeconds` together where long
streams matter. The grace period must cover the drain delay, the shutdown
timeout and these 5 seconds.

Neither probe path should be routed from a public Traefik entrypoint. If a
provider is ever named `healthz`, rename it or move the probe with
`-health-path`; the binary matches its own paths first.

### Telemetry

Unchanged, and no new flag: `oss-telemetry` reads `DO_NOT_TRACK`,
`OSS_TELEMETRY_DISABLED` and `TRAEFIK_LLMGATEWAY_DISABLE_TELEMETRY` from
the process environment, so setting one on the Deployment works exactly as
it does on the Traefik pod (see [Anonymous usage
reporting](#anonymous-usage-reporting)). The binary logs an opt-out at
startup only for a value the client honours (`1`, `true`, `yes`, `on`) and
warns about any other non-empty value. A locally built binary carries the `0.0.0-dev` sentinel
and never pings regardless.

```yaml
env:
  - name: DO_NOT_TRACK
    value: "1"
```

## Quickstart

### Static configuration

The plugin is in the Traefik Plugin Catalog, so the catalog form of static
configuration works:

```yaml
experimental:
  plugins:
    llmgateway:
      moduleName: github.com/lukaszraczylo/traefik-llmgateway
      version: v1.0.3
```

You can also load it as a
[`localPlugin`](https://doc.traefik.io/traefik/plugins/#defining-a-local-plugin),
mounting this repository's source into the Traefik container at
`<plugins-local dir>/src/github.com/lukaszraczylo/traefik-llmgateway`.
That form tracks a branch instead of a pinned release, which suits
development and any deployment that wants to follow `main` — see
[`examples/docker-compose.yml`](examples/docker-compose.yml) for a
working, tested setup that does exactly this:

```yaml
# traefik static config (traefik.yml / --experimental.localPlugins.*)
experimental:
  localPlugins:
    llmgateway:
      moduleName: github.com/lukaszraczylo/traefik-llmgateway
```

The catalog form above pins a released tag instead, which is the better
default for production: a pod restart cannot pick up a change you have not
deployed on purpose.

### Dynamic configuration

A minimal single-provider middleware, one group, one user:

```yaml
http:
  middlewares:
    llmgateway:
      plugin:
        llmgateway:
          providers:
            openai:
              type: openai
              apiKey: "env:OPENAI_API_KEY"
              models: ["gpt-5-mini", "gpt-4o"]
          groups:
            default:
              providers: [] # empty = every configured provider is allowed
          users:
            inline:
              - name: alice
                group: default
                apiKey: "env:LLMGW_KEY_ALICE"
```

> Write an "allow everything" group as `providers: []` (an explicit empty
> list), not a bare `{}`. See the note at the top of
> [`examples/kubernetes.yaml`](examples/kubernetes.yaml) — confirmed
> against Traefik's **file provider**, twice, with this exact plugin build:
> a bare `default: {}` fails plugin construction with
> `expected a map, got 'string'`; `default: {providers: []}` loads cleanly.
> Not tested against the Docker/ECS label providers or the Kubernetes CRD
> provider — no claim either way for those. An explicit empty list means
> the same thing as an empty object (all values allowed), so writing it
> this way costs nothing even where the bug does not apply.

Attach the middleware to a router the same way as any other Traefik
middleware. The router's backing service is never actually reached unless
`passthroughUnknown: true` and the request matches none of the plugin's
routes — a small dummy service (`traefik/whoami`, or any always-up
internal service) is enough.

Call it:

```sh
curl http://llm.example.com/v1/chat/completions \
  -H "Authorization: Bearer $LLMGW_KEY_ALICE" \
  -H "Content-Type: application/json" \
  -d '{"model":"gpt-5-mini","messages":[{"role":"user","content":"hi"}]}'
```

## Full configuration reference

Every limit or visibility list follows one convention throughout: **empty
or omitted means unlimited / all**. Field names below are the exact JSON
keys the plugin's Go structs expect (`llmgateway.go`); Traefik's dynamic
config accepts them as YAML, which decodes to the same JSON shape.

### `Config` (top level)

| Field | Type | Default | Semantics |
|---|---|---|---|
| `providers` | `map[string]ProviderConfig` | — | Required, at least one entry, or the plugin refuses to construct. |
| `groups` | `map[string]GroupConfig` | `{}` | Optional. A user references one or more of these groups by name (`UserConfig.group`/`groups`); an unknown reference is a construction error. |
| `pricing` | `map[string]ModelPricing` | `{}` | Per-model USD/1M-token overrides, keyed by model id (bare or `provider/model`). Merged over, not replacing, the built-in table (`pricing.go`). Every entry is validated at construction — see [Limits and accounting](#limits-and-accounting). |
| `allowUnpricedWithCostBudget` | `bool` | `false` | `false`: a request for a model with no known price — no `pricing` override, no built-in table entry, and no `modelMeta` entry marking it `free: true` — is refused with **402** whenever the caller's user or group has `costPerDayUSD`/`costPerMonthUSD` configured, since that budget could not otherwise be enforced. Applies to the unified routes and to native passthrough when the model is identifiable from the request body or from a `deployments`, `engines` or `run` path segment. A path model is priced instead of the body model, so a deployment name needs its own `pricing` entry. Passthrough also refuses with **402** a JSON object body whose top-level `model` is repeated, or is missing at any size (Gemini is exempt, since its model is in the URL). For a body over 64KiB the gateway first reads the body up to the smaller of `maxRequestBytes` and the 32MiB passthrough cap (a body whose JSON object does not close within that bound gets **413**) because the first 64KiB did not settle it. A priced `model` placed after 64KiB is served. A top-level key that equals `model` only without regard to case (`Model`, `MODEL`) is refused, alone or beside `model`, like a repeated `model`. A leading UTF-8 BOM is skipped. On a path billed by token (generation, embeddings, rerank) the gateway reads the body whatever its `Content-Type` says, and a non-empty body that is not one JSON object gets **400**. Three shapes are still not gated: Gemini passthrough, whose model is in the URL, and on other paths a body with a binary `Content-Type` or a body under 64KiB that is not a UTF-8 JSON object (an array, a scalar, UTF-16 or UTF-32 JSON); these can reach an unpriced model at recorded cost `0`. A native endpoint whose JSON object has no `model`, such as batches, threads or vector stores, gets **402** for a caller with a cost budget. `true` serves the request anyway, billing it as unpriced (cost `0`) — prefer adding the missing `pricing` entry instead. A caller with no cost budget configured is unaffected either way. |
| `mcpServers` | `map[string]TargetConfig` | `{}` | MCP server registry; see [MCP/A2A](#mcp-and-a2a). |
| `agents` | `map[string]AgentConfig` | `{}` | A2A agent registry; see [MCP/A2A](#mcp-and-a2a). |
| `users` | `UsersConfig` | — | Inline and/or file-backed API-key holders. With none configured, every request is unauthenticated and gets 401. |
| `oidc` | `*OIDCConfig` | `nil` (disabled) | Admit OIDC bearer tokens as per-person virtual users — see [OIDC users (Open WebUI)](#oidc-users-open-webui). `nil` keeps key-only authentication. |
| `redis` | `RedisConfig` | — | Distributed limit-counter backend. Omitted means in-process counters only (per-replica, approximate across multiple Traefik instances). |
| `retry` | `RetryConfig` | `{}` (disabled) | Same-provider retry for transient upstream failures — see [Retry](#retry). Omitted or `enabled: false` means no retry: every request makes exactly one upstream attempt, byte-identical to a gateway built before this field existed. |
| `failover` | `FailoverConfig` | `{}` (disabled) | Cross-provider failover for a bare model id more than one configured provider serves — see [Failover](#failover). Omitted or `enabled: false` means no failover, byte-identical to a gateway built before this field existed. `enabled: true` opts in; a deployment with no overlapping providers behaves exactly as before regardless of this setting either way. |
| `requestTimeout` | `string` (Go duration) | `5m` | Progress-based upstream request timeout, applied to every provider adapter call, native passthrough, and the MCP/A2A target proxy — see [Request timeout](#request-timeout). **Behavior change for every deployment**: before this field existed, no timeout was set at all, so a provider that accepted a connection and then went silent hung the request forever. A provider's own `requestTimeout` (`ProviderConfig`) overrides this. Empty means the default; a value that fails to parse, or parses to zero or a negative duration, is a construction error. |
| `cache` | `CacheConfig` | `{}` (disabled) | Opt-in Redis-backed response cache for unified non-streaming chat, `/v1/messages` and embeddings — see [Caching](#caching). Omitted or `enabled: false` means no caching, byte-identical to a gateway built before this field existed. |
| `breaker` | `BreakerConfig` | `{}` (every default) | Per-provider discovery circuit breaker — see [Provider health (discovery circuit breaker)](#provider-health-discovery-circuit-breaker). Every field is individually zero-means-default; a provider whose discovery never fails is unaffected regardless of what this block contains. |
| `targetHealth` | `TargetHealthConfig` | `{}` (probes off) | Health tracking for MCP servers and A2A agents — see [MCP and A2A](#mcp-and-a2a)'s "Target health" section. Passive recording and exposure stay on regardless of this block; `enabled` gates only the active probe sweep. |
| `admin` | `*AdminConfig` | `nil` (disabled) | Read-only admin dashboard — see [Admin](#admin). `nil` or `enabled: false` means the `/admin*` routes are not registered at all. |
| `metrics` | `*MetricsConfig` | `nil` (disabled) | Prometheus text-exposition endpoint — see [Metrics](#metrics). `nil` or `enabled: false` means the metrics route is not registered at all. |
| `modelAliases` | `map[string]string` | `{}` | Operator-defined alias id → target model id — see [Model aliases](#model-aliases). Omitted or empty means no aliases, byte-identical to a gateway built before this field existed. |
| `smartRouters` | `map[string]SmartRouterConfig` | `{}` | Virtual models that route each request to a real model by estimated complexity — see [Smart routers](#smart-routers). Omitted or empty means no routers, so behaviour matches a gateway built before this field existed. |
| `requireModelPrefix` | `bool` | `false` | When `true`, a model resolves only as `provider/model` or as a `modelAliases` id. A bare id returns 404 `unknown model` and `GET /v1/models` lists no bare ids. `false` keeps the sorted-first bare-id collision winner. |
| `stripClientAnthropicBeta` | `bool` | `false` | When `true`, `POST /v1/messages` does not forward the client's `anthropic-beta` header to the provider, as native passthrough already does. `false` forwards it, so a client can enable beta features on the operator's own Anthropic account. |
| `modelMeta` | `map[string]*ModelMetaConfig` | `{}` | Per-model context-window and cost overrides, keyed by exact `provider/model` or a bare model id — see [Model metadata](#model-metadata). Omitted or empty means no overrides; every model's metadata still resolves through discovery and the built-in table. |
| `maxConcurrency` | `int` | `0` | When above `0`, every response carries `RateLimit-Policy: "concurrency";q=<n>;qu="concurrent-requests"` (IETF draft `draft-ietf-httpapi-ratelimit-headers`, an Internet-Draft, not a final standard), so clients that read it can keep at most `n` requests in flight. Set it to what your upstreams serve at once. The gateway only advertises the value; it does not queue or reject on it. It always wins over a learned value. `0` sends no header. Negative values are rejected at startup. |
| `concurrencyAutodetect` | `bool` | `false` | When `true`, the gateway learns per provider how many requests the upstream serves at once. A 429, 503, 504 or upstream timeout sets the learned value to half the in-flight requests (minimum 1) and never raises it. Every 4 consecutive successes add 1. At 64 the value counts as unknown again. Responses served via that provider advertise the smaller of `maxConcurrency` and the learned value in `RateLimit-Policy`; with neither known, no header is sent. Learned values live in memory and reset on restart. |
| `rateLimitHeaders` | `bool` | `false` | When `true`, responses carry the per-minute rate-limit headers for users with a minute limit. See [Rate-limit headers and pacing](#rate-limit-headers-and-pacing). |
| `limitExemptKinds` | `[]string` | `[]` | Request kinds that skip every limit but still count in usage. See [Exempt kinds](#exempt-kinds). A blank entry fails construction. |
| `passthroughUnknown` | `bool` | `false` | `false`: a request matching none of the plugin's routes gets a 404 JSON envelope. `true`: it falls through to the router's own backing service. **Does not cover the three media routes** — see the upgrade note below. |
| `maxRequestBytes` | `int` | `0` (4 MiB) | Raises the unified chat/embeddings request-body cap. `0` or negative keeps 4 MiB; a positive value is clamped to 64 MiB. Pair with `maxInFlightBodyRequests` and the pod memory limit: an adversarial body decodes to ~12x live heap. |
| `requestLog` | `object` | enabled, no headers | `enabled`, `headers` and `router` — see [Request log](#request-log). |
| `requestIdHeader` | `string` | `X-Request-Id` | Header of the request ID, or `off` — see [Request ID](#request-id). |
| `maxTotalDuration` | `string` (Go duration) | empty | Limit for one request before its first response byte — see [Total request duration](#total-request-duration). |
| `bodyReadTimeout` | `string` (Go duration) | `5m` | Limit for a slow request body — see [Body-admission limit](#body-admission-limit). `0` turns it off. |
| `maxBodySlotsPerUser` | `int` | `0` (half from 8 slots up, else no cap) | Body-admission slots of one user — see [Body-admission limit](#body-admission-limit). |
| `maxInFlightBodyRequests` | `int` | `0` (self-tuned) | Caps how many unified/media requests may concurrently be inside their own request-body read+decode step — see [Body-admission limit](#body-admission-limit). `0` self-tunes from the host's own `GOMAXPROCS`; a positive value pins an exact cap instead, clamped to a maximum of 10,000. |

> **Upgrading from v0.1**: `POST /v1/images/generations`, `POST
> /v1/audio/speech`, and `POST /v1/audio/transcriptions` are now handled by
> the gateway itself, unconditionally — see [Image and audio
> endpoints](#image-and-audio-endpoints). They no longer fall through to
> `next` even when `passthroughUnknown: true`. A v0.1 deployment that
> served its own backend on any of these three exact paths, relying on
> passthrough to reach it, must move that backend to a different path
> before upgrading to v0.2 — the gateway now intercepts these paths first,
> every time.

Provider, `mcpServers`, and `agents` map **keys** (names) must match
`^[a-zA-Z0-9._-]+$` and must not be `v1`, `mcp`, `a2a`, or `admin` — those
names are reserved because they would shadow the gateway's own fixed
routes (`/v1/...`, `/mcp/{name}/...`, `/a2a/{name}/...`, `/admin/...`); a
name that collides is a construction error, not a silently-unreachable
provider. A `nil` map
*value* under any of `providers`, `groups`, `mcpServers`, or `agents` is
also a construction error, never a panic (`providers.go`, `mcp_a2a.go`,
`auth.go`).

### `ProviderConfig`

| Field | Type | Default | Semantics |
|---|---|---|---|
| `type` | `string` | — | Required: `openai`, `anthropic`, or `gemini`. `openai` also serves any OpenAI-wire-compatible provider (Grok, DeepSeek, a local vLLM/Ollama gateway, ...) via `baseUrl`. |
| `baseUrl` | `string` | Per type: `https://api.openai.com`, `https://api.anthropic.com`, `https://generativelanguage.googleapis.com` | Trailing slash trimmed. |
| `apiKey` | `string` | — | Secret form: literal, `env:VAR`, or `file:/path` — see [Secret forms](#secret-forms). An `openai`-type provider resolving to an empty key is a valid **keyless** upstream (no `Authorization` header sent) — useful for a local model server with no auth. `anthropic` and `gemini` reject an empty resolved key at construction. |
| `discoveryInterval` | `string` (Go duration) | `1h` | Minimum time between discovery refreshes for this provider. Only meaningful when `discovery: true`. Refresh is checked on incoming requests, not by a background timer, so this is a floor rather than a schedule — see [Model routing](#model-routing). Invalid duration string is a construction error. |
| `models` | `[]string` | `[]` | Explicit model ids this provider serves. Combined with any discovered ids. |
| `discovery` | `bool` | `false` | Pull the provider's own model-listing endpoint at startup, then no more often than `discoveryInterval` when requests arrive. A discovery failure is logged and non-fatal; construction still succeeds on `models` alone. |
| `metadataPath` | `string` | `""` (no metadata capture) | Only read by `openai`-type providers. A second endpoint, fetched alongside `discovery`, that reports per-model context length — for example `/api/v0/models` on an LM Studio server. Must start with `/` when set (checked at construction). See [Model metadata](#model-metadata). |
| `embeddingsDialect` | `string` | `""` (OpenAI `POST /v1/embeddings`) | Only for `openai`-type providers. `workers-ai` sends embeddings to the native Cloudflare Workers AI endpoint, `POST {baseUrl}/run/{model}`, and returns the `result` object of its envelope. Use it for a Workers AI model that the OpenAI-compatible endpoint refuses, with `baseUrl` `https://api.cloudflare.com/client/v4/accounts/<account id>/ai`. Chat requests still use `/v1/chat/completions`. Any other value is a construction error. |
| `rerankDialect` | `string` | `""` (OpenAI `POST /v1/rerank`) | Only for `openai`-type providers. `workers-ai` sends rerank to the native Cloudflare Workers AI endpoint, `POST {baseUrl}/run/{model}`, translating `query`/`documents` to its `query`/`contexts`/`top_k` body and its scored envelope back to OpenAI's `results` list. Use it for a Workers AI reranker such as `@cf/baai/bge-reranker-base`, with the same `baseUrl` form as `embeddingsDialect`. Any other value is a construction error. |
| `modelBaseUrls` | `map[string]string` | `{}` | Only for `openai`-type providers. Maps a bare model id (the id sent upstream) to the base URL that serves it, instead of `baseUrl`. Its keys are declared models of the provider, like `models`, and are never added or removed by `discovery`, though `discovery` and `metadataPath` also query each distinct URL. Each URL must be absolute `http(s)` with no userinfo, query or fragment (checked at construction). See [Several upstreams per provider](#several-upstreams-per-provider). |
| `pathBaseUrls` | `map[string]string` | `{}` | Only for `openai`-type providers. Maps a native passthrough path prefix (such as `/v1/decide`) to a base URL, for requests whose body names no `modelBaseUrls` model. Longest prefix wins, matched on whole path segments. Same URL rules as `modelBaseUrls`. |
| `passthrough` | `*bool` | `nil` (enabled) | `nil` or `true`: this provider's native passthrough route (`/{name}/...`) stays reachable, unchanged from before this field existed. `false`: the route is disabled — `ServeHTTP` treats it exactly like an unconfigured provider name, falling through to the ordinary unknown-route 404 without even reaching authentication. Does not affect the MCP/A2A target proxy, which has its own routing prefix. |
| `requestTimeout` | `string` (Go duration) | Inherits the top-level `requestTimeout` (`5m` if that is also unset) | Overrides the global request timeout for this provider alone, including its native passthrough route — see [Request timeout](#request-timeout). An explicit override always wins over the global default. Empty inherits; a value that fails to parse, or parses to zero or a negative duration, is a construction error. |
| `promptCache` | `*PromptCacheConfig` | `nil` (off) | Opt-in prompt-caching body changes. `inject: true` (`anthropic` type only) adds `cache_control` breakpoints. `key: true` (`openai` type only) adds a hashed `prompt_cache_key`. A wrong provider type is a construction error that names the provider. See [Prompt caching](#prompt-caching). |
| `thinking` | `*ThinkingConfig` | `nil` (off) | Opt-in thinking adjustment, `openai` type only. `offBelowMaxTokens: N` turns thinking off (`chat_template_kwargs: {"enable_thinking": false}`) for a request whose `max_tokens` or `max_completion_tokens` is under `N` and that does not set thinking itself. See [Thinking on small replies](#thinking-on-small-replies). |

### `GroupConfig`

A user can belong to more than one group (`UserConfig.group`/`groups`)
and can additionally carry a personal `providers`/`models` grant of their
own — see [`UserConfig`](#userconfig) for the full contract. In short:
a request is authorized when it matches some **single** member group's
own `providers` **and** `models` (or the personal grant's own), never a
provider from one group combined with a model only a *different* group
or the personal grant allows — providers/models from separate grants
never merge. Each member group's own `limits` apply as its own,
independent limit scope; `mcpServers`/`agents` are unioned across member
groups (any one member's empty list makes the union allow-all too); the
effective `cache` setting is `false` if any member sets it `false`, else
`true` if any sets it `true`, else inherits; `cacheTTL` is the smallest
positive `cacheTTL` configured among member groups. A user belonging to
exactly one group with no personal grant is completely unaffected by any
of this — it behaves exactly as before multi-group support existed.

`passthroughPaths` is the one exception to the union rule above: it is
**coupled to the provider AND the model**, not unioned across member
groups. A native passthrough request to provider `P`, path `X`, and body
model `M` is authorized when some **single** grant — a member group's
own, or the personal grant, which has none of its own `passthroughPaths`
and so borrows the user's *primary* group's (`group`, or `groups[0]` when
`group` is empty) — allows `P` **and** `X` **and** (its own `models` list
is empty, or `M` matches it). Unioning `passthroughPaths` the same way as
the other lists, or checking the model against a *different* matching
grant than the one that authorized the path, would both let joining
another group (or adding a personal grant) authorize a combination no
single grant ever granted — e.g. group `a` (`providers: [beta], models:
[m1]`, no path restriction) joined with group `b` (`providers: [beta],
passthroughPaths: [v1/chat/completions]`, no model restriction) must
still deny `/beta/v1/files` with body `{"model":"m2"}`, even though `a`
alone allows the path and `b` alone allows the model.

| Field | Type | Default | Semantics |
|---|---|---|---|
| `limits` | `*LimitsConfig` | `nil` (unlimited) | One aggregate budget shared by every member of the group — see [Group, member and user limits](#group-member-and-user-limits). |
| `memberLimits` | `*LimitsConfig` | `nil` (unlimited) | Per-member limits: each member user gets their own counter with these values — see [Group, member and user limits](#group-member-and-user-limits). |
| `providers` | `[]string` | `[]` (all) | Glob-matched (`path.Match`) against a provider's configured name. |
| `models` | `[]string` | `[]` (all) | Glob-matched, exactly as given — no automatic `provider/` prefix stripping. Both the bare and provider-prefixed forms of a model id are checked, so a pattern like `gpt-*` matches a client request for either `gpt-5-mini` or `openai/gpt-5-mini`. |
| `cache` | `*bool` | `nil` (inherit) | Overrides the top-level `cache.enabled` setting for this group's requests — see [Caching](#caching). `nil` inherits the global setting; `false` opts the group out even when caching is globally on; `true` opts the group in, but only when the top-level `cache` block is actually configured (a construction error otherwise — there is nothing to inherit `ttl`/`maxBodyBytes` from). |
| `cacheTTL` | `string` | `""` (inherit) | Sets the TTL written when this group's own request populates a cache entry — see [Caching](#caching). It does not scope entries to a group: cache entries are shared across every group that can reach the model (see the Caching section's "User identity is not part of the key" note, which applies to group identity too), so this controls a write's TTL only, not which group can read the entry. Empty inherits the global TTL. A set value must be a valid, positive Go duration (`"30s"`, `"5m"`), and requires the top-level `cache` block to be configured — a construction error otherwise, the same "nothing to inherit from" reasoning as `cache: true` above. |
| `mcpServers` | `[]string` | `[]` (all) | Glob-matched against a configured MCP server name. |
| `mcpTools` | `map[string][]string` | `{}` (all tools) | Maps an `mcpServers` name to tool name globs. See [MCP tool lists](#mcp-tool-lists). |
| `agents` | `[]string` | `[]` (all) | Glob-matched against a configured agent name. |
| `passthroughPaths` | `[]string` | `[]` (all) | Restricts which REST path this group's **native passthrough** requests may address — glob-matched (`path.Match`) against the path segment after the provider name (e.g. `v1/files` for a request to `/openai/v1/files`). Empty is allow-all, matching every other field on this table — **not** `["*"]`: `path.Match`'s `*` does not cross `/`, so a literal `["*"]` pattern denies every multi-segment `rest` (almost all real passthrough traffic). Leave this unset to actually allow everything. See [Unified vs. passthrough](#unified-vs-passthrough) for the related model-authorization rule. |

### `LimitsConfig`

All seven count and cost fields default to `0` (unlimited). `pacing` defaults to unset (off). A negative count, or a cost
that is negative, `NaN`, or `±Inf`, is a construction error.

| Field | Type | Window |
|---|---|---|
| `requestsPerMinute` | `int64` | Fixed 1-minute window, UTC. |
| `requestsPerDay` | `int64` | Fixed calendar-day window, UTC midnight to midnight. |
| `tokensPerMinute` | `int64` | Fixed 1-minute window, UTC. Counts uncached input plus output tokens. |
| `tokensPerDay` | `int64` | Fixed calendar-day window, UTC. |
| `tokensPerMonth` | `int64` | Fixed calendar-month window, UTC. |
| `costPerDayUSD` | `float64` | Fixed calendar-day window, UTC. |
| `costPerMonthUSD` | `float64` | Fixed calendar-month window, UTC. |
| `pacing` | `*PacingConfig` | Soft slowdown before the per-minute limits. See [Rate-limit headers and pacing](#rate-limit-headers-and-pacing). |

Every window enforces correctly on the in-process fallback too, not only Redis —
see [Limits and accounting](#limits-and-accounting)'s "Fallback" bullet for the
retention floor that keeps `tokensPerMonth`/`costPerMonthUSD` a true calendar-month
budget rather than a rolling one when Redis is absent or down.

A user's own `limits`, when set, are checked **in addition to** their
group's limits, not instead of them — a request is refused the moment it
breaches whichever of the two is tighter. A user with no `limits` of their
own is governed purely by their group's — see
[UserConfig](#userconfig).

**Token limits block the next request.** Tokens are known only after the
upstream answers, so `tokensPerMinute`, `tokensPerDay` and `tokensPerMonth`
all work the same way. The gateway admits a request while the window's
`tokin + tokout` total is below the limit, then adds that request's tokens
after the response. The request that crosses the limit still succeeds. The
next request in the same window gets `429` with `Retry-After` set to the
seconds until the window ends. The minute window is a fixed UTC minute, not
a sliding one. The gateway writes the per-minute token counters only for
scopes that set `tokensPerMinute`, so a config without it stores no extra
keys.

**What the minute window counts.** `tokensPerMinute` counts uncached input
tokens plus output tokens. Anthropic `cache_read_input_tokens` and OpenAI
`prompt_tokens_details.cached_tokens` do not count, so a client that
re-sends a long, cached prompt is not locked out by cache hits. Anthropic
`cache_creation_input_tokens` count. `tokensPerDay` and `tokensPerMonth`
keep counting the full prompt, cached tokens included. Gemini cached tokens
are not separated and count in full.

**Pre-charge.** Usage is known only after the call, so a burst of large
requests could all pass the check before any usage lands. When a scope sets
`tokensPerMinute`, admission adds an estimate of the request's prompt tokens
(body bytes divided by four, taken from `Content-Length` on routes that
admit before reading the body, capped at 1,048,576) to the minute window in
the same store round trip. The check compares against the value before that
addition. When the call finishes, the estimate is replaced by the reported
uncached usage. A refused, cancelled or failed request gives its estimate
back. A request with no known length (chunked) reserves nothing. Scopes
without `tokensPerMinute` make no extra store calls. While a request is in
flight, `remaining` in the token headers already includes its estimate.

#### Group, member and user limits

Three places set limits. All use the same `LimitsConfig` fields, and `0`
means unlimited.

| Setting | Counter | Meaning |
|---|---|---|
| group `limits` | one per group (`kind: group`) | Aggregate: all members share one budget. |
| group `memberLimits` | one per member user (`kind: user`) | Each member has their own budget with these values. |
| user `limits` | one per user (`kind: user`) | The user's own budget. |

`memberLimits` does not add a counter family. At load time the gateway
merges it into each member's effective `limits`, so counting, the admin
usage API, `429` bodies, events and `Retry-After` behave as for a user
limit. Merge rules, per field:

1. A non-zero value in the user's own `limits` wins.
2. Otherwise the strictest (smallest) non-zero `memberLimits` value across
   all the user's groups applies. A group that leaves the field at `0`
   does not count.
3. A user with no value from either source is unlimited for that field.

The group's aggregate `limits` still apply on top of the per-user result.
A users-file reload rebuilds each file user's effective limits against the
configured groups.

Example: no single user in `friends` may exceed 2 requests per minute or
20000 tokens per minute, and the whole group stays under 1000 requests per
day. `carol` gets a higher request limit of her own.

```yaml
groups:
  friends:
    limits:
      requestsPerDay: 1000
    memberLimits:
      requestsPerMinute: 2
      tokensPerMinute: 20000
users:
  inline:
    - {name: carol, group: friends, apiKey: "env:LLMGW_KEY_CAROL", limits: {requestsPerMinute: 10}}
```

`GET /admin/api/usage` shows each user's effective `limits` plus
`limitSources`, which maps each set field to `user` or
`memberLimits:<group>`. Each group row also carries its `memberLimits`.

#### Rate-limit headers and pacing

When the global `rateLimitHeaders` option is `true` (default `false`, so an
upgrade changes no response), the gateway reports a user's effective
per-minute limits (the user's own `limits` merged with `memberLimits`) on
every metered response, success and `429` alike. It sets only the windows
that are configured:
`requestsPerMinute` and `tokensPerMinute`. It reads the values from the
counters the admission check already fetched, so it adds no store call.
Headers are set before the body or SSE stream starts. A user with no
minute limit gets no rate-limit headers.

| Dialect | Headers |
|---|---|
| OpenAI | `x-ratelimit-limit-requests`, `x-ratelimit-remaining-requests`, `x-ratelimit-reset-requests` (for example `12s`), and the same three with `-tokens` |
| Anthropic | `anthropic-ratelimit-requests-limit`, `-remaining`, `-reset` (RFC 3339), and `anthropic-ratelimit-tokens-limit`, `-remaining`, `-reset` |
| IETF draft | `RateLimit: "requests";r=<remaining>;t=<seconds>` and `RateLimit-Policy: "requests";q=<limit>;w=60`, with a `tokens` member when set |

The token headers describe `tokensPerMinute`, which counts uncached input
plus output tokens (see above). The Anthropic `tokens` headers carry that
combined count, as Anthropic's own `anthropic-ratelimit-tokens-*` do. On a
`429`, `remaining` is `0` for the refused window, and the counts leave out
the refused request. A `429` from a day or month limit, or from another
scope's limit that the headers do not describe, reports `0` for every
reported window and moves the reset to when the refused window ends, which
matches `Retry-After`. On a native passthrough route the gateway's headers
replace any rate-limit headers the upstream sends; with none to send, the
upstream's pass through unchanged. The gateway
merges its `RateLimit-Policy` members with the `concurrency` member from
`maxConcurrency` / `concurrencyAutodetect`; neither replaces the other.

**Pacing** slows a user down before the hard limit. Set `pacing` inside
`memberLimits` or a user's `limits` (a user's own `pacing` wins). Pacing
requires `requestsPerMinute` above 0 in the same block, and a group's
aggregate `limits` rejects it, because nothing reads it there. With several
member groups, the earliest `startPct` and the longest `maxDelay` across them
apply:

```yaml
memberLimits:
  requestsPerMinute: 60
  tokensPerMinute: 20000
  pacing: {startPct: 80, maxDelay: "10s"}
```

When the higher of the minute request fraction and the minute token
fraction passes `startPct`, the gateway waits before forwarding. The
delay grows linearly from 0 at `startPct` to `maxDelay` at 100%, and
never exceeds `maxDelay`. `startPct` is 1 to 99 and `maxDelay` is a Go
duration above 0 and at most `20s`, so a paced request stays inside a CDN
time-to-first-byte budget. Anything else fails construction. A paced response carries
`X-Llmgw-Paced-Ms`, and the gateway records one `paced` event per user
per minute in the admin event feed. Pacing is off unless set; with it
unset, behaviour is unchanged. The `429` at 100% is unchanged.

On the unified and passthrough routes the wait runs right after admission,
before the gateway reads the body, so it holds no body-admission slot and no
provider concurrency slot. `/v1/messages` must decode the body first, to
reject streaming without charging the limit, so its wait comes after the
read. That is why pacing needs `requestsPerMinute`: it bounds how many
requests can wait. Each user also has at most four requests waiting at once;
a further paced request proceeds without delay. A client that disconnects during the wait ends the request with no
response written; the request still counted against its minute window.

Most clients honour `Retry-After` on a `429` and ignore the remaining-quota
headers. Pacing is therefore the reliable way to slow a client down before
it hits the limit; the headers help clients that do read them.

#### Exempt kinds

`limitExemptKinds` (global, default empty) lists request kinds that no limit
applies to, for example `["embedding", "reranking"]`. An exempt request skips
the request, token and cost limits on the user, `memberLimits`, group
aggregate and total scopes, is never paced, is never refused with `429` or
`402` (the unpriced-model cost-budget refusal), makes no `tokensPerMinute`
pre-charge, and carries no rate-limit headers. Empty keeps every request
limited.

The gateway classifies the kind before admission:

1. `POST /v1/embeddings` is `embedding`, and `POST /v1/rerank` is
   `reranking`.
2. A native passthrough path takes the kind the provider's `kinds` map gives
   that path (the exact key, else the longest key that is a path prefix).
3. Otherwise a passthrough path ending in `/rerank` or `/reranking` is
   `reranking`, and one ending in `/embeddings` is `embedding`.
4. Otherwise, when the provider's `kinds` map names an exempt kind for some
   model id, the gateway uses `kinds[model]`. The model is the one the path
   names (see [Native passthrough model
   authorization](#native-passthrough-model-authorization)). When the path
   names none, the gateway reads it from the body, in a bounded peek that
   restores the body. A body model never exempts a known generation path: a
   last segment of `completions` (which includes `chat/completions`),
   `responses` or `messages`, or a `:generateContent` or
   `:streamGenerateContent` verb.

With `limitExemptKinds` empty, steps 2 to 4 do not run and the body is not
peeked. The `/v1/chat/completions` and `/v1/messages` routes do not look up a
model kind.

Exempt requests increment no limit counter on the user, `memberLimits`,
group or total scopes: not the request, token or cost windows, and not the
minute token pre-charge. Embedding traffic therefore never uses up the
`requestsPerMinute`, `requestsPerDay` or token budgets that refuse the user's
other requests. They still count in the per-model usage, so `GET
/admin/api/usage/models` shows the traffic, and in a per-user monthly
exempt counter, shown as `exemptRequestsPerMonth` on the user's row in
`GET /admin/api/usage` and as "Exempt requests/month" on the user page. The
user and group totals in the admin usage view leave exempt traffic out.
The gateway decides the kind before admission, so no admission count is ever
taken back.

### `UsersConfig`

| Field | Type | Default | Semantics |
|---|---|---|---|
| `file` | `string` | — | Path to a JSON users file, merged over `inline` and hot-reloaded — see [Users file](#users-file-format). |
| `anonymousGroup` | `string` | — | Opt-in anonymous access — see [Anonymous access](#anonymous-access). Must name a configured group. |
| `anonymousAcceptAnyKey` | `bool` | `false` | Also serve a key that matches no user as `anonymous`. Needs `anonymousGroup`. |
| `inline` | `[]UserConfig` | `[]` | Resolved once at plugin construction. |

#### Anonymous access

By default every route except `GET /admin` needs a configured user's key.
Set `users.anonymousGroup` to serve requests that carry **no** credential
as the reserved user `anonymous` in that group:

```yaml
groups:
  public:
    providers: ["openai"]
    models: ["gpt-5-mini"]
    mcpServers: ["-none-"]
    agents: ["-none-"]
    passthroughPaths: ["-none-"]
    limits: { requestsPerDay: 5000 }
    memberLimits: { requestsPerMinute: 30 }
users:
  anonymousGroup: public
```

- A request with no `Authorization` and no `x-api-key` header runs as
  `anonymous`. Every keyless caller shares that one principal: the group's
  grant applies, and the group's `memberLimits` are its per-user limits.
- A request that sends either header, even an empty or non-Bearer one, must
  carry a valid key. A wrong key still gets 401.
- Keyed users work as before.
- The admin API (`/admin/api/*`) and the metrics key fallback (outside `metrics.allowedCIDRs`) always need an admin key.
- The name `anonymous` is reserved while this is set. An inline or file user
  with that name is a config error.

Some clients cannot omit the key: the OpenAI SDKs refuse to start without
one, so callers set a placeholder. Set `users.anonymousAcceptAnyKey: true`
to serve those requests as `anonymous` too:

- A key that matches a configured user still runs as that user.
- Any other key, or a malformed `Authorization` header, runs as
  `anonymous` and does not count toward the auth-failure throttle.
- A user who mistypes a key gets the anonymous group's grant instead of a
  401.
- The admin API and the metrics key fallback still need a valid admin key.

A web page can send requests to a gateway that needs no key. The gateway
refuses (403) a request that runs as `anonymous` and has an `Origin` header,
on every route: `/v1/...`, native passthrough, `/mcp`, `/mcp/{name}/...` and
`/a2a/{name}/...`. The value of `Origin` does not matter, and there is no list
of permitted origins. `/v1/messages` and `/v1/messages/count_tokens` answer in
the Anthropic error shape.

One request is excepted: a CORS preflight (`OPTIONS` with
`Access-Control-Request-Method`) on a native passthrough path, because it
carries no key. A preflight on an MCP or A2A route gets 403.

A request with no `Origin` header, or with the key of a configured user, does
not change. A browser application must send a user key.

Anyone who can reach the gateway can spend the providers this group allows.
An empty `mcpServers`, `agents` or `passthroughPaths` list on this group
allows every MCP server, A2A agent and native passthrough path. The example
sets each to a pattern that matches no name (`-none-`) to deny them.
Set group `limits` and `memberLimits`, and restrict who can reach the route
at the proxy.

#### OIDC users (Open WebUI)

You can let people who sign in to a separate app through OIDC use the
gateway without a key per person. Open WebUI is the main case. The gateway
verifies the person's access token and serves the request as a virtual
user. A virtual user exists for accounting and limits only. It shows in the
admin dashboard with an `OIDC` badge.

```yaml
groups:
  staff:
    providers: ["openai"]
    memberLimits: { requestsPerDay: 500 }
  power:
    memberLimits: { requestsPerDay: 5000 }
oidc:
  issuer: https://idp.example.com/realms/main
  audiences: ["openwebui"]
  groupClaim: groups
  groupMap:
    llm-users: staff
    llm-power: power
users:
  inline:
    - name: alice
      oidcIdentity: alice@example.com
      limits: { requestsPerDay: 2000 }
```

How the gateway reads a request:

1. A key that matches a configured user always wins. The gateway does not
   contact the IdP.
2. If `oidc` is set and the request has `Authorization: Bearer <token>`, the
   gateway verifies the token. A token in `x-api-key` is never treated as an
   OIDC token.
3. A valid token whose group claim maps to at least one gateway group runs
   as that person's virtual user.
4. A valid token with no mapped group gets **403** `permission_error`
   ("token has no group mapped for this gateway"). This also applies when
   `users.anonymousAcceptAnyKey` is set. A 403 does not count toward the
   auth-failure throttle.
5. An invalid token gets **401**, as a wrong key does, and counts toward
   the throttle. With `users.anonymousAcceptAnyKey`, it runs as
   `anonymous` instead. This also applies to a valid token while the IdP
   cannot be reached: the person then runs with `anonymous` limits.

On `/v1/messages`, the 401 and 403 bodies use the Anthropic error shape.
The admin API and the metrics key fallback accept only keys.

How the gateway verifies a token:

- **JWT.** The gateway fetches `{issuer}/.well-known/openid-configuration`
  on the first token, then the JWKS. The `issuer` in that document must
  equal `oidc.issuer` exactly. The gateway refreshes the keys every
  `jwksRefresh`. An unknown `kid` causes at most one refetch per minute.
  If a refresh fails, the old keys stay in use. The gateway skips a
  malformed key and an RSA key under 2048 bits, and uses the other keys.
- The gateway accepts RS256, RS384, RS512, PS256, ES256 and ES384 only. It
  checks `iss`, `exp` and `nbf` with 60 seconds of clock skew. The `aud`
  claim must name one of `audiences`.
- The `azp` claim counts only when you set `acceptAzp: true`. `azp` names
  the client that asked for the token, not the service it is for. With
  `acceptAzp`, a token that Open WebUI obtained for another service also
  passes, and that service can replay it to the gateway. Prefer an
  audience mapper in the IdP that puts the gateway audience in `aud`. In
  Keycloak, add an "Audience" mapper to the Open WebUI client.
- The gateway refuses a token whose payload `typ` is `ID` or whose header
  `typ` is `id+jwt` (any letter case), because that is an ID token. An
  IdP that marks ID tokens in another way still lets an ID token pass if
  its `aud` names one of `audiences`.
- A bearer token over 16384 bytes gets 401 before any parse or IdP call.
- **Opaque token.** Only with `userinfo: true`, the gateway sends the token
  to the IdP's `userinfo_endpoint` and reads the claims from a 200 reply.
  At most 16 userinfo calls run at once. A request over that limit waits up
  to 2 seconds for a free slot, then gets 401, and the result is not
  cached. Concurrent requests with the same token share one userinfo call.
  This path runs before any authentication, so put a rate limit in front
  of the gateway (for example Traefik `rateLimit` or `inFlightReq`): a
  flood of unique bearers can still fill the 16 slots.
- In userinfo mode, a bearer that matches no static key goes to the IdP.
  A mistyped static key therefore reaches the IdP userinfo endpoint.
- `jwks_uri` and `userinfo_endpoint` from discovery must be `https`, or
  `http` on a loopback host. The gateway refuses any other endpoint, and
  it does not follow redirects from the IdP.
- The identity claim must be a non-empty string of at most 256 bytes. The
  gateway trims it. For the `email` claim only, it changes ASCII `A`-`Z`
  to lower case. It does not fold other characters, so a look-alike such
  as U+212A (Kelvin sign) stays a different identity. When the
  identity claim is `email`, `email_verified` must be true unless you set
  `requireEmailVerified: false`.
- **Use an identity claim that the IdP controls and the user cannot
  change**, such as `sub` or a verified `email`. Some IdPs let users edit
  `preferred_username`. A user who renames to another person's name gets
  that person's override and usage.

The virtual user's name is `oidc:<identity>`, for example
`oidc:alice@example.com`. Its limits are the `memberLimits` of its mapped
groups, merged as for a keyed user in several groups. Usage counters use
that name, like any other user. While `oidc` is set, an inline or file user
whose name starts with `oidc:` is a config error.

To change one person's limits or accounting name, add an entry with
`oidcIdentity` to `users.inline` or to the users file. The entry's `name`
replaces `oidc:<identity>`. Its `limits` override the group `memberLimits`
per field. The token's group claim still decides membership. Two entries
with the same `oidcIdentity` are a config error. A users-file entry
replaces an inline entry with the same identity, and a reload applies the
change on the next request.

Caching and its limits:

- The gateway keeps a verified token until its `exp` or for `cacheTTL`,
  whichever comes first. A token that the IdP revokes stays valid at the
  gateway until then.
- A rejected token is kept for 30 seconds, so a bad token cannot cause one
  IdP call per request. Rejected tokens use a separate cache, so they
  cannot push out verified ones. An IdP outage, a userinfo error other than
  401 or 403, and an unknown `kid` are not cached.
- The gateway keeps at most `maxUsers` virtual users in memory and drops
  the least recently used. Usage counters are not affected.
- The `scope_id` label on `/metrics` holds `oidc:<identity>`, for example
  an email address. Any scraper in `metrics.allowedCIDRs` can read it.
- The userinfo path cannot check the audience. Any live access token from
  the same issuer passes, and `groupMap` is the only gate. Keep
  `userinfo: false` unless your IdP issues opaque tokens.

With `redis` configured, each replica records the virtual users it admits
in the Redis hash `llmgw:oidc:users`, at most once per minute per user.
Every replica then lists the same users in the admin dashboard, and the
list survives a restart. The list hides a user not seen for 32 days, or
whose mapped groups no longer exist. Without Redis, each replica lists only
the users it has seen since it started.

When a token is refused, the auth failure log line names the reason, for
example `auth failed: POST "/v1/chat/completions" from 10.0.0.5:4312 (oidc:
aud)`. For `no_group`, the line also names the identity. When the IdP
cannot be reached, a separate error line gives the cause, for example an
issuer mismatch. The gateway writes that line at most once per 30 seconds. The reasons are `expired`, `not_yet_valid`, `bad_sig`, `bad_alg`,
`issuer`, `aud`, `unknown_kid`, `malformed`, `no_identity`, `no_group`,
`email_unverified`, `id_token`, `userinfo_rejected`, `opaque_disabled`
and `idp_unavailable`. The gateway never logs the token.

To connect Open WebUI:

1. Use Open WebUI 0.9.0 or later, with OIDC sign-in configured.
2. Make sure that the IdP issues refresh tokens to Open WebUI, for example
   with the `offline_access` scope. Open WebUI uses them to keep the access
   token current.
3. Add the gateway as an OpenAI-compatible connection with the base URL
   `https://<gateway>/v1`. Set the connection's auth type to
   `system_oauth`. Open WebUI then sends each person's access token as
   `Authorization: Bearer`, also on `GET /v1/models`.
4. Add the Open WebUI client ID to `oidc.audiences`, or the audience your
   IdP puts in access tokens for it.

### `UserConfig`

| Field | Type | Default | Semantics |
|---|---|---|---|
| `name` | `string` | — | Required. |
| `group` | `string` | — | The user's primary group. May be left empty when `groups` below names at least one group instead — see `groups` for the "at least one" rule. Any non-empty value here or in `groups` must reference a configured group, or construction fails. |
| `groups` | `[]string` | `[]` | Further member groups, alongside `group` — see [`GroupConfig`](#groupconfig) for the full multi-group authorization/limits/cache contract. Effective membership is `group` first (when non-empty), then `groups`, de-duplicated, order preserved. At least one group, from either field, is required — a user naming none at all fails construction. |
| `apiKey` | `string` | — | Secret form (see [Secret forms](#secret-forms)). Unique across every key of every user, inline and file-sourced. Required when `apiKeys` is empty. |
| `apiKeys` | `[]object` | `[]` | Further keys, each with `key` and optional `expiresAt` — see [Key rotation](#key-rotation). Not allowed with `oidcIdentity`. |
| `oidcIdentity` | `string` | — | Makes this entry a per-person override for an OIDC virtual user, not a keyed user — see [OIDC users (Open WebUI)](#oidc-users-open-webui). Needs `oidc`. The entry must not set `apiKey`, `group`, `groups`, `providers`, `models` or `admin`. |
| `providers` | `[]string` | `[]` | This user's own personal grant — access beyond whatever their group(s) already allow, glob-matched exactly like a group's own `providers`. Set alone (with `models` left empty), it grants **every** model on those providers — the same empty-`models`-means-all-models contract a group's own `models` carries. The personal grant exists at all only when `providers` is non-empty — leaving it empty/omitted never means "allow everything" on its own, regardless of `models`. |
| `models` | `[]string` | `[]` | The personal grant's own model glob, narrowing `providers` above — same semantics as a group's own `models`. Requires `providers` to be non-empty too: a `models`-only personal grant (no `providers`) would reach every configured provider, not just the ones already covered — a construction error naming the user. |
| `limits` | `*LimitsConfig` | `nil` (governed by group's limits alone) | Overrides the groups' `memberLimits` per non-zero field (see [Group, member and user limits](#group-member-and-user-limits)). When set, enforced alongside — not instead of — every member group's own limits (one independent scope per member group); the request is refused by whichever scope is breached first. The personal grant above carries no limits of its own. |
| `admin` | `bool` | `false` | Grants access to the read-only admin dashboard — see [Admin](#admin). Works the same for an inline or a file-sourced user. An admin user is otherwise ordinary: their own keys, group(s), and limits still apply, including to the admin routes themselves. |

A user belonging to exactly one group (`group` alone, `groups` empty)
with no personal grant (`providers`/`models` both empty) behaves
byte-identically to before multi-group support existed.

### `OIDCConfig`

| Field | Type | Default | Semantics |
|---|---|---|---|
| `issuer` | `string` | — | Required. The IdP issuer URL. Must be `https`, or `http` on a loopback host only. |
| `audiences` | `[]string` | — | Required, at least one. A JWT's `aud` must name one of them. |
| `acceptAzp` | `bool` | `false` | Also accept a JWT whose `azp` names one of `audiences` when `aud` does not. A token the client obtained for another service then passes too. |
| `groupClaim` | `string` | — | Required. The claim that holds the person's groups or roles, as a dotted path, for example `realm_access.roles`. A value that contains `://`, such as the namespaced claim `https://example.com/groups`, is one top-level claim name and is not split on dots. A string or an array of strings. |
| `groupMap` | `map[string]string` | — | Required, at least one entry. Claim value to gateway group. Every target must be a configured group. |
| `identityClaim` | `string` | `email` | The claim that names the person, for example `sub`. Use a claim the user cannot change. The value is case-folded only for `email`. |
| `requireEmailVerified` | `*bool` | `true` when `identityClaim` is `email`, else `false` | Require `email_verified` to be true. |
| `userinfo` | `bool` | `false` | Verify opaque tokens through the IdP's userinfo endpoint. See the audience limit in [OIDC users (Open WebUI)](#oidc-users-open-webui). |
| `cacheTTL` | `string` (Go duration) | `5m` | The longest time a verified token stays cached. The token's `exp` always applies too. |
| `jwksRefresh` | `string` (Go duration) | `1h` | How often the gateway refetches the IdP signing keys. |
| `maxUsers` | `int` | `10000` | The most virtual users held in memory. Negative is a config error. |

### `RedisConfig`

| Field | Type | Default | Semantics |
|---|---|---|---|
| `address` | `string` | — | Required when the `redis` block is present at all. `host:port`, RESP protocol — works against Redis, [Valkey](https://valkey.io), or [Dragonfly](https://www.dragonflydb.io). |
| `password` | `string` | `""` (no `AUTH`) | Secret form. |
| `db` | `int` | `0` | Must be `≥ 0`. Sent via `SELECT` on every new connection. |
| `failOpen` | `*bool` | `true` | `true`: a Redis error switches that operation to the in-process fallback store and logs (rate-limited to once per 30s). `false`: a Redis error returns 503 instead of enforcing against a non-shared fallback. |
| `poolSize` | `int` | `0` (self-tuned) | Maximum pooled RESP connections. `0` self-tunes from the host's `GOMAXPROCS`, clamped to `4`-`8`; an explicit value always overrides the auto-tuned size (house engineering rule), up to a maximum of `256`. Negative, or above that maximum, is a construction error. |
| `slowAfter` | `string` (Go duration) | `500ms` | Bound on the wait for one limit write — see [A slow Redis](#a-slow-redis). `0s` removes the bound. |
| `tls` | `bool` | `false` | Dial Redis over TLS instead of plaintext, verifying the server certificate against `address`'s host. `false` preserves a plaintext connection exactly as before this field existed; enable it unless the path to Redis is already encrypted some other way (service-mesh mTLS, an stunnel/TLS sidecar, a private link). |
| `sharedState` | `*bool` | `false` | Share breaker, in-flight, token-size and failed-auth state across replicas. Needs `address`; `true` without it is a construction error. See [Shared state across replicas](#shared-state-across-replicas). |

#### A slow Redis

A Redis that answers slowly, but answers, adds its delay to each request. The gateway bounds this delay for the limit counters. This bound is on by default. `redis.slowAfter` sets it (a Go duration, default `500ms`). `0s` removes the bound, so a request waits for the answer.

- An answer later than `slowAfter` is slow.
- With `failOpen: true`, a request waits `slowAfter` at most for each limit write. Then it uses the in-process counters. The Redis write continues, so the shared counters keep the count.
- With `failOpen: false`, the bound has no effect. A request waits for the answer, and a slow answer never refuses a request. Only a Redis error counts as a store failure.
- With `failOpen: true`, three slow answers one after another, with no fast answer between them, count as a store failure. Calls that wait on the same stall count as one slow answer.
- After this failure, the gateway uses the in-process counters for 5 seconds.
- After that, one call at a time tests Redis, until one answer is fast.
- A `tokensPerMinute` reservation can be in Redis, in the in-process counters, or in both. The same applies to the request counts of a request. The gateway gives back a reservation, or the counts of a refused request, to each place that holds them. A refund for Redis that cannot go with the request goes after it, on a best-effort basis.
- A single pause longer than about three times 500 ms can cause this failure, because calls that start during the pause count again. The in-process counters then work for 5 seconds.

The bound does not apply to the response cache, the shared state or the admin reads.

### Shared state across replicas

Traefik calls `New()` once per route and runs several pods. Without `redis.sharedState`, each pod and each route instance keeps its own breaker and in-flight state. A dead model then needs 3 failures on every pod before every pod skips it. Each pod also sees only a part of the real in-flight count.

`redis.sharedState: true` shares six states through Redis. It is off by default. It needs `redis.address`. With the switch off, or with no `redis` block, behaviour does not change and the gateway never reads or writes the keys below.

| State | Key prefix | What is shared |
|---|---|---|
| Failover request breaker | `llmgw:brk:req:{provider}:` and `llmgw:brk:req:{provider}/{model}:` | Consecutive failure count, open-until time, number of trips. A replica reads the keys of a model only after a request for it fails on that replica. It drops them when they are idle, and holds 1024 models at most. |
| Discovery breaker | `llmgw:brk:disc:{provider}:` | The same three values. The discovered model sets are not shared. |
| Decision-model breaker | `llmgw:brk:dec:{provider}:` | The same three values, one breaker per decision provider. |
| Busy-provider tracking | `llmgw:inf:{provider}:` | In-flight count (started and finished counters per 5 minute epoch) and the limit learned from a 429 (10 minute expiry). |
| Token-size estimate | `llmgw:cal:{provider}/{model}:` | Day counters of prompt bytes, prompt tokens and samples. |
| Failed-auth count | `llmgw:authfail:{minute}:{source IP}` | Failed API-key checks per source IP per minute (2 minute expiry). |

How it works:

- A breaker counts consecutive failures across all replicas. A success on any replica resets the count and closes an open breaker. A replica whose flush leaves the count at or above the threshold opens the breaker for all replicas, unless its last refresh already shows the breaker open. Two replicas can then open it at nearly the same time. A success also resets the doubling of the open time. Open times and thresholds are the local ones: 3 failures and 30 seconds, doubling to 5 minutes, for the request breaker; the `breaker` block for the discovery breaker, counted on each instance (see below); 3 failures and 30 seconds for the decision breaker.
- A breaker reads as open when its local breaker or the shared breaker is open.
- With `redis.sharedState` on, the discovery `breaker.failureThreshold` still counts consecutive failed refreshes on one route instance. Each instance runs its own discovery loop. When one instance opens its own breaker, the shared breaker opens for every instance of every replica. Failures spread over several instances do not add up, so one failed round across the fleet does not open the shared breaker.
- In-flight load is the larger of the local count and the shared count. The read window is the longest request timeout in 5 minute epochs, plus one epoch. A request stops counting when its start epoch leaves the window. A request timeout is progress-based: a stream that keeps sending data can run longer than the timeout. Such a stream drops out of the shared count when the window passes, so the shared count can be too low for long streams. It is never too high because of them.
- The request path never calls Redis. It reads a local copy. A background loop sends the counts and refreshes the copy every second, so a change on one replica reaches the others in about 1 second. The token-size estimate refreshes every 60 seconds with the router learning loop, and it applies after 50 shared samples.
- A Redis outage never fails or slows a request, and `redis.failOpen` does not apply to this state. After 3 failed refreshes in a row the gateway drops the shared values and uses its own local state. A failed token-size refresh keeps the last ratios.
- The failed-auth count only decides when the gateway logs the "throttle engaged" line for a source IP. It never rejects a request. A replica sends its failures with the next flush and reads the fleet count from the reply, so its view can lag by 1 second. A replica queues at most 4096 source IPs per minute; an IP past that keeps only its local count.
- While you change the switch on a rolling restart, replicas with the switch off write nothing. Counts can then be too low for a short time. Turn the switch on after the code is deployed on every replica.

### `RetryConfig`

| Field | Type | Default | Semantics |
|---|---|---|---|
| `enabled` | `bool` | `false` | `false`: no retry, one upstream attempt per request. `true`: retry per [Retry](#retry) below. |
| `attempts` | `int` | `1` | Retries performed **after** the first try, not the total try count. `1` (default) allows one retry — two tries total. The maximum, `3`, allows three retries — four tries total. A value outside `1`-`3` is a construction error. |
| `backoff` | `string` (Go duration) | `250ms` | Base wait before the first retry; doubles on each further retry, capped at 2s per wait. Invalid duration string is a construction error. |

### `CacheConfig`

| Field | Type | Default | Semantics |
|---|---|---|---|
| `enabled` | `bool` | `false` | `false`: no caching, `/v1/chat/completions` and `/v1/embeddings` behave byte-identically to a gateway built before this field existed. `true`: caching per [Caching](#caching) below — requires `redis` to be configured too, or it silently stays off (one warning logged). |
| `ttl` | `string` (Go duration) | `5m` | How long a cached response stays valid. A malformed duration string is a construction error. Zero or negative is accepted, not refused — construction logs one warning, since the store floors it to a 1-second TTL rather than actually disabling the cache; set `enabled: false` to turn caching off. |
| `maxBodyBytes` | `int` | `1048576` (1MiB) | Largest response body still eligible for caching; a larger one is skipped (never stored, never an error). Maximum accepted value is `8388608` (8MiB) — above that is a construction error. |
| `accountHits` | `bool` | `false` | When `true`, a cache hit adds the usage stored with the cached response to the requesting user's and group's token and cost counters, so budgets also bind repeated identical prompts. `false` counts a hit as a request only. |
| `cacheEmbeddings` | `bool` | `false` | When `true`, `/v1/embeddings` and `/v1/rerank` responses are cached too. `false`: both always go upstream and are never stored, because vector bodies are large and rarely repeat. Chat caching is unaffected. |

### `BreakerConfig`

| Field | Type | Default | Semantics |
|---|---|---|---|
| `failureThreshold` | `int` | `3` | Consecutive failed discovery refreshes that open the breaker — see [Provider health](#provider-health-discovery-circuit-breaker). With `redis.sharedState` on, the first instance that reaches it opens the breaker for the whole fleet — see [Shared state across replicas](#shared-state-across-replicas). `0` uses the default. Must be between `1` and `100`, or construction fails. |
| `openDuration` | `string` (Go duration) | `1m` | Base backoff a newly opened breaker waits before its first half-open probe; doubles on every further failed probe, capped at `maxOpenDuration`. Invalid or non-positive duration string is a construction error. |
| `singleDiscoveryRetry` | `bool` | `false` | `false`: a provider with no discovered model is retried, with a doubling delay, until it lists a model. `true`: a failed startup discovery is retried once, as in earlier releases. |
| `maxOpenDuration` | `string` (Go duration) | `6h` | Ceiling on the backoff `openDuration` doubles into. Must be `>= openDuration` and no more than `24h`, or construction fails. Deliberately longer than the default `discoveryInterval` (1h) — see [Provider health](#provider-health-discovery-circuit-breaker) for why a value at or below `discoveryInterval` suppresses nothing. |

### `TargetHealthConfig`

Configures the opt-in active probe sweep for MCP servers and A2A agents
— see [MCP and A2A](#mcp-and-a2a)'s "Target health" section for the full
contract. **Passive recording from real proxied traffic, and exposure
through `GET /admin/api/targets` and the `llmgateway_target_healthy`
gauge, stay on unconditionally, regardless of this block.** `enabled`
gates only the background probe sweep.

| Field | Type | Default | Semantics |
|---|---|---|---|
| `enabled` | `bool` | `false` | `false`: no MCP server or A2A agent is ever proactively contacted for health purposes. `true`: the active probe sweep runs, at most once per `probeInterval`, triggered by `/metrics`, `GET /admin/api/targets`, `GET /v1/mcp/servers`, or `GET /v1/agents` — never a timer. |
| `probeInterval` | `string` (Go duration) | `60s` | Minimum time between sweeps. Must be between `10s` and `1h`, or construction fails. |
| `failureThreshold` | `int` | `3` | Consecutive failed observations (probe or passive traffic) that mark a target unhealthy. `0` uses the default. Must be between `1` and `100`, or construction fails. |

### `AdminConfig`

| Field | Type | Default | Semantics |
|---|---|---|---|
| `enabled` | `bool` | `false` | `false`: the `/admin*` routes are not registered at all — a request to any of them falls through to the plugin's existing 404/`passthroughUnknown` handling like any other unrecognized path. `true`: the read-only dashboard per [Admin](#admin) below. |
| `stats` | `*AdminStatsConfig` | `nil` | Opts into two counter families that are NOT part of the always-on-with-admin set — see [Statistics: always-on vs opt-in](#statistics-always-on-vs-opt-in). `AdminStatsConfig` has no `enabled` field of its own; the block is either present (with each family opted in individually below) or omitted entirely. Omitted (`nil`, the zero value — not an empty `{}` block): both opt-in families stay off, byte-identical to a deployment predating this feature. |

### `AdminStatsConfig` (`admin.stats`)

| Field | Type | Default | Semantics |
|---|---|---|---|
| `userModel` | `bool` | `false` | Per-(user, model) usage breakdown (the `umodel` counter family). Cardinality grows with users × models actually used, unlike every always-on family — an operator opts in explicitly. Gates `GET /admin/api/usage/totals?kind=usermodel\|modeluser` (`404` when off) and the Spend page's attribution drill-down past group→user. |
| `latency` | `bool` | `false` | Per-bucket upstream latency histograms (the `ld00`..`ld13`/`lt00`..`lt13` counter families), riding the existing per-request write batch. Gates the percentile fields on `GET /admin/api/performance` (present only when on; `attempts`/`failures` are always present regardless). |

### `MetricsConfig`

| Field | Type | Default | Semantics |
|---|---|---|---|
| `enabled` | `bool` | `false` | `false`: the metrics route is not registered at all. `true`: the Prometheus text-exposition endpoint per [Metrics](#metrics) below. |
| `path` | `string` | `/metrics` | Overrides the served path. Must start with `/`, or construction fails. A path at or under a reserved route prefix (the admin dashboard, `/v1`, `/mcp`, `/a2a`) is accepted with a construction warning — see [Metrics](#metrics). |
| `allowedCIDRs` | `[]string` | `[]` (no bypass) | CIDR blocks whose source address may scrape without an admin key — e.g. `10.42.0.0/16` for a cluster's pod network. **Never use a whole RFC1918 range like `10.0.0.0/8`** — see [Metrics](#metrics)'s own warning for why that specific mistake is live-reproducible, not theoretical. |
| `modelLabel` | `bool` | `false` | Adds a `model` label to the provider attempt/failure counters, breaking them out per `(provider, model)` pair. Off by default: a deployment with hundreds of discovered model ids is a series-count explosion waiting to happen. |
| `stateMetrics` | `bool` | `true` | Emits `llmgateway_provider_breaker_open`, `llmgateway_model_breaker_open`, `llmgateway_limit_fail_open_total`, `llmgateway_limit_store_errors_total`, `llmgateway_router_outcomes_total`, `llmgateway_model_cost_micro_usd_total` and `llmgateway_model_tokens_total`. `false` removes these seven families. The two model families count the billed cost and tokens by provider and served model, per process. `modelLabel` does not control them: they hold only served models, 1000 pairs at most. |

### `ModelPricing`

| Field | Type | Semantics |
|---|---|---|
| `inputPerM` | `float64` | USD per 1,000,000 input/prompt tokens. |
| `outputPerM` | `float64` | USD per 1,000,000 output/completion tokens. |
| `cachedInputPerM` | `*float64` | Optional. USD per 1,000,000 prompt tokens read from the provider prompt cache. Must be 0 or more. Absent: the `inputPerM` rate applies. See [Prompt caching](#prompt-caching). |
| `cacheWritePerM` | `*float64` | Optional. USD per 1,000,000 prompt tokens written to the provider prompt cache (Anthropic). Must be 0 or more. Absent: the `inputPerM` rate applies. |
| `cacheWrite1hPerM` | `*float64` | Optional. USD per 1,000,000 prompt tokens written with a one-hour lifetime. Must not be below the five-minute price. Absent: see [Cost](#cost). |

### `ModelMetaConfig` (a `modelMeta` entry)

Overrides one model's **context window and per-token cost for display**
— see [Model metadata](#model-metadata). Distinct from `ModelPricing`
above, which drives request-cost **accounting**: `modelMeta` never
changes what a request is billed.

| Field | Type | Default | Semantics |
|---|---|---|---|
| `contextTokens` | `int` | `0` (not overridden) | A value of `0` falls through to the next layer (discovery, then the built-in table) instead of overriding with an unknown value. Must not be negative. |
| `inputCostPerMTokMicroUsd` | `int64` | `0` (not overridden) | Input cost per 1,000,000 tokens, in micro-USD (1 USD = 1,000,000). `0` falls through to the next layer unless `free` is set. Must not be negative. |
| `outputCostPerMTokMicroUsd` | `int64` | `0` (not overridden) | Output cost per 1,000,000 tokens, in micro-USD. Same fallthrough rule as `inputCostPerMTokMicroUsd`. |
| `free` | `bool` | `false` | `true` sets both cost fields to an explicit, known zero — distinct from leaving them at `0`, which means "not overridden here, keep looking." Rejected at construction when combined with a non-zero cost field (contradictory). |
| `vision` | `bool` | unset (discovery, then treated as capable) | Declares whether the model accepts image input. It wins over a flag that discovery captured. A [smart router](#smart-routers) skips a model with `vision: false` when the request carries an image. On a translated `/v1/messages` request, the value also controls [`tool_result` images](#translation-vs-passthrough). When neither `modelMeta` nor discovery sets it, the model counts as capable. `GET /v1/models` advertises a known value (see [extension fields](#get-v1models-extension-fields)). |

### `TargetConfig` (an `mcpServers` entry)

| Field | Type | Semantics |
|---|---|---|
| `url` | `string` | Required; must parse with an `http` or `https` scheme, checked at construction. |
| `headers` | `map[string]string` | Optional. Static headers that the gateway sends to this server only. Values accept [secret forms](#secret-forms). See [MCP server headers](#mcp-server-headers). |

### `AgentConfig` (an `agents` entry)

| Field | Type | Default | Semantics |
|---|---|---|---|
| `url` | `string` | — | Required; same URL validation as `TargetConfig`. |
| `card` | `string` | `/.well-known/agent-card.json` | Path appended to the agent's gateway-relative proxy URL for its A2A agent-card listing. Must start with `/` when set, checked at construction — otherwise it concatenates onto the agent name instead of starting a new path segment, reaching the wrong route rather than failing cleanly. |

### Secret forms

Every `apiKey`/`password` field accepts one of three forms
(`secrets.go`):

- **Literal** — the value itself, used as-is. Fine for local/dev; avoid for
  anything real.
- **`env:VAR`** — read from environment variable `VAR` on the Traefik
  process. Errors if unset or empty.
- **`file:/path`** — read from a file, trimmed of surrounding whitespace.
  Errors if unreadable or the trimmed content is empty.

Provider keys, Redis's password, and inline users' keys are resolved
**once**, at plugin construction. A file-sourced user's `apiKey` is
re-resolved every time the users file's own hot reload actually fires
(see below), so it can use `env:`/`file:` forms too and pick up a rotated
value without a Traefik restart — but reload is gated on `users.json`'s
own mtime alone. Rotating just the *referenced* secret file, leaving
`users.json` itself untouched, is not picked up until something else also
changes `users.json`'s mtime.

### Key rotation

A user can have more than one key. `apiKey` is one key. `apiKeys` is a list
of further keys, each with `key` and an optional `expiresAt` (RFC3339). A
user needs at least one of the two. Both work in `users.inline` and in the
users file, and `key` accepts the [secret forms](#secret-forms).

```json
{"name": "alice", "group": "engineering", "apiKeys": [
  {"key": "env:ALICE_NEW"},
  {"key": "env:ALICE_OLD", "expiresAt": "2027-01-31T00:00:00Z"}
]}
```

- All keys of a user are the same user: same limits, counters and groups.
- A key is refused from its `expiresAt` instant. The gateway checks this on
  each request, the admin API and metrics included.
- An expired key gets **401**, also with `users.anonymousAcceptAnyKey`. It
  does not fall back to OIDC or to `anonymous`. The log line says that the
  key is expired and names the user.
- A key that you remove is an unknown key after the reload. With
  `users.anonymousAcceptAnyKey`, it runs as `anonymous`.
- Each key must be unique across all users, both sources and expired keys.
- A users file that holds an expired entry loads.
- A users file that the gateway cannot load or accept does not change any
  access. The admin warnings show this until a reload succeeds.

### Reference warnings

The gateway warns at startup, and in the admin warnings, about:

- a group `providers` pattern that matches no configured provider. `-none-`
  gives no warning.
- a smart router tier model that no provider serves after startup discovery.
  `gateway -check` contacts no upstream, so it warns only for a model whose
  provider prefix, after `modelAliases`, names no configured provider.

A warning does not stop startup.

### Gemini clients

Gemini SDKs send the key in `x-goog-api-key` or in `?key=`. With
`geminiKeyHeaders: true` (the default) the gateway accepts its own key
there:

- `x-goog-api-key` works on every route.
- `?key=` works only on the passthrough path of a `gemini` provider.
- A key in `Authorization` or `x-api-key` wins.
- On the passthrough path of a `gemini` provider, both places are client
  credentials. A wrong value there is a wrong key.
- The gateway removes its key before the upstream request and from its
  logs. A value that is not a gateway key stays on other routes.

Set `geminiKeyHeaders: false` to ignore both places and to forward them as
received. The access log of Traefik can record a `?key=` value before the
gateway sees the request, so use the header when you can.

The admin config view redacts `apiKeys[].key` and all target header values.
It keeps `env:` and `file:` references.

### Users file format

One JSON object, one `users` array, mounted from a single Kubernetes
Secret (`users_file.go`):

```json
{
  "users": [
    {"name": "alice", "group": "engineering", "apiKey": "sk-llmgw-..."},
    {"name": "bob", "group": "general", "apiKey": "env:LLMGW_KEY_BOB", "limits": {"requestsPerDay": 100}},
    {
      "name": "carol",
      "group": "engineering",
      "groups": ["friends"],
      "apiKey": "env:LLMGW_KEY_CAROL",
      "providers": ["gx10"],
      "models": ["gx10/GLM-5.3-Flash-EXL3"]
    },
    {"name": "dave", "oidcIdentity": "dave@example.com", "limits": {"requestsPerDay": 50}}
  ]
}
```

Dave has no key. His entry changes the limits and accounting name of the
OIDC virtual user for `dave@example.com` — see
[OIDC users (Open WebUI)](#oidc-users-open-webui).

Carol belongs to both `engineering` and `friends` (each group's own
grant authorizes her independently — see [`GroupConfig`](#groupconfig)),
**plus** a personal grant adding exactly one `gx10` model — an addition
on top of whatever `engineering`/`friends` themselves already allow, not
a cap on her overall access.

A file user with the same `name` as an inline user overrides it (the
inline entry is dropped from the merged set). Hot reload polls the file's
mtime, throttled to once per 5 seconds on the request path, and is
best-effort: a reload already in progress is skipped rather than
serialising every concurrent request behind it, so a change lands within a
few request-driven checks, not necessarily on the very next one. A
reload's own error (unreadable file, malformed JSON, a user referencing an
unknown group, a duplicate key) is logged and the last good user set is
kept — a bad edit to the file never breaks already-authenticated traffic.

## Model routing

- A model id in **`provider/model`** form resolves directly against that
  provider, but only when the part before the slash names an actually
  configured provider. Any other id — including one that merely contains a
  slash, such as an upstream's own `uni/deepseek-v4-flash-0731` naming — is
  treated as a single **bare** id.
- A bare id resolves against the first configured provider, in sorted
  provider-name order, whose known model set (explicit `models` plus any
  discovered ids) contains it. When more than one provider knows the same
  bare id, the sorted-first provider wins it and the gateway logs a
  collision warning once per id; every provider's copy stays reachable
  through the explicit `provider/model` form regardless of who won the
  bare id, and `GET /v1/models` lists both the bare (winner's) form and
  every `provider/model` form.
- **On the unified routes** (`modelRegistry.resolve`, used by
  `/v1/chat/completions`, `/v1/embeddings`, `/v1/rerank`, and the three media
  endpoints), authorization requires both `group.allowsProviderModel` and
  `group.allowsProvider` for the resolved provider — a model that exists
  but the caller's group cannot reach returns 403, distinct from a model no
  configured provider knows at all (404). Native passthrough
  (`/{provider}/...`) always checks `group.allowsProvider`, and additionally
  checks `group.allowsProviderModel` (or, for a multi-group/personal-grant
  caller, `group.allowsPassthroughModelForPath`, which also couples the
  REST path into the same grant) — against a `model` field peeked from the
  request body — whenever the group's `models` list is non-empty; see
  [Native passthrough model authorization](#native-passthrough-model-authorization)
  and the authorization row in [Unified vs.
  passthrough](#unified-vs-passthrough).
- **Discovery**: `GET {baseUrl}/v1/models` for an `openai`-type provider,
  `GET {baseUrl}/v1/models` for `anthropic`, `GET {baseUrl}/v1beta/models`
  for `gemini`. Runs once at plugin construction (bounded to 5s per
  provider), then again no more often than `discoveryInterval`. A failed
  refresh is logged and keeps the provider's last-known discovered set —
  **stale-while-error**, never an empty list just because one refresh
  attempt failed.

  **Refresh is request-driven, not a background timer.** The plugin runs
  inside Traefik's own process, so it deliberately starts no periodic
  ticker of its own: the interval is checked on each incoming request
  (`ServeHTTP`), and a refresh is spawned only when it has elapsed. Three
  consequences worth knowing:

  - **An idle gateway never refreshes.** With no traffic at all, the
    discovered set stays as it was, indefinitely. The retries in the next
    bullet are the only exception.
  - **A provider with no discovered model is retried in the background.**
    This applies when the first listing fails or returns no model. The first
    retry runs after 10s. The delay then doubles, up to 5 minutes. The retries
    stop when the provider returns a model. They pause after 10 minutes
    without a request and start again with the next request. Only the first
    retry can add a failure to the discovery circuit breaker.
  - **A new model upstream takes up to `discoveryInterval` to appear** —
    an hour by default. Lower `discoveryInterval` on the providers whose
    catalogues actually change if you want it sooner; it costs one extra
    model-listing call per provider per interval.
  - **There is no manual refresh trigger.** The admin API is read-only
    (`overview`, `targets`, `usage`, `usage/history`); restarting the
    plugin is the only way to force discovery immediately.

  This is why `GET /v1/models` can lag a provider that just published a
  model, and it is behaviour, not a fault. Discovery health itself is
  visible per provider in the admin dashboard and as
  `llmgateway_provider_healthy` on `/metrics`.

## Model aliases

Operator-defined indirection: a client-facing alias id that resolves to a
real target model id. `modelAliases` is empty by default, and an empty map
changes nothing about model resolution — this is purely additive.

```yaml
http:
  middlewares:
    llmgateway:
      plugin:
        llmgateway:
          # ... providers, groups, users unchanged ...
          modelAliases:
            # Client-facing name -> real target. The target can itself be
            # bare ("gpt-5-mini") or provider-prefixed
            # ("anthropic/claude-sonnet-4-5"); either resolves through the
            # normal rules in [Model routing](#model-routing) above.
            aliased/coding: "anthropic/claude-sonnet-4-5"
            aliased/fast: "gpt-5-mini"
```

- **Swapping the underlying model**: point an alias at a different target
  and let Traefik's dynamic-config reload apply it — no gateway restart,
  no client-side change. A client that has always addressed
  `aliased/coding` keeps working unmodified after the operator moves that
  alias to a newer model.
- **Precedence**: an EXACT alias match wins resolution before any other
  rule, including `provider/model` prefix splitting — checked first in
  `modelRegistry.resolve`. The target then resolves through the same
  rules as any other id (bare, `provider/model`, or a discovered id).
  Because of this, an alias whose id contains a `/` is rejected at
  construction if the part before the `/` names an actually configured
  provider (it would be shadowed by prefix resolution) — see the
  validation rules below.
- **Authorization**: a group may use an alias when its `models` glob
  matches the **alias name itself**, OR when it already grants access to
  the **resolved target** — either is enough. `providers` still gates the
  target's own provider as usual.
- **Validation at construction** (a bad alias config fails the same way a
  bad provider config does — no gateway starts with a broken alias
  table):
  - the alias must be non-empty and contain no control characters;
  - when the alias contains `/`, its prefix must not name a configured
    provider (would be shadowed by prefix resolution);
  - the alias must not equal an explicit `models` entry of any provider
    (ambiguous — which one wins?);
  - the target must not itself be another alias (no alias chains);
  - the target must not be empty.
  A target naming a model that is not yet known (awaiting a provider's
  first discovery fetch, or simply never configured) is accepted at
  construction — it resolves lazily. An unresolvable target at request
  time returns 404 with a message naming both the alias and the missing
  target. A target that is later discovered and collides with an
  already-configured alias id is not a construction error either — the
  alias always wins that resolution, and the gateway logs one warning
  per such id.
- **`GET /v1/models` listing**: every alias the caller's group may use is
  listed as a model object alongside real models — `id` is the alias,
  `owned_by` is the target's resolved provider name. An alias whose
  target does not resolve yet is omitted from the listing until it does.
- **Echo behavior**: exactly like the existing provider-prefix alias echo
  (`__alias`, [Unified vs. passthrough](#unified-vs-passthrough)) —
  `anthropic`- and `gemini`-type targets build their own response
  envelope and echo the client's exact alias string back in its `model`
  field. An `openai`-type target's response is a **verbatim passthrough**
  of the upstream body, so its `model` field carries whatever the
  upstream itself returned (typically the bare upstream model id) —
  **not** the alias — the same documented v0.1 passthrough asymmetry,
  unchanged by this feature.
- **Applies everywhere a model routes**: unified chat and embeddings,
  `/v1/images/generations`, `/v1/audio/speech`, and
  `/v1/audio/transcriptions` (including its multipart rewrite — the
  upstream `model` field receives the resolved target's own upstream id,
  never the alias, exactly like a provider-prefixed id already does).
- **Admin overview**: `GET /admin/api/overview` includes an `aliases`
  array (`{alias, target}`, sorted by alias) — see [Admin](#admin). No
  secrets involved.

## Smart routers

A smart router is a virtual model. The client requests the router name, such as `auto`. The gateway scores the request, picks a tier of real models, and escalates to a higher tier when the upstream fails. A router costs nothing when `smartRouters` is empty.

### Smart router example

Three tiers, several models in the upper tiers, and every optional key at a useful value. Remove the keys you do not need. Each tier model must name a model the gateway can serve.

```yaml
http:
  middlewares:
    llmgateway:
      plugin:
        llmgateway:
          # ... providers, groups, users unchanged ...
          smartRouters:
            auto:
              tiers:
                - name: small
                  minScore: 0
                  models: ["openai/gpt-5-mini"]
                - name: medium
                  minScore: 300
                  models: ["anthropic/claude-sonnet-4-5", "openai/gpt-5"]
                - name: large
                  minScore: 600
                  models: ["anthropic/claude-opus-4-5", "openai/gpt-5-pro"]
              keywordRules:
                - tier: large
                  keywords: ["security review", "architecture"]
              defaultTier: small
              toolsMinTier: medium
              classifier: v2
              riskZ: 128
              intentTiers: {debug: large}
              session: {enabled: true}
              calibration: {mode: shadow}
              selection: adaptive
              saturationDowngrade: true
              maxAttempts: 4
              firstByteTimeout: 40s
              timeoutFallback: true
              contextEscalation: true
```

Clients send `"model": "auto"`. The router name must not collide with a provider prefix, an explicit model id, or a model alias.

### Configuration keys

All keys sit under `smartRouters.<name>`. The gateway refuses the config when a value is out of range.

| Key | Default | Meaning |
|---|---|---|
| `tiers` | required without `models` | List of tiers, cheapest first. The position is the rank. |
| `models` | none | Models of a router with no tiers. Set `tiers` or `models`, not both. See [Routers with models](#routers-with-models). |
| `tiers[].name` | required | Tier name. Must be unique in the router. |
| `tiers[].models` | required | Models of the tier. A model appears in one tier only. A router cannot name another router. |
| `tiers[].minScore` | required | Lowest score the tier serves, 0 to 1000. The first tier needs 0. Each later value must be higher. |
| `keywordRules` | none | Raise a request to `tier` when its text holds one of the `keywords`. At most 64 keywords in total. |
| `defaultTier` | first tier | Tier for a request with no user text. |
| `toolsMinTier` | none | Floor for a request that carries tools or tool history. |
| `weights` | see [Tiers, scoring and floors](#tiers-scoring-and-floors) | Override the v1 weights, each 0 to 1000. |
| `classifier` | `v1` | `v1`, `v2` or `v3`. See [Classifier v3](#classifier-v3). |
| `riskZ` | `128` | v2 uncertainty margin, 0 to 400. `0` turns the margin off. |
| `sizeBonus` | `true` | v2 score points for a large prompt and a long history. See [Size bonus](#size-bonus). |
| `reasoningHints` | `true` | `false` stops a client `reasoning_effort` of `medium` or `high`, or `thinking` of type `enabled`, from raising a request to the top tier. See [Reasoning hints and the marker floor](#reasoning-hints-and-the-marker-floor). |
| `relaxMarkerFloor` | `false` | `true` lowers the floor for two or more reasoning words (for example "analyze" and "optimize") from the top tier to the tier below it. |
| `askStripTags` | none | A list of tag names, for example `["system-reminder"]`. The router skips matching `<tag>...</tag>` blocks when it reads the user text for routing. See [Text that a client injects into the ask](#text-that-a-client-injects-into-the-ask). |
| `maxTokensHints` | `true` | `false` stops the client `max_tokens` and `max_completion_tokens` from adding score. See [The shape of the ask](#the-shape-of-the-ask). |
| `askTextCap` | `0` | Use `0` for the default text sampling, or set a byte limit from `256` to `8192`. See [The shape of the ask](#the-shape-of-the-ask). |
| `askTextTail` | `true` | `v2` scores the start and the end of an ask longer than `askTextCap`. `false` scores the start only. See [The shape of the ask](#the-shape-of-the-ask). |
| `toolFailAnchored` | `true` | `v2` and `v3` judge a failed tool result by `is_error` and by the shape of its lines. `false` matches words anywhere. See [Tool failures](#tool-failures). |
| `capCutNeutral` | `true` | A length cut at the client's own output cap is no evidence about the model. `false` judges it by size. See [Outcomes](#outcomes). |
| `firstOutputSignal` | `true` | Measure a stream to its first output, not to its first byte. See [First output](#first-output). |
| `firstOutputDeadline` | `false` | Make `firstByteTimeout` wait for first output, and hold a stream until then. Needs `firstByteTimeout`. See [First output](#first-output). |
| `mathStrict` | `false` | Tighten math matching in classifier v2. See [Strict math intent](#strict-math-intent). |
| `intentTiers` | none | Pin a v2 intent to a tier by name. |
| `shadowWeights` | none | Second v1 scoring for comparison. Never changes routing. |
| `shadowClassifier` | `v3` with `classifier: v2`, else none | `v2` or `v3` scores requests a second time for comparison. `off` disables it. `v2` and `v3` cannot be set with `shadowWeights`. See [Shadow comparison](#shadow-comparison). |
| `targetTopShare` | `0` | Highest percent of asks that reach the top tier by score, 1 to 99. `0` keeps the top `minScore`. See [Target top share](#target-top-share). |
| `session.enabled` | `false` | Keep a tier pin per conversation. |
| `session.header` | `X-Session-Id` | Request header that carries a client session id. |
| `session.ttlSeconds` | `21600` | Idle lifetime of a session record, 60 to 604800. |
| `session.idleResetSeconds` | `1800` | Silence after which the pin resets, 1 to 604800. Must not exceed `ttlSeconds`. |
| `session.decayAsks` | `3` | Calm new asks that lower the pin one tier, 1 to 50. |
| `session.regenWindowSeconds` | `120` | Window in which a repeated ask counts as a regenerate, 5 to 3600. |
| `session.toolFailStreak` | `3` | Failing tool results in a row that raise a tool loop one tier, 2 to 20. |
| `session.pinIgnoresMargin` | `true` | Keep the risk margin out of the pin. `false` pins the served tier. See [Sessions](#sessions). |
| `calibration.mode` | `off` | `off`, `shadow`, or `live`. |
| `calibration.targetBadPct` | `3` | Bad-answer share a tier must stay under, 1 to 50. |
| `calibration.minSamples` | `200` | Requests a boundary needs before it moves, 50 or more. |
| `calibration.step` | `25` | Points added to an offset per refresh, 1 to 100. |
| `calibration.maxLower` | `150`, reduced to fit tier gaps | Largest drop of a threshold, 0 to 300. |
| `calibration.maxRaise` | `0` | Largest rise of a threshold, 0 to 100. |
| `calibration.freeze` | `false` | Set every offset to zero. |
| `selection` | `ordered` with `tiers`, `balanced` with `models` | `ordered`, `hash`, `adaptive`, or `balanced`. |
| `adaptive.explorePct` | `5` | Chance in percent that a random candidate goes first, 0 to 50. |
| `adaptive.loopAffinity` | `true` | A conversation stays on the model that answered it last. See [Loop affinity](#loop-affinity). |
| `adaptive.windowHours` | `6` | Hours of reward counters that count, 1 to 12. |
| `adaptive.latencyWeightPct` | `30` | Share of the reward a slow first byte can remove, 0 to 100. Only streaming answers take this penalty and feed the first-byte average. |
| `maxAttempts` | `4` | Upstream attempts per request. |
| `firstByteTimeout` | off | Go duration of at least `1s`. Escalate when an attempt starts too slowly. |
| `timeoutFallback` | `false` | After every attempt misses `firstByteTimeout`, add one attempt on a lower tier. Needs `firstByteTimeout` and two tiers. |
| `contextEscalation` | `true` | Skip models whose known context window is too small. |
| `saturationDowngrade` | `false` | Start one tier lower when the classified tier is full. Needs two tiers. |
| `downgradeBand` | `100` | Points above a threshold in which a downgrade can happen, 0 to 300. |
| `decision` | none | Ask a THX-02 decision model about requests near a tier boundary. See [Decision model assist](#decision-model-assist). The router needs `classifier: v2`. |
| `decision.provider` | required | Name of the `providers` entry that serves the decision path. |
| `decision.path` | `/v1/decide` | Decision endpoint. It must start with `/`. The provider needs a `pathBaseUrls` prefix that matches it. |
| `decision.mode` | `shadow` | `off`, `shadow`, or `live`. |
| `decision.timeout` | `500ms` | Go duration for one call, `50ms` to `2s`. |
| `decision.minProb` | `700` | Least answer probability that can move a tier, per mille, 1 to 1000. |
| `decision.band` | `100` | Score distance from a tier boundary that triggers a call, 1 to 1000. |

### Tiers, scoring and floors

Scores run from 0 to 1000. A request goes to the highest tier whose `minScore` its score reaches. The default classifier is `v1`.

- **v1 signals**: the gateway scores the newest user text, looking back up to 32 messages. It adds points for length, code markers, reasoning markers, technical vocabulary, multi-step phrasing, and several questions. It subtracts points for short, simple questions. A request with `tools`, or tool calls in its history, also adds the `tools` weight.
- **v1 weights**: `weights` overrides the defaults `length` 100, `code` 300, `reasoning` 250, `technical` 250, `multiStep` 30, `multiQuestion` 20, `simple` 50 (a penalty), and `tools` 100. The score stays between 0 and 1000.
- **Floors**: a floor raises the tier and never lowers it. By default, `reasoning_effort` of `medium` or `high`, `thinking.type: enabled`, and two or more reasoning markers each set a top-tier floor. See [Reasoning hints and the marker floor](#reasoning-hints-and-the-marker-floor). `toolsMinTier` floors every request with tools or tool history. A keyword rule raises the request to its tier.
- **Empty text**: a request with no user text uses `defaultTier`.
- **Reasons**: each routed request carries one reason: `score`, `keyword`, `floor`, `default`, `skipped`, `session`, `loop`, `bump`, or `saturated`. `skipped` means the first attempted tier sits above the classified tier because lower tiers had no usable target.

### Classifier v2

Set `classifier: v2` to score the newest real ask. The v1 output does not change when you leave the default. Floors and keyword rules still raise the tier last, and v2 never lowers a rank.

- **Ask search**: v2 looks back up to 400 messages. A tool loop keeps the tier of the ask that started it, because a user turn that carries tool results is never the ask.
- **Prose and paste**: v2 splits the ask into prose and pasted material. Fenced code, dense or short-line paragraphs, and logs count as paste. Markers and keyword rules read only the prose, so a marker inside a paste cannot move the tier.
- **Request shape**: v2 also reads the size, the history length, the requested output, JSON mode, and non-Latin or unrecognised language.
- **Intents**: the prose gets one intent: chit-chat, rewrite, edit, debug, design, or math. Each intent has a base score on the router's own ladder. The same intent lands on the same relative tier for any `minScore` layout. The v1 score is a lower bound.
- **Hard subjects**: a request whose subject needs a stronger model, whatever its wording, lifts the score to the `debug` or `design` base.
- **Tool-output failure**: when one of the newest three tool results shows a failure, v2 raises the score to at least the `edit` base. See [Tool failures](#tool-failures).
- **Ladder positions**: a position runs from 0 (score 0) to 1000 (the first boundary above tier 0) to 2000 (the top boundary). The defaults are chit-chat 0, rewrite 400, edit 1000, debug 1500, design 1800, math 2000. Text the English markers cannot classify uses 1000.
- **`intentTiers`**: map an intent to a tier name to pin it to that tier's `minScore`. The keys are `chitchat`, `rewrite`, `edit`, `debug`, `design`, `math`, and `foreign`. A key that is not an intent, or a name that is not a tier, fails validation.
- **Uncertainty margin**: v2 computes a spread `sigma` and routes on `score + riskZ * sigma / 100`, scaled to the router's tier spacing. Doubt routes up. `sigma` grows for non-Latin text, long text with no recognised intent, a truncated history, a very short follow-up, and conflicting intents. The default `riskZ` of 128 means 1.28 sigma. Set `riskZ: 0` to turn the margin off.

### Size bonus

v2 adds points for the size of the conversation. A prompt above 32000 estimated tokens adds 60 points. More than 20 messages add 40 points, except on a routine tool step. Both values scale with the tier layout.

An agent session passes both limits early and stays above them. Each later ask then gets 100 points that say nothing about the ask. On tiers at 0, 150 and 350, a `debug` ask has the base score 250, so it reaches the top tier on size alone.

Set `sizeBonus: false` to remove these two bonuses:

```yaml
smartRouters:
  auto:
    classifier: v2
    sizeBonus: false
```

- **Default**: `true`. A router without the key scores as before.
- **Scope**: the key changes the v2 score only. It has no effect on a router that uses neither `classifier: v2` nor `shadowClassifier: v2`.
- **Kept bonuses**: the points for the requested output, JSON mode, pasted code and logs stay.
- **Direction**: the key never raises a score. It never raises a tier when `tiers[1].minScore / 150` is not above `(top minScore - tiers[1].minScore) / 200`. Tiers at 0, 150 and 350 meet this condition.
- **Narrow top tier**: on other layouts, a point of the uncertainty margin is worth more below the first boundary than above it. A score that the bonus moved past that boundary can then route lower than the same score without the bonus. Tiers at 0, 300 and 400 show this for a score of 250 with the history bonus.
- **Tool loops**: a tool-result turn keeps the tier of the ask that started the loop. The key changes where a loop starts, not this rule.

### Reasoning hints and the marker floor

On both classifiers (`v1` and `v2`), two signals set a top-tier floor by default:

- A client field `reasoning_effort` of `medium` or `high`, or `thinking` with `type: enabled`.
- Two or more reasoning words in the prompt, such as "analyze", "optimize" or "what if".

Clients differ in what their effort levels mean, and common words are a weak sign of difficulty. Both rules can therefore send a trivial request to the top tier. Add these settings to an existing router with `tiers`:

```yaml
smartRouters:
  auto:
    reasoningHints: false
    relaxMarkerFloor: true
```

- **Default**: a router without the keys behaves as before.
- **`reasoningHints: false`**: disables the top-tier floor from the client fields. Scoring and other routing rules, including keyword rules and the tools floor, still apply.
- **`relaxMarkerFloor: true`**: lowers the reasoning-marker floor by one tier when the router has at least two tiers. The score or another routing rule can still take the request to the top tier.
- **Observe**: the counter `llmgateway_router_floor_cause_total{router,tier,cause}` shows why requests sit above their score tier. The `tier` label is the first tier the gateway attempts. The causes are `explicit_reasoning`, `tools`, `marker`, `keyword`, `margin` and `session_pin`. The counter is per process and does not use the shared store.
- **Score bands**: the counter `llmgateway_router_score_total{router,reason,band}` counts first attempts by routing reason and by the score before the risk margin. The `band` label is the four-digit lower bound of a 50-point step. For example, scores from 50 to 99 use `band="0050"`, and scores of 1000 or higher use `band="1000"`. Routers configured with `models` emit `reason="default",band="0000"` because they do not score requests. For routers with `tiers`, compare the band ranges with the tier `minScore` values. The counter is per process and does not use the shared store.
- **Ask shape**: the counter `llmgateway_router_ask_total{router,tier,intent,size}` counts first attempts by the size and intent of the ask. See [The shape of the ask](#the-shape-of-the-ask). `llmgateway_router_new_ask_total` has the same labels and counts new asks only.
- **Math markers**: for routers using `classifier: v2`, the counter `llmgateway_router_math_marker_total{router,marker}` counts first attempts classified as math, once for each matched marker. The former `struct` label value was replaced by the `sym_*` values listed under [Strict math intent](#strict-math-intent), even when `mathStrict` is `false`. Update dashboard and alert filters that select `marker="struct"`. By default, the math intent uses the top tier’s `minScore` as its base score. Set `intentTiers` to override it. The counter is per process and does not use the shared store.

### Text that a client injects into the ask

Agent clients add blocks to the user message, for example project rules and skill lists inside `<system-reminder>` tags. The scorer reads the whole message, so that text counts as part of the ask. Its length, code and technical words raise the score of a one-line request above the top tier threshold. On the project fixtures, wrapping each ask in one such block raised the top tier share from about 42% to about 94% on the main fixture set.

```yaml
smartRouters:
  auto:
    askStripTags: ["system-reminder"]
```

- **Default**: omitting the key or setting it to `[]` leaves scoring unchanged.
- **Effect**: the router removes complete matching blocks and one immediately following line break from the text it uses for classification. Matching is case-sensitive, and opening tags can have attributes. The gateway still sends the blocks upstream.
- **Earlier asks**: an opening tag without a matching closing tag stays in the text. If removing the blocks leaves only whitespace, the router looks for an earlier user ask. The router leaves tool results intact.
- **Names**: set up to 16 names, each 1 to 64 ASCII characters. Start each name with a letter and use only letters, digits, `-`, `_` or `:`.
- **Scope**: the key applies to the `v1` and `v2` classifiers. A router with `models` and no `tiers` refuses a nonempty list.
- **Limit**: the key removes the listed tags only. It does not detect other injected text.

### The shape of the ask

A client sets `max_tokens` for its own reasons, and an agent client often sets a large value on every request. That value says nothing about how hard the ask is. Long prose after the real question can also raise the score. Two keys let the router score the ask alone. A third key, `askTextTail`, picks the part of a long ask that the cap keeps.

```yaml
smartRouters:
  auto:
    maxTokensHints: false
    askTextCap: 1024
```

- **Default**: `maxTokensHints` is `true`. Omitting `askTextCap` or setting it to `0` keeps the default 8192-byte text sampling, which takes text from both ends of oversized input.
- **`maxTokensHints: false`**: the v2 scorer drops the output bonus and both score floors tied to a large requested output. This setting applies to v2 scoring only.
- **`askTextCap`**: with a positive cap, v2 reads up to that many bytes of the extracted prose and cuts at UTF-8 character boundaries. `askTextTail` picks the part. Pasted code and logs can still contribute their own signals. The v1 classifier uses the cap to sample both ends of oversized user text.
- **`askTextTail`**: the default is `true`. v2 reads half of the cap from the start of the prose and the rest from its end, because the question often follows pasted or injected text. Set `false` to restore the earlier behaviour, which reads the start only. The key has no effect on the v1 classifier or when `askTextCap` is `0`.
- **Measured trade**: the test measures a cap of `1024` with the layout `0/150/350`. On older labelled asks wrapped in filler prose, under-routing falls from 2.7% to 0.2%, over-routing moves from 43.2% to 43.5%, and the top tier share rises from 46.1% to 55.6%. On 39 long asks written for this key, under-routing falls from 25.6% to 7.7%, over-routing rises from 2.6% to 10.3%, and the top tier share rises from 23.1% to 53.8%. A trivial ask after a long boilerplate block can reach the top tier, because the end of that block now counts.
- **Limits**: the gateway accepts `0` or `256` through `8192` for `askTextCap`. A router with `models` and no `tiers` refuses either value of `maxTokensHints` or `askTextTail`, and any nonzero `askTextCap`.
- **Observe**: tiered routers emit `llmgateway_router_ask_total{router,tier,intent,size}` on the first attempt. The `tier` label is the first tier attempted. The `size` label buckets the newest user ask after `askStripTags` and before `askTextCap` into `lt200`, `lt1k`, `lt4k`, `lt16k` or `ge16k` bytes. The `intent` label gives the v2 intent, or `none` for v1 and requests without a scored ask. The counter is per process and does not use the shared store.
- **New asks**: `llmgateway_router_new_ask_total` has the same labels. It counts only requests whose newest message, apart from system messages, is user text and not a tool result. Tool-loop steps do not count, so it shows the shape of distinct asks. A client retry counts again. The counter is per process.

### Strict math intent

With the default loose matching, ordinary code and prose can trigger the math intent. The symbol `f(x` matches `if(x` and `buf(x`. A single `derive` matches a request to derive a name.

Set `mathStrict: true` on a tiered router with `classifier: v2` to tighten live matching. On a v1 router with `shadowClassifier: v2`, the setting affects only the shadow score.

```yaml
smartRouters:
  auto:
    classifier: v2
    mathStrict: true
```

- **Symbols**: `f(x` and `f(f(` count only at a word start. An ASCII letter, a digit from `0` to `9`, `_` or `.` immediately before the symbol stops the match. The other symbols (`$$`, `\frac`, `\sum`, `∀`, `∃`, `≤`) match as before.
- **Weak markers**: `derive`, `converge` and `complexity of` give the math intent only with a different marker or a formula symbol. Every other marker, such as `prove`, still gives it alone.
- **Eval**: with the key on, the fixture sets show 0 extra under-routes. Adding `invariant` or `show that` to the weak list under-routes one fixture on each of two sets, so they stay strong.
- **Refused**: a router with `models` and no `tiers` rejects `mathStrict: true`.
- **Observe**: `llmgateway_router_math_marker_total{router,marker}` shows the markers that set the intent. A formula symbol has the label `sym_dollar`, `sym_frac`, `sym_sum`, `sym_forall`, `sym_exists`, `sym_leq`, `sym_fx` or `sym_ffx`.

### Shadow comparison

A shadow scoring runs beside the live one and never changes routing. Use one of two keys. The gateway refuses a router that sets `shadowWeights` and also sets `shadowClassifier` to `v2` or `v3`.

- **`shadowWeights`**: scores each request a second time with other v1 weights, for example `{code: 0}`.
- **`shadowClassifier: v2`**: scores each request with v2 on a v1 or v3 router.
- **`shadowClassifier: v3`**: scores one request in eight with the v3 model. This is the default for a router with `classifier: v2` and no `shadowWeights`. The sample keeps the speed under Yaegi. A score for every request costs about as much as v2 itself. The agreement matrix counts the sampled requests only.
- **`shadowClassifier: off`**: no shadow.

The v3 shadow uses its learned thresholds and the configured `minScore` values. It does not use calibration offsets or `targetTopShare`. It reads the session pin of the live router and writes no session. On a v1 router it reads no session.

For each request the gateway counts the live tier against the shadow tier. It stores no prompt text and no per-request record. The counters use monthly buckets, shared through Redis when configured and kept per instance otherwise. The router panel on the admin Smart routers page shows the counts as an agreement matrix: rows hold the live tier, columns hold the shadow tier, and the diagonal holds the requests where both agree. Mass below the diagonal means the shadow routes lower. Mass above it means the shadow routes higher. The panel also shows the number of requests that the shadow routes lower and higher.

The full matrix overstates agreement. A tool-loop step or a session pin raises the shadow to the live tier, and floors and keyword rules raise both. So the gateway also counts a second matrix, `stats.shadowAsks`, on a router with a live v2 or v3 classifier. It holds new asks only, by the tiers of the two scores alone. The v2 score still reads the session for a short follow-up. Use this matrix to compare two classifiers. It shows where they differ, not which one is right.

### Classifier v3

`classifier: v3` scores the newest ask with a small linear model over hashed words. It is not the default, because it did not beat v2 on asks of a source that it did not see. The score has no `riskZ` margin. The model has two learned thresholds. The router maps them to the second `minScore` and the top `minScore`. Floors, keyword rules and sessions work as with v2. The key `decision` needs `classifier: v2`.

The model was trained on asks and labels that a language model wrote. See `tools/router-train/README.md` for the data and the results.

### Target top share

Set `targetTopShare` on a tiered router with `classifier: v2` or `v3` to hold the top tier near a share of the asks.

- **Threshold**: the router keeps a histogram of the score plus the margin of new asks. The top threshold is the upper edge of the highest group that does not fit the target. So at most the target share of the sampled scores reaches the threshold. It can be much less, because many asks have the same score.
- **Start**: the configured top `minScore` applies until the router has 500 samples. The histogram halves at 20000 samples. Each instance keeps its own histogram, and a restart empties it.
- **Limits**: the threshold stays above the second highest tier. It can go below the configured `minScore` when the target is above the present share. Floors, keyword rules and session pins still raise a request to the top tier, so the routed share can be above the target. The `decision` key still looks for requests near the configured thresholds.
- **Intent bases**: the `design` intent scores exactly the top `minScore`. A raised threshold passes it, and the ask goes one tier down. There is no exception, because an exception breaks the target. On 1169 seen asks with the layout `0/150/350` and a target of 10, the top share falls from 21.2% to 8.5%. Under-routing rises from 17.9% to 21.4%. 10 of 69 design asks stay at the top. With an exception for design asks, the share is 13.5%, above the target.

### Decision model assist

A router can ask a THX-02 decision model to settle requests that the v2 score cannot place with confidence. The feature is off when `decision` is absent. A router without it routes as before.

```yaml
decision:
  provider: gx10
  mode: shadow
  timeout: 500ms
  minProb: 700
  band: 100
```

- **Requirements**: the router needs `classifier: v2`. The `provider` must exist and must have a `pathBaseUrls` prefix that matches `path` on whole path segments. The gateway refuses the config otherwise. The provider must also have `type: openai`. Any other type passes validation, but every call fails with the outcome `error`. With `mode: off` the gateway skips these checks and sends no calls.
- **When it asks**: the gateway calls the model only when all of these hold. The score step decided the tier, so a session-pinned request never asks. The request has user text. The score lies within `band` of the threshold of any tier above the first. The threshold is the tier `minScore` after the live calibration offset. In `live` mode the gateway also skips the call when a floor or keyword rule already sets the tier at or above one step over the heuristic tier, because no answer can change the result. `shadow` mode still calls, so the statistics stay complete.
- **Request**: the gateway sends the first 1024 bytes of the system text, a blank line, and the first 8192 bytes of the newest user ask. A cut that falls inside a multi-byte character moves back to the character start. The v2 score does not use these cut texts. It also sends the tier names, cheapest first. The model returns one probability for each tier. The tier with the highest probability is the model tier.
- **One-step limit**: the model can move the tier by one step toward its own tier, never further. It can move the tier only when its probability reaches `minProb`. A lower probability counts as `lowconf` and changes nothing. A moved tier gets the routing reason `model`, unless a floor or keyword rule then raises it.
- **Shadow and live**: `shadow` makes the same call and records the same outcome, but never changes the tier or the reason. Run `shadow` first, compare the grid, then set `live`.
- **Floors still win**: keyword rules and floors, such as `toolsMinTier`, run after the model. They only raise a tier. The model can lower a tier, but it cannot go below a floor.
- **Fallback**: on a timeout, an error, an open breaker, or a low probability, the heuristic tier stands. The request never waits longer than `timeout`. A client that cancels during the call records `error` and does not count toward the breaker. A non-2xx status, bad JSON, or an unknown tier index counts as an error.
- **Breaker**: three failures in a row (timeouts or errors) open the breaker for 30 seconds. The gateway makes no calls while it is open. One success resets the count.
- **Cache**: each router keeps up to 1024 answers in memory for 10 minutes. The key is a hash of the text sent to the model. The cache holds the tier and the probability, not the text. A hit has the outcome `cache` and applies like a fresh answer.
- **Outcomes**: a request that is not near a boundary records nothing. Each other request records one outcome.

| Outcome | Meaning |
|---|---|
| `agree` | The model tier equals the heuristic tier. |
| `override` | The model tier differs and its probability reached `minProb`. In `live` mode the tier moves. |
| `lowconf` | The probability of the answer is below `minProb`. The gateway checks this first, so an answer that agrees can still be `lowconf`. |
| `timeout` | The call exceeded `timeout`. |
| `error` | The call failed, returned a non-2xx status, or returned an answer the gateway cannot read. |
| `breaker` | The breaker was open, so the gateway made no call. |
| `cache` | A cached answer served the request. |

- **Metrics**: `llmgateway_router_decision_total{router,outcome}` counts the outcomes. `llmgateway_router_decision_tiers_total{router,heuristic,model}` counts the heuristic tier against the model tier. It counts only answers from the model or the cache.
- **Saturation**: the saturation downgrade applies only when the reason is `score`. A tier that the model raised or lowered has the reason `model`, so the downgrade skips it.
- **Admin panel**: the router panel shows the decision settings and the outcome counts. It also shows a grid with the heuristic tier in the rows and the model tier in the columns. Mass off the diagonal shows where the model disagrees.
- **No retention**: the gateway does not store or log prompt text for this feature. No log line, event, or counter holds it. The decision call writes no log line.

### Tool failures

A failed tool result raises the score of a tool loop. `toolFailStreak` failed results in a row raise the loop one tier. `toolFailAnchored` picks the rule.

- **`true` (default)**: an Anthropic `is_error` flag decides when it is present. `false` means success. Plain text counts only by a failure form at the start of a line, or in a full known shape. Examples are `bash: x: command not found`, `fatal: ...`, `--- FAIL`, a compiler `file:line:col: error:` and a test summary with a failure count. A search hit, a commit subject or prose that names an error does not count.
- **`false`**: `is_error: true` counts, and words such as `error:`, `FAIL` or `Exception` count anywhere in the text.
- **Read**: both rules read the first and the last 2048 bytes of a result.
- **Text blocks**: `true` also reads a result that is a list of text blocks, as one text. It reads at most 32 blocks from each end. Text beside a `tool_result` block in a user message is the user's own text, and the rule does not read it. `false` does not read text blocks.
- **Limits**: a document or a program that prints a line such as `error: none` still counts. A command that fails without a message, or with its own wording, does not count. Past 64 candidate lines in one result, the rule reads no further and does not count the result.
- **Measured**: the test runs on 226 recorded command outputs, labelled by exit code. See `tools/router-train/tool_outputs.py`. On the 84 held-out outputs, the old rule marks 9 of 29 successes and misses 29 of 55 failures. The new rule marks 3 and misses 9. These are local commands, not live traffic.
- **Model**: the `v3` model was trained with the old rule.

### First output

Some servers send a role-only event before they read the prompt. The first byte then comes after some milliseconds, while the first token can take minutes. First output is the first stream event with text, reasoning text, a refusal, an image, audio or a tool call. The start of a thinking block also counts, even when the block is empty. A role delta, an empty content, a comment, a ping, `message_start` and an empty text block do not count.

Two keys use first output. `firstOutputSignal` only measures it. `firstOutputDeadline` changes how a stream is delivered.

With `firstOutputSignal: true`, the default, a router does these things for a stream. It does not change what the client receives, or when.

- **Adaptive selection**: the reward uses first output, and the generation time per output token for answers of 32 tokens or more. The slower of the two ratios sets the penalty. These samples use new counters, so each arm starts again after the upgrade. The reward counts an empty thinking block as first output, because the model has read the prompt by then. The output token count includes thinking, so the generation time must start there too.
- **Affinity**: a conversation leaves its model when that model needs more than 3 times, and more than 2 seconds more, than another eligible model for an answer of 200 tokens. The estimate adds the average first output and the average time per token. If a model has no time per token yet, only the first output counts. The averages live in each instance.

With `firstOutputDeadline: true`, the default is `false`, the router also does these things. The key needs `firstByteTimeout`.

- **Deadline**: `firstByteTimeout` waits for first output, not for the first `data:` line.
- **Hold-back**: the gateway keeps the response headers and events until first output. Then it sends them in order and byte for byte. A deadline that fires while nothing went out tries the next model.
- **Cost**: an attempt that is dropped costs the user nothing. It adds no tokens or cost to limits, budgets or the request log. The provider counters still count the attempt and the failure.
- **Hold limit**: the hold ends 90 seconds after the request started, or at 64 KiB for one attempt. A proxy in front, for example Cloudflare at 100 seconds, would cut a silent request. After the hold ends, the deadline still applies. It ends the stream with a `timeout_error` event, and the gateway cannot try another model.
- **Total duration**: `maxTotalDuration` stops counting against a held stream when the upstream answers, as without the hold.
- **Pings**: the gateway sends no ping of its own while it holds. An early ping would commit the response.
- **Early headers**: a client that needs response headers before the first token must wait up to the hold limit.

Use `firstOutputDeadline` for models that can stall after the first event, when a second model can answer. A model that thinks without showing it sends no output while it thinks. `firstByteTimeout` must then be longer than its thinking time. If it is shorter, the router drops a working request and starts it again on another model.

A stream without output gives no first-output sample. A non-stream request does not change.

The request log adds `firstOutputMs` for each stream with output, on routed and direct requests. `firstByteMs` keeps its meaning, the first byte to the client. With `firstOutputDeadline`, `firstByteMs` of a routed stream is close to `firstOutputMs`. The metrics `llmgateway_upstream_first_output_seconds` and, with `metrics.modelLabel`, `llmgateway_upstream_model_first_output_seconds` have the labels of the TTFB families. They live in memory on each instance and cost Redis nothing. `llmgateway_upstream_ttfb_seconds` does not change.

**Plugin mode**: the gateway reads the upstream stream as it arrives, so the signal and the deadline are correct. Traefik delivers the plugin response in larger blocks, so the client does not see each event at once. The hold-back thus adds little delay there.

With `firstOutputSignal: false`, the reward and the affinity rule use the first byte.

### Sessions

Set `session.enabled: true` to keep a tier pin per conversation. The default is off.

- **Needs v2 or v3**: sessions change live routing only with `classifier: v2` or `v3`. With only `shadowClassifier: v2`, the session changes the shadow rank and never live routing. A router with neither ignores the setting, and the gateway logs a warning.
- **Key**: the conversation key is a SHA-256 of the router, the caller, a client id, and the first 256 bytes of the system prompt. The caller is the user scope, else a digest of the presented API key. The client id is `metadata.user_id`, else `prompt_cache_key`, else the `session.header` header. With none of them, the key uses the system prompt and the whole first user message. The gateway removes the `askStripTags` blocks from that message first.
- **Privacy**: the gateway stores the 32-character digest and a few small numbers. It stores no prompt text.
- **Storage**: with Redis, the value lives at `llmgw:rsess:{router}:{hash}` and expires after `ttlSeconds`. Each turn does one `GET` and renews the expiry with an asynchronous `SET`. When the end of a turn changes the record, the gateway does one more `GET` and one more `SET`, both after the request path. It merges the stored record first, so a turn that ends late does not replace a newer record of another instance. A typical new ask with a 2xx answer thus costs two `GET` and two `SET` commands. If another instance writes between that `GET` and `SET`, Redis loses that write. The instance that made it keeps it in its cache and merges it on its next read. A bounded in-process cache of 4096 sessions sits in front. Without Redis it is the only store, and each instance keeps its own sessions. A Redis error counts as a session miss and never fails a request. A shadow-only router still does the `GET` on each request.
- **Ratchet**: the pin only rises within a conversation. A bad answer pins the next turn one tier above the tier that gave it. An escalation pins the tier that served it. These outcome pins apply to routers with live sessions only.
- **Margin**: with `pinIgnoresMargin`, which is on by default, a turn pins at most the higher of two tiers: the tier of its score without the risk margin, and the tier of its floors and keyword rules. It never pins above the served tier. The uncertain ask itself still gets the higher tier, and its tool loop keeps it. A turn that is not a new ask never lowers the tier of that loop. Regenerate, tool-failure and outcome raises do not change. Set `pinIgnoresMargin: false` to restore the earlier behaviour, which pins the served tier. The new pin is not always lower than the earlier one, because the decay counters of the two can differ.
- **Measured trade of the margin rule**: the test replays 600 generated conversations of older labelled asks, with the layout `0/150/350`. The top tier share of all turns falls from 66.5% to 58.3%, and under-routing rises from 0.1% to 0.8%. The loss is on follow-ups. On a follow-up such as "do it" after a hard ask, under-routing rises from 0.9% to 28.9%, and the top tier share falls from 99.1% to 71.1%. These are shares only, not graded answers.
- **Measured with `askTextTail`**: the two rules move the top share in opposite directions. A test replays 600 generated conversations with `askTextCap: 1024` and the layout `0/150/350`. The table weights long asks at 46%. This is the smallest share of long asks that the live size counts allow. The labels of the asks come from a language model, and nobody graded an answer. A hard follow-up is a follow-up after an ask that needs the top tier.

  | `askTextTail` | `pinIgnoresMargin` | Top share of all turns | Under-routed new asks | Under-routed hard follow-ups |
  | --- | --- | --- | --- | --- |
  | `false` | `false` | 72.3% | 0.5% | 8.6% |
  | `true` | `false` | 75.1% | 0.1% | 0.5% |
  | `false` | `true` | 63.8% | 0.7% | 28.9% |
  | `true` | `true` (default) | 66.6% | 0.1% | 25.7% |

  On conversations made from 39 long asks with the layout `0/300/600`, the default pair under-routes 34.7% of hard follow-ups. Run the test with `ROUTER_JOINT_REPORT=1 go test -v -run JointTailPin .`.
- **Regenerate**: a repeat of the same ask inside `regenWindowSeconds` goes up one tier, with reason `bump`. The repeat counts only after an earlier request for that ask got a 2xx in this session. A retry after a `429`, a 5xx or a timeout does not count. Parallel identical requests do not count while none has an answer. The gateway compares the whole ask and its length.
- **Rolling upgrade**: instances with and without this rule can share Redis. Each decodes the value of the other. They fingerprint an ask differently, so a repeat that moves between versions counts as a new ask.
- **Decay**: after `decayAsks` new asks that classify below the pin, the pin drops one tier.
- **Idle reset**: after `idleResetSeconds` of silence, the session resets.
- **Tool loops**: a turn that carries tool results keeps the tier of the ask that started the loop, with reason `loop`. `toolFailStreak` failing tool results in a row raise the loop one tier, with reason `bump`.
- **Short follow-ups**: a very short follow-up such as "ok do it" starts from the score of the previous ask.
- **Several instances**: when instances share Redis, the newest record wins, so a decay on one instance applies on the others.

### Outcomes

Each request counts once by first attempted tier, routing reason, and outcome.

| Outcome | Meaning |
|---|---|
| `ok` | The first attempted tier served a 2xx. |
| `escalated` | A higher tier served a 2xx. |
| `error` | The final response was not a 2xx. |
| `bad` | The answer was cut for length, came back empty, or broke after the first byte. |
| `slow` | An attempt missed `firstByteTimeout`, whatever the final result. |

A request that took the timeout-fallback attempt counts under the routing reason `fallback`, with outcome `slow`.

`bad` overrides `slow`, and `slow` overrides the other three. **Client leaves**: some clients close a stream after the finish reason and before the last events. When the finish reason reached the client, such a request is a success. It counts as `ok` or by its answer in the outcome metric, session, affinity, `adaptive` reward and calibration. The request log shows `outcome: "ok"` with `clientCanceled: true`. A close before the finish reason stays `canceled`. Billing does not change: it uses the usage that arrived, else the estimates for a cut stream.

`bad` changes routing through live session pins, live calibration, session affinity and the `adaptive` reward.

#### Length cuts

An answer is cut at the client's cap when the completion reaches 90% of that cap or more. `capCutNeutral` picks what such a cut means.

| Case | `capCutNeutral: true` (default) | `false` |
|---|---|---|
| Cut at the client's cap, 512 tokens or more | No evidence | `bad` |
| Cut at the client's cap, under 512 tokens | No evidence | `ok`, and a success sample |
| Cut under 90% of the cap, 512 tokens or more | `bad` | `bad` |
| Cut under 90% of the cap, under 512 tokens | `ok` | `ok` |
| Cut with no client cap | `bad` | `bad` |
| Empty answer | `bad` | `bad` |

No evidence has these effects:

- **Outcome metric**: the request counts as `ok`, or as `escalated` or `slow` when that applies.
- **Bandit**: the attempt adds no reward sample and no first-byte sample.
- **Calibration**: the request adds no sample.
- **Session**: the pin does not rise, and affinity keeps the model. The response cache can store the answer.

The client's cap is `max_completion_tokens` or `max_tokens`. On the chat route, `max_output_tokens` counts too. The Messages route requires `max_tokens`, so each request on it has a cap. The default cap that the gateway adds for an Anthropic provider is not a client cap. A cut without token usage is not proven to be at the cap.

### Calibration

Calibration lowers tier thresholds when a tier gives too many bad answers, so more requests route up. It is off by default.

- **Modes**: `off`, `shadow`, or `live`. `shadow` computes and exports the offsets and never changes routing. `live` routes on `minScore - offset`. `freeze: true` sets every offset to zero.
- **Refresh**: a background job runs every 60 seconds. It reads the last 24 hourly counters of each tier.
- **Raise rule**: take the 95% Wilson lower bound of a tier's bad share. When it exceeds `targetBadPct` over at least `minSamples` requests, the threshold of the next tier up drops by `step` points.
- **Relax rule**: when the upper bound stays under 1% over at least 500 requests, the offset relaxes by 10.
- **New evidence**: an offset moves only after at least `minSamples` new requests arrived since its last move. Each instance tracks this in memory. A restart sets the offsets to zero, and each then takes one step for the counters that already exist.
- **Limits**: an offset stays between `-maxRaise` and `maxLower`. `maxRaise` is 0 by default, so thresholds only drop. `maxLower` plus `maxRaise` must stay below the smallest gap between two `minScore` values. Without an explicit `maxLower`, the gateway lowers the default of 150 to fit tight gaps.
- **Counted requests**: only requests routed by `score` count, and only when the first attempted tier served them or gave a bad answer. Upstream errors, `429` responses, escalations, cache hits, and keyword, floor, session, and loop routes are left out. They measure capacity or a forced tier, not the classifier.
- **Storage**: counters live at `llmgw:router:{router}:cal/{tier}/n` and `cal/{tier}/bad`, with `:hour:{yyyymmddhh}` appended and a 48 hour expiry. They use the shared store of the other router counters, and each instance keeps its own without Redis. The refresh goroutine starts with the first routed request. It stops on `Close` or after 10 minutes without a routed request.

### Model selection

`selection` sets the order of the models inside one tier.

- **`ordered`** (default): try the models in the listed order.
- **`hash`**: start at a model chosen from the request text. This spreads load and keeps the choice stable per prompt.
- **`adaptive`**: order the models with a Thompson-sampling bandit. The bandit only permutes the candidates of one tier. It never adds a candidate, removes one, or moves one to another tier.
- **`balanced`**: start at the model with the fewest requests in flight. This spreads load across the models of one tier.

Balanced details:

- **Count**: the gateway counts the upstream requests in flight for each provider and model. The count includes direct requests for the model, not only routed ones. A slow model holds its requests longer, so it gets fewer new requests.
- **Ties**: models with the same count take turns. Each request that starts at the tier moves the turn by one.
- **Saturation**: with `concurrencyAutodetect` on, a provider at its known limit goes last.
- **Failover**: the other models of the tier stay in the plan in balanced order. The escalation rules do not change.
- **Scope**: `balanced` only permutes the candidates of one tier. It never adds a candidate, removes one, or moves one to another tier.
- **Instances**: each gateway instance keeps its own counts and its own turn. The counts are not shared through Redis.
- **Cost**: the gateway keeps the counts only when a router uses `balanced`.

Adaptive details:

- **Reward**: a bad answer or an upstream error earns 0. A slow attempt that missed `firstByteTimeout` counts as a failure. Any other attempt earns `1 - latencyWeightPct/100 * clamp(ttfb / tierAverage - 1, 0, 1)`. A client cancel or an upstream `400` is not counted. With `firstOutputSignal`, `ttfb` is the time to [first output](#first-output).
- **Order**: each candidate draws a score from a normal approximation of Beta(2+a, 1+n-a). Here a is the reward sum and n the attempt count over the last `windowHours` hourly buckets. The optimistic prior means a new candidate gets tried.
- **Load**: with `concurrencyAutodetect` on, the score drops by `0.5 * utilisation^2` of the candidate's provider. A provider at its known limit goes last.
- **Explore**: with probability `explorePct` percent, a random unsaturated candidate goes first.
- **Storage**: counters live at `llmgw:router:{router}:bd/{tier}/{candidateHash}/a` and `/n`, with `:hour:{yyyymmddhh}` appended, a 12 hour expiry, and rewards in thousandths. The window refreshes every 60 seconds with the calibration job. A router keeps at most 256 candidates. Each instance keeps its own counters without Redis.
- **Warning**: the `adaptive` settings have no effect with another selection, and the gateway logs a warning.

#### Loop affinity

A provider keeps a prompt cache for each conversation. A new draw on each request can move a tool loop to another provider, which has no cache. With `adaptive.loopAffinity: true` (the default), the model that answered last goes first. The other candidates keep the bandit order behind it, so failover works as before.

- **Scope**: affinity covers each request that continues a conversation in the same tier. This includes tool steps and new asks.
- **Exploration**: the bandit chooses freely on the first request of a conversation in a tier. It also chooses freely after a failure or an idle reset. An `explorePct` pick does not move a conversation with affinity.
- **Release**: the gateway does not keep a model whose provider is saturated, or whose provider or model breaker is open. A failed model loses the affinity to the model that answered. A client cancel does not change it.
- **Requirements**: the router needs a live session, which is classifier `v2` or `v3` with `session.enabled: true`. A router with `models` keeps no session, so affinity has no effect there.
- **Storage**: the session record holds a hash of the tier and the model. Redis shares it between instances. Two instances that write in the same second can each keep their own value for one request.
- **Upgrade**: older releases ignore the hash. A request that an older instance serves can remove it.
- **Off**: `adaptive.loopAffinity: false` draws a new order on each request.

### Routers with models

A router with `models` in place of `tiers` is a load balancer. It has no tiers and no classifier. Every request goes to one of the listed models.

```yaml
smartRouters:
  embed:
    models: ["uni/bge-m3", "gx10/bge-m3"]
  smartrouter/general:
    selection: balanced
    tiers:
      - name: mid
        minScore: 0
        models: ["uni/qwen", "gx10/qwen"]
      - name: top
        minScore: 600
        models: ["uni/deepseek", "gx10/deepseek"]
```

The example shows both forms. `embed` balances every request across two providers. `smartrouter/general` classifies each request and balances inside the chosen tier.

- **Selection**: the default is `balanced`. `ordered` and `adaptive` also work. The gateway refuses `hash`, because `hash` needs the classifier text.
- **Embeddings and rerank**: a router with `models` serves `POST /v1/embeddings`, `POST /v1/rerank`, `POST /v1/chat/completions` and `POST /v1/messages`. A router with `tiers` answers `400` on `/v1/embeddings` and `/v1/rerank`.
- **Failover**: a retryable failure moves to the next model of the list, up to `maxAttempts`.
- **Allowed keys**: `models`, `selection`, `adaptive`, `maxAttempts`, `firstByteTimeout` and `contextEscalation`.
- **Refused keys**: every key that needs tiers or the classifier. The gateway refuses the config when one is set: `keywordRules`, `defaultTier`, `toolsMinTier`, `weights`, `shadowWeights`, `classifier`, `shadowClassifier`, `riskZ`, `intentTiers`, `session`, `decision`, `calibration`, `downgradeBand`, `sizeBonus`, `reasoningHints` (either value), `relaxMarkerFloor: true`, nonempty `askStripTags`, `maxTokensHints` (either value), nonzero `askTextCap`, `askTextTail` (either value), `toolFailAnchored` (either value), `mathStrict: true`, `saturationDowngrade` and `timeoutFallback`.
- **Reporting**: the tier name is `pool` in `X-Llmgw-Router-Tier`, the metrics and the admin view. The routing reason is `default`.
- **Context check**: the gateway does not estimate the size of an embeddings `input`, so `contextEscalation` skips no model for an embeddings request.

### Saturation downgrade

Set `saturationDowngrade: true` to start a request one tier below its classified tier when the classified tier has no free capacity. The tier counts as saturated when every usable candidate has a known concurrency limit and has reached it. The limit comes from `maxConcurrency` or `concurrencyAutodetect`. Without them, nothing is saturated. A request moves down only when all of these hold:

- **Reason**: the tier came from the score alone. A keyword, a floor, the default tier, a session pin, a tool loop, or a bump never moves down.
- **Floors**: the lower tier is not below any floor or keyword tier of the request.
- **Band**: the score is less than the tier threshold plus `downgradeBand`. A score deep inside the tier stays.
- **Fit**: the lower tier has a candidate that fits the context window, vision, and cost checks.

The request moves down at most one tier. The higher tiers stay in the plan, so a failure still escalates up. The response carries `X-Llmgw-Router-Downgraded` with the classified tier name while the lower tier serves it. The request counts with reason `saturated`, and the admin view lists the count as `downgraded`.

### Escalation and first-byte timeout

- **Escalation**: on a retryable failure, the gateway tries the next model in the same tier, then the first model of the next tier. It never moves down, except `saturationDowngrade` at the start and the one extra `timeoutFallback` attempt. It stops after `maxAttempts` upstream attempts. When a higher tier has a usable model, the plan keeps one attempt for it, so same-tier failover cannot use every attempt. Escalation works with `failover` off. Once the gateway sends the first response byte, it cannot escalate.
- **Client errors**: an upstream `400` does not escalate, because the request is invalid. The exception is a context overflow. Before the first response byte, a `400` body can name an overflow: `context_length_exceeded`, "maximum context length", "prompt is too long", "context window", "is longer than the model's", or "too many tokens". The router then moves to the next candidate and counts an escalation. Direct model requests never do this.
- **Limits**: a routed request passes admission, pacing, and the rate-limit headers once, before the router plans its attempts. Escalation and timeout-fallback attempts count no extra request. The token pre-charge settles once, and only attempts that report usage add tokens. See [Group, member and user limits](#group-member-and-user-limits).
- **`firstByteTimeout`**: set a Go duration of at least `1s`, such as `40s`, to escalate when an upstream starts too slowly. It is off by default.
  - **Scope**: the deadline applies to each upstream attempt of the router, and only to requests sent to the router name. A direct model request has no deadline.
  - **First byte**: for a non-stream request, the first byte is the first byte of the response body. For a stream, it is the first SSE `data:` event. Response headers and SSE comment lines such as keep-alive pings do not count.
  - **On a miss**: the gateway cancels that attempt, never the client request, and tries the next candidate under the normal escalation rules. A slow attempt counts as a failed attempt for health tracking. After the first byte arrives, the deadline is over.
  - **Provider limit**: the value must not exceed the `requestTimeout` of a provider that a tier model names. The gateway refuses the config otherwise.
  - **CDN limits**: a CDN or proxy in front of the gateway can cut a request first. Cloudflare closes at about 100 seconds with HTTP `524`. Each attempt can take up to `firstByteTimeout`, so keep `firstByteTimeout` times `maxAttempts` below that limit.
  - **No candidate starts**: when the last candidate also misses the deadline, the gateway answers `504`, unless `timeoutFallback` adds one more attempt. The error type is `timeout_error` and the message is "the router's models did not start responding in time". The body uses the OpenAI error shape on `/v1/chat/completions` and the Anthropic shape on `/v1/messages`.

### Timeout fallback

Set `timeoutFallback: true` to answer a request that every candidate was too slow for, instead of the `504`. It is off by default. The key follows `saturationDowngrade` and `contextEscalation`: a camelCase switch named for what it does. The gateway refuses the config without `firstByteTimeout` or with fewer than two tiers.

The plan still only goes upward. This is the one exception to "never moves down", next to `saturationDowngrade`. The extra attempt happens only when all of these hold:

- **Slow**: every candidate in the plan has been tried and at least one of them missed `firstByteTimeout`.
- **Retryable**: the last failure still allows a retry. A `400` client error, or any other non-timeout failure as the last result, ends the request as before.
- **Nothing sent**: no byte has reached the client, and the client is still connected.
- **Room below**: some tier below the first attempted tier has a usable candidate.

The gateway picks the highest tier below the first attempted tier, and goes lower only when that tier has no usable candidate. Inside the tier it takes the first usable candidate in the normal order. Access, vision, cost-budget and context-fit checks apply as usual, so a model that is too small for the prompt or denied to the caller is never used. With `contextEscalation: false` the context check is off, as everywhere else.

- **Floors and pins**: the extra attempt can go below a keyword, reasoning or tools floor and below a session pin. The alternative is an error. Nothing else about the floors changes.
- **Deadline**: the extra attempt keeps `firstByteTimeout`. If it also fails, the request ends with the existing error: `504` for a slow attempt, the upstream error otherwise. There is never a second extra attempt.
- **`maxAttempts`**: the extra attempt can exceed `maxAttempts` by exactly one. The plan holds at most `maxAttempts + 1` attempts, and only on a router with `timeoutFallback`.
- **Reporting**: the response carries `X-Llmgw-Router-Downgraded` with the first attempted tier, and `X-Llmgw-Router-Tier` with the serving tier. The request counts with reason `fallback` and outcome `slow`. The admin router row shows `timeoutFallback` and the count as `fellBack`. The events feed records a rate-gated `router_timeout_fallback` event, with its own 30-second gate. The attempt is not counted as an escalation.
- **Sessions**: a fallback never raises the session pin, even when the lower tier gives a bad answer. The next turn plans normally.
- **Learning**: calibration does not count the request. The bandit records the slow attempts as failures, as without the flag.
- **Cloudflare and CDNs**: the extra attempt adds one more `firstByteTimeout` to the worst case. Keep `firstByteTimeout` times `(maxAttempts + 1)` below the CDN limit, about 100 seconds for Cloudflare, or the CDN answers `524` first.

### Context windows

- **Escalation**: with `contextEscalation` on (the default), the gateway skips a model when the estimated prompt plus the requested output exceeds 90% of its known context window. The requested output is `max_completion_tokens`, then `max_tokens` on chat, and `max_tokens` on `/v1/messages`. It counts as 0 when absent.
- **Estimate**: the prompt estimate counts one token per four bytes of these inputs: message text, the system prompt, the `tools` schema, OpenAI `tool_calls` arguments, and Anthropic `tool_use` input. Each image adds 1000 tokens. Very large structured payloads count as a lower bound.
- **Learned ratio**: after 50 served requests with provider-reported usage, the gateway learns bytes per token for each upstream model. The ratio stays between 1.5 and 6.0 and lives in memory on each instance.
- **No fit**: when the check would skip every target, the gateway uses the model with the largest known window instead of returning `404`.
- **Vision**: a request with an image skips models whose resolved vision flag is `false`: from `modelMeta`, else from discovery. A target that is a model alias uses the alias's own `modelMeta` entry first, as `GET /v1/models` does. This also applies to its `contextTokens`.
- **Advertised window**: `GET /v1/models` lists a router when the group may use its name and at least one target. With `contextEscalation` on, the entry advertises the largest known window of all targets in `context_window`, `context_length`, `max_model_len`, and `max_context_length`. With `contextEscalation: false`, it advertises the smallest known window. Targets with an unknown window do not count. When no target has a known window, the fields are omitted.
- **Override**: a `modelMeta` entry keyed by the router name replaces the value. It needs `contextTokens` above zero. The gateway logs a one-time warning when the override exceeds the largest known target window.

### Access and response headers

- **Access**: a group needs access to the router name and to each target model it can reach. The gateway skips targets the group may not use. When the group may use none, the request returns `403`.
- **Validation**: at construction, a router needs at least one tier. A keyword rule, `defaultTier`, `toolsMinTier`, and `intentTiers` must name real tiers.

| Header | Value |
|---|---|
| `X-Llmgw-Routed-Model` | Canonical `provider/model` id that served the request. |
| `X-Llmgw-Router-Tier` | Name of the serving tier. |
| `X-Llmgw-Router-Reason` | Routing reason. Sent by every router with `tiers`. A router with `models` sends none. Earlier releases sent it only with live sessions. No key restores that. |
| `X-Llmgw-Router-Score` | Score of the ask before the risk margin, 0 to 1000. Sent by every router with `tiers`. A request with no scored ask reports `0`. |
| `X-Llmgw-Router-Downgraded` | Classified tier name, when saturation moved the request down and the lower tier serves it. |

The response body keeps the real model that served the request.

### Observability

- **Metrics**: `llmgateway_router_requests_total{router,tier,reason}` counts each request once. `llmgateway_router_escalations_total{router,from_tier,to_tier}` counts each move to a higher tier. Same-tier failover does not count. `llmgateway_router_outcomes_total{router,tier,reason,outcome}` counts the finished requests by outcome. `llmgateway_router_calibration_delta{router,tier,mode}` is a gauge of the calibration offsets. Labels come only from configured names.
- **Events**: the admin events feed records a `router_escalation` event on a cross-tier escalation or when a router exhausts its attempts. A rate gate allows one event per 30 seconds on each instance. The next event reports how many it suppressed. The event names the slow model after a first-byte miss.
- **Admin API**: `GET /admin/api/overview` and `GET /admin/api/catalog` list routers. Each router row shows its tiers, keyword rules, `selection`, `classifier`, `shadowClassifier`, `riskZ`, `toolsMinTier`, `firstByteTimeout`, `maxAttempts`, `saturationDowngrade`, `downgradeBand`, `downgraded`, `timeoutFallback`, and `fellBack`. It also shows `calibration` (mode and offset per tier), the `adaptive` settings, the effective `maxTokensHints` value, `askTextTail`, `toolFailAnchored`, `capCutNeutral`, `firstOutputSignal`, `firstOutputDeadline`, `pinIgnoresMargin` when the router keeps sessions, `targetTopShare` when set, `askTextCap` when nonzero, and `mathStrict` when enabled.
- **Admin stats**: each row has `stats` with request counts per tier and reason, escalations, the two shadow matrices (`shadow` and `shadowAsks`), and the outcome counts. `stats.scope` is `shared` when the counters come from Redis, summed over all instances this month. It is `instance` when they come from this process since start.
- **Admin UI**: the Smart routers page lists the routers and reads the counters again every 15 seconds while it is visible. It shows the time of the data and has a Refresh button. The panel of a router shows the tiers, both shadow matrices, the outcomes, and `firstByteTimeout` when set. Each tier shows its configured `minScore` and, when calibration is on, the offset and the mode. The panel builds a snippet for that router. The snippet starts from the running config and keeps the keys that the form does not edit. The Config page has a Smart router helper that builds a snippet for a new router.

### Evaluation harness

The classifier ships with fixture sets and gates in Go tests. Run them with `go test -run 'Router|ScoreV2' ./...`.

A language model wrote the asks and the labels. Nobody graded a model answer. The gates show that v2 keeps its results on asks that it was tuned on. They do not show the quality of routing on your traffic. On asks outside its tuning sets, v2 under-routes much more:

| Set | Asks | Seen | v2 under / over, layout `0/150/350` |
| --- | --- | --- | --- |
| `tools/router-train/data` | 640 | yes, by v3 training | 32.7% / 15.3% |
| `router_fixtures_holdout4` | 240 | yes | 32.1% / 11.7% |

v3 against v2, with the same number of asks in each tier, is in `tools/router-train/README.md`.

- **Fixtures**: each file under `testdata/router_fixtures*/` holds a JSON array of requests with an expected tier range. A fixture has `id`, `group`, `lang`, `intent`, `wire` (`openai` or `anthropic`), `request`, `minTier`, `maxTier`, `notes`, and an optional `session`.
- **Sets**: `router_fixtures` is the main set. `router_fixtures_dev` holds the dev set. `router_fixtures_holdout2` and `router_fixtures_holdout3` are former blind holdouts, now training sets. `router_fixtures_holdout4` is a seen set. It has no gate, and nobody tunes on it.
- **Gates**: `TestRouterFixturesGate`, `TestRouterDevGate`, `TestRouterHoldout2Gate`, and `TestRouterHoldout3Gate` run v2 on two layouts, `deployed` (tiers at 0, 150, 350) and `wide` (0, 300, 600). Each gate allows at most 2% under-routes and 25% over-routes overall. The `toolloop` and `nonenglish` groups allow no under-route. v1 results print without a gate.
- **Pins**: `TestRouterFixturesV1Unchanged` pins v1 output against `testdata/router_v1_golden.json`. `TestScoreV2NeverBelowV1Fixtures` checks that v2 never scores below the v1 signals.
- **Interpreter speed**: `make yaegi-bench` times v2 decisions with the default shadow under Yaegi, as Traefik loads the plugin. It fails below 2000 decisions per second. To time another set, run `cd tools/yaegi-bench && GOWORK=off go run . -fixtures testdata/router_fixtures_dev ../..`.
- **Add a blind holdout**: write the fixtures in a new `testdata/router_fixtures_holdoutN/` directory before you read any classifier output for them. Add a glob constant and a gate test next to `TestRouterHoldout3Gate`. Run it once. A pass is the honest result. After you tune the classifier on a failure, treat the set as a training set and write a fresh holdout for the next change.

### Rollout order

This order changes one thing at a time and keeps a way back at each step.

1. Define the tiers with the default classifier. Check the admin tier counts.
2. Add `shadowClassifier: v2`. Read the agreement matrix and the outcome table for a few days. A v1 router has no `shadowAsks` matrix. A v2 router then shadows v3 by default.
3. Switch to `classifier: v2`. Set `riskZ` and `intentTiers` only if the counts call for it.
4. Add `session.enabled: true`. Use Redis so several instances share sessions.
5. Add `calibration: {mode: shadow}`. Read the offsets, then move to `live` if they look right.
6. Add `selection: adaptive` when a tier has several models.
7. Add `saturationDowngrade: true` when you set concurrency limits.
8. Add `firstByteTimeout` last. Check it against `requestTimeout` and the CDN limit.

### Limitations

- The marker lists are English only.
- The classifier uses heuristics. It has no LLM classifier.
- Routers serve `POST /v1/chat/completions` and `POST /v1/messages` only.
- Embeddings requests to a router return `400`. Request an embedding model directly.
- Image and audio endpoints return `404` for a router name. Native passthrough routes do not support routers.

## Model metadata

Per-model context window and per-token cost, resolved for display —
`GET /v1/models` and the admin dashboard show what an operator or client
actually knows about a model, without inventing a number nobody
configured or reported. `modelMeta` (config overrides) is a **separate**
config surface from `pricing` (request-cost accounting, see
[`ModelPricing`](#modelpricing)), with one exception: a `modelMeta` entry
marked `free: true` also drives billing itself (`unifiedCostMicros`) —
that request's cost is `0` and treated as known, never a real price the
model's bare id happens to share with the built-in LiteLLM-synced table.
Every other `modelMeta` field (context window, cost overrides that are
not `free: true`) affects only display, never billing. Where billing
does look at price, precedence is: `free: true` (`0`, wins outright) →
`pricing` overrides → the built-in table.

Context and cost each resolve through their own layer stack
(`modelmeta.go`'s `resolveModelMeta`), most specific first:

1. **Context**: a `modelMeta` config override → a provider's own
   discovery-captured context (`metadataPath`, below) → the built-in
   table → unknown.
2. **Cost**: a `modelMeta` config override (or its `free: true`) → a
   `":free"`-suffixed model id (see the free-tier note below) → the
   built-in table → unknown.

A field genuinely unknown at every layer stays unknown — never invented
— and is omitted from `GET /v1/models`, not sent as a misleading zero.

```yaml
http:
  middlewares:
    llmgateway:
      plugin:
        llmgateway:
          # ... providers, groups, users unchanged ...
          modelMeta:
            # Exact "provider/model" key.
            "uni/deepseek-v4-flash-0731":
              contextTokens: 524288
              free: true
            # Bare model id — applies wherever that bare id resolves.
            "ornith-397b/qwen3.6-27b/btl-4":
              contextTokens: 262144
              free: true
```

- **Alias inheritance**: a [model alias](#model-aliases) inherits its
  target's fully resolved metadata, unless the alias id itself has its
  own `modelMeta` entry — that entry's fields win, independently per
  field (setting only `contextTokens` on the alias still inherits the
  target's cost).
- **Free-tier naming convention**: a model id ending in `:free` (a real
  provider naming convention some upstreams use for their own free-tier
  models) resolves to a known, zero cost even with no `modelMeta` entry
  and no built-in table row for that exact id — ranked above the
  built-in table, below an explicit `modelMeta` override. Context is
  unaffected by this rule; it still resolves through the normal layers
  above.

### Discovery-captured context (`metadataPath`)

Set `metadataPath` on an `openai`-type provider to fetch a second
endpoint alongside `discovery`, one that reports per-model context
length — LM Studio's own, non-OpenAI-compatible endpoint is the
supported shape:

```yaml
providers:
  macstudio:
    type: openai
    baseUrl: "http://macstudio.local:1234"
    discovery: true
    metadataPath: "/api/v0/models"
```

The response's context fields rank `loaded_context_length`, then
`max_context_length`, then `max_model_len` (vLLM and TensorFold report
only the last, so a plain `/v1/models` works as `metadataPath`).
The same response can carry a vision flag per model, in one of two
dialects. Open WebUI's `info.meta.capabilities.vision` wins. Otherwise a
non-empty `architecture.input_modalities` list (OpenRouter, llama.cpp)
means vision when it names `image`. A field in another shape is ignored
and does not fail the fetch. vLLM, TensorFold and TEI send neither field,
so set `modelMeta.<model>.vision` for their vision models.

`loaded_context_length` is preferred when present — it reflects the context
actually usable right now, which an operator can configure smaller than
the model's own maximum under VRAM-constrained runtime settings. This
means the reported context window can **change** across a discovery
refresh (a model reloaded with a different context setting reports a
different value) — it is not a fixed, one-time fact the way the built-in
table's numbers are. A failed or absent metadata fetch is always
non-fatal: no metadata is captured for that refresh, and `discovery`
itself is unaffected.

### Built-in table

`pricing_data_gen.go` is a generated, checked-in table synced from
[LiteLLM's own pricing
data](https://github.com/BerriAI/litellm/blob/main/model_prices_and_context_window.json),
pruned to the provider types this gateway can meaningfully match
(`openai`, `anthropic`, `deepseek`, `xai`, `minimax`, `cerebras`,
`dashscope`, `moonshot`) and to chat/embedding models only — the full
upstream table is over 3,000 entries, most of them for providers this
gateway has no adapter for.

Run `make pricing-sync` to regenerate it against the current upstream
data. This fetches over the network and writes `pricing_data_gen.go` at
build time only — the running plugin never fetches anything itself. The
generated file's header records a content digest of the fetched bytes,
not a date, so a re-run against unchanged upstream data reproduces an
identical file with nothing to review.

### `GET /v1/models` extension fields

OpenAI-compat-safe extra fields on each model object, present only when
known:

```json
{
  "id": "openai/gpt-5",
  "object": "model",
  "owned_by": "openai",
  "context_window": 400000,
  "context_length": 400000,
  "max_model_len": 400000,
  "max_context_length": 400000,
  "pricing": {"input_per_mtok_usd": 1.25, "output_per_mtok_usd": 10},
  "architecture": {"input_modalities": ["text", "image"]},
  "info": {"meta": {"capabilities": {"vision": true}}}
}
```

- `context_window`, `context_length`, `max_model_len`,
  `max_context_length` — the same integer token count under all four
  dialect spellings, omitted together when unknown. OpenAI's own schema
  has no context field, so each client reads whichever vendor dialect it
  was built against: `context_length` is the OpenRouter spelling,
  `max_model_len` the vLLM one, `max_context_length` the LM Studio one.
  A client whose dialect is missing does not ask — it silently
  substitutes its own default (128k is a common one), so all four are
  emitted. A downstream gateway whose provider sets
  `metadataPath: "/v1/models"` against this gateway reads
  `max_context_length`. The value follows the normal resolution
  (`modelMeta`, then discovery, then the built-in table) for plain ids,
  `provider/model` ids, aliases and smart router models.
- `pricing` — `{input_per_mtok_usd, output_per_mtok_usd}`, both floats
  in USD per 1,000,000 tokens. Omitted when unknown; present with `0`
  values for an explicitly free model — a known zero, not an absent
  field.
- `architecture.input_modalities` and `info.meta.capabilities.vision` —
  the resolved vision flag (`modelMeta.vision`, then discovery), in two
  dialects, omitted together when unknown. Open WebUI copies `info` into
  its model record and enables image upload from it. A saved Open WebUI
  model entry or `DEFAULT_MODEL_METADATA` still overrides it on the Open
  WebUI side. A downstream gateway reads either field through its
  `metadataPath`, so a flag set on one gateway reaches the next one.

The admin dashboard's `GET /admin/api/overview` exposes the identical
resolved values per provider (`providers[].modelMeta`, keyed by upstream
model id) and per alias (`aliases[].modelMeta`) — see
[Admin](#admin).

## Limits and accounting

- Counters use **fixed windows**, keyed by UTC calendar boundaries (the
  minute, the day, the month) — not a sliding window. Requests-per-minute
  and requests-per-day counters increment **before** evaluation, so every
  request counts toward its scopes' rate tracking even if it is ultimately
  refused by a different scope's limit.
- Token and cost budgets are checked against the value **already
  accumulated** from prior requests, before this request's own usage is
  known (usage only arrives after the upstream call completes). A request
  that would start already over budget is refused; a request that starts
  under budget but pushes the scope over it is still allowed to complete.
  Requests in flight at the same time all pass the check, so the overshoot
  is bounded by the number of concurrent requests times the largest single
  request cost. It is not an exactly-enforced cap.
- **Accounting** parses usage from the provider's own response: OpenAI-type
  `usage`, Anthropic `usage` (from `message_start`/`message_delta`), Gemini
  `usageMetadata`. When a **non-streaming** unified-route response reports
  no usage at all, the gateway falls back to a rough estimate —
  `ceil(request-body-bytes / 4)` counted as prompt tokens, no completion
  estimate — and marks it `estimated`. For this non-streaming
  fallback the estimate lands entirely in the `tokin` counter below. A **streaming** unified-route response that ends
  cleanly with no usage is logged and the request itself is still counted,
  but no token estimate is applied. A streaming response that fails or is
  cancelled after output reached the client, and reports no completion
  usage, records an estimated `tokout` of `ceil(forwarded-output-bytes / 4)`
  on openai-type and anthropic-type providers (a gemini-type stream has no estimate)
  (openai-type: every string value in the delta except `role`, `id`, `type`, `name` and
  audio `data`, counting escaped text at its decoded length and mirrored
  reasoning text once; when none is counted, one token per forwarded output chunk;
  anthropic-type: text, thinking and partial tool JSON only)
  and is marked `estimated`.
- **A client that leaves before the reply still pays for the prompt.** The
  gateway records `ceil(request-body-bytes / 4)` prompt tokens, marked
  `estimated`. All these conditions apply:
  - The gateway sent the whole request to the upstream.
  - The upstream did not answer with a status outside `2xx`.
  - The client got no reply.

  This applies to chat, `/v1/messages`, embeddings and rerank. On native
  passthrough it applies only to a `POST` for generation, embeddings or
  rerank. A connection failure or a gateway deadline records no tokens here.
- **Tokens are tracked in two directions**: every prompt token increments
  a `tokin` counter, every completion token a separate `tokout` counter —
  the same split the admin usage API and usage-history API both expose
  (see [Admin](#admin)). `tokensPerDay`/`tokensPerMonth` limits are
  unchanged by this: they still enforce one TOTAL budget, read as
  `tokin + tokout` in a single batched store read at evaluation time. A
  violation message still says "tokens", regardless of which direction
  pushed the scope over.
- **A synthetic total scope** (`kind: "total"`, `id: "all"`) is counted
  alongside every request's own user/group scopes on every metered route
  (unified chat/embeddings, the media endpoints, native passthrough, the
  per-server MCP/A2A proxy, and the federated `/mcp` endpoint) — the sum
  of all LLM traffic combined. It carries no
  limit and is never evaluated: no configuration can throttle it. The
  admin usage API's `total` row and every `scope=total` usage-history
  query read this scope.
- **An hour window** (`req`/`tokin`/`tokout`/`cost`, UTC calendar hour)
  is counted alongside minute/day/month on every metered route, purely
  for charting — no `LimitsConfig` field ever names it, so it is never
  evaluated against a limit. It is the finest granularity the usage-
  history API (below) can query.
- Cost is `tokens × price`, computed in integer **micro-USD**
  (1,000,000ths of a dollar) throughout to avoid float drift. Price
  resolves in order: a configured `pricing` override, then the curated
  built-in table (`pricing.go`'s `builtinPricing`), then a larger
  generated table synced from LiteLLM's own published pricing
  (`pricing_data_gen.go`) — the first of the three that knows the model
  wins. Every `pricing` override is validated at construction: a negative,
  `NaN`, or `±Inf` rate is a construction error, not a value that
  silently defeats a `costPerDayUSD`/`costPerMonthUSD` budget later. An
  unpriced model (none of the three layers knows it) costs 0 and logs a
  once-per-model warning (capped at 128 distinct unpriced model names per
  process lifetime, then one summary warning) — see
  `allowUnpricedWithCostBudget` (`Config` table above) to refuse such a
  request outright instead. The curated table is **approximate** — list
  prices as each provider published them, recorded 2026-08, and not kept
  in sync automatically. Set `pricing` overrides for billing-grade
  accuracy.
- **Storage**: `redis` configured wires a hand-rolled, stdlib-only RESP2
  client (`resp.go`) — no `go-redis`, which is not Yaegi-interpretable —
  against Redis, Valkey, or Dragonfly. Every counter write (`checkAndCount`,
  `account`) goes through ONE pipelined round trip for the whole request,
  regardless of how many user/group/total counters it touches (perf
  review, 2026-08-21) — a 3-scope request previously paid up to 9 (request
  counting) or 27 (usage accounting) separate round trips. Semantics are
  deliberately **at-least-once, never under-counting**: a lost reply after
  the server already applied the pipeline can cause a resend that
  over-counts every counter in it by its own delta. This is a
  fail-*safe* trade-off (more restrictive than reality), never a
  fail-*open* one.
- **Fallback** (no `redis` configured, or a Redis error with
  `failOpen: true`): counters live in an in-process map — correct for one
  Traefik replica, only approximate across several, since each replica
  counts independently. Exact limits across multiple Traefik replicas
  require the shared Redis. **Enforcement stays correct on the fallback at
  every window**, including `tokensPerMonth`/`costPerMonthUSD`: a
  window's counter always outlives its own natural length
  (`enforceTTLFor`, limits.go), so a month budget is still a true
  calendar-month budget, never a rolling one, whether Redis is configured
  or not.
- **Usage-history charting is more limited on the fallback**, and the
  limit differs by window (`memoryStoreMaxTTL`'s 48h ceiling only binds
  where a window's own `enforceTTLFor` floor sits under it — limits.go):
  `hour` charts its full default span (48 buckets fit inside the 48h
  ceiling); `day` only shows its most recent ~2-3 buckets out of the 35
  a request can ask for (a day bucket's own key also sits under the
  ceiling, so it expires long before a 35-day span would need it); `month`
  charts its CURRENT bucket in full (a month's own floor, ~32 days, wins
  over the ceiling — the in-progress month's key outlives the whole
  month), but not any earlier one, since each past month's key already
  expired ~32 days after its own creation. Redis applies the real
  hour/day/month retention TTLs directly (no ceiling), so a Redis-backed
  deployment charts the full span every window supports.
- **Retention** (Redis counter key TTL, distinct from a window's own
  length): a minute key lives 2 minutes, an hour key 48 hours, a day key
  35 days, a month key 400 days — long enough for the usage-history API's
  largest span (48 hourly / 35 daily / 13 monthly buckets) to always find
  a live key, not just long enough to survive that bucket's own single
  rollover. **Migration**: none — a deployed process's old, unsplit `tok`
  counter keys simply expire on their existing TTL and are never read
  again; nothing needs backfilling.
- **Provider/model success rates** (`limits.go`): a separate counter
  family from request/token/cost accounting above, tracking upstream
  HEALTH rather than usage — `llmgw:prov:{provider}:attempt:{window}:
  {bucket}` and `llmgw:prov:{provider}:fail:{window}:{bucket}` per
  provider, `llmgw:provmodel:{provider}/{model}:attempt:{window}:{bucket}`
  and the `fail` counterpart per `(provider, model)` pair. `window` is
  `min` (2-minute TTL) or `day` (35-day TTL) only — no `hour` or `month`:
  provider health is a now-and-today question, not a billing one. Every
  upstream HTTP attempt increments `attempt`; only a provider-fault
  outcome increments `fail` — the SAME transient classification [Retry](
  #retry)'s own retry decision uses (connection error, HTTP 429, HTTP
  5xx), **plus one addition this counter family alone applies**: a
  request that hit the gateway's own configured deadline
  (`context.DeadlineExceeded`) also counts as a failure here, even though
  retry itself never retries a deadline it already knows has passed. A
  request the CLIENT canceled (`context.Canceled`) still counts as an
  attempt only, from both — not the provider's fault either way. A
  non-429 4xx (the provider answered, just didn't like the request) is
  never a failure. Retried attempts are all counted individually: a
  request retried twice before succeeding writes three attempts here (two
  failures, one success), not one. The admin overview API (see
  [Admin](#admin)) is the only reader; the write itself runs off the
  request's own goroutine (fire-and-forget — this is telemetry, and
  nothing in the request path waits on or gates against it), so it never
  adds latency to a response, streaming included. That goroutine is
  bounded (64 in flight per process) and lossy under sustained pressure:
  a write that cannot start immediately is dropped, not queued — a
  deliberate trade-off against an unbounded goroutine pile-up if the
  configured store ever goes slow without going fully down. Enforcement
  (request/token/cost limits) never goes through this path at all.
- **Native passthrough accounts provider-level only, never per-model.**
  `POST /{provider}/...` has no resolved model at request time — the
  upstream model, if any, only appears in the response body, read after
  the attempt has already resolved — so it never writes a `provmodel`
  counter, only the provider-level ones above.
- **Native passthrough usage accounting covers streaming too.** A
  streamed (SSE) passthrough response is parsed for usage the same as a
  non-streaming one: the OpenAI-shaped `usage` object (chat sends it only
  when the client sets `stream_options.include_usage`), Anthropic's
  `message_start`/`message_delta` events, or Gemini's `usageMetadata`.
  The gateway reads usage from each event as it passes. For an event above
  4MiB, it reads only the last 64KiB or more of that event. It does the same
  when the shared accounting memory is full.
- **A passthrough stream without usage gets an estimate.** The prompt
  estimate is `ceil(request-bytes / 4)`. A `2xx` stream with `data:` events
  but no completion usage also gets a completion estimate. For an Anthropic
  stream that ends before `message_delta`, the estimate is one token for each
  4 bytes of delta text. Otherwise it is one token for each `data:` event.
  The completion estimate has a limit of 1048576. These figures are marked
  `estimated` and count toward `tokout` and each token budget.
- **Native passthrough meters three usage shapes only.** A non-streaming
  JSON reply over 4MiB is billed the usage it reports when the usage
  object lies in the first 4MiB or the last 64KiB of the body (the last
  top-level `usage` object wins; `usageMetadata` for Gemini, where an array
  reply uses its last element with usage). Otherwise it is billed a
  request-size prompt estimate and no completion, because a size-based
  completion estimate would charge a large image reply about a million
  phantom tokens. A JSON reply that the client cuts short before its
  usage arrives is billed the same prompt estimate. Gemini thinking tokens (`thoughtsTokenCount`) count as
  completion. The gateway reads OpenAI, Anthropic and Gemini usage in
  JSON or SSE only. Other shapes are not metered: other usage field
  names, Ollama-native replies, NDJSON streams, other content types, and
  asynchronous jobs. A `POST` that creates a batch gets **402** for a caller with a token or cost limit. This covers a path that ends in `/batches` (OpenAI, `/messages/batches`), `:batchGenerateContent` or `:asyncBatchEmbedContent`, in any spelling, also with `allowUnpricedWithCostBudget`. `GET` and cancel calls still pass. A caller without such a limit can create batches, and the gateway does not meter them. The gateway does not check other job APIs, such as fine-tuning or video generation. A Gemini request whose model is in
  the URL is not gated by the cost check either. The same applies to a
  binary `Content-Type` request body on a path that is not billed by token.
  Keep such endpoints out of `passthroughPaths`.
- **Native passthrough request bodies are capped at 32MiB**
  (`maxPassthroughBytes`, `routes_passthrough.go`) — generous enough for
  a multimodal payload the unified routes' own narrower caps do not need
  to accommodate. A request whose declared `Content-Length` already
  exceeds the cap is rejected with **413** before any upstream call is
  built; a body with no declared length (chunked transfer) is caught
  mid-copy instead and also answers **413**, never a
  silently truncated body forwarded upstream.
- **`allowUnpricedWithCostBudget` also applies to native passthrough.**
  When a caller's user or group has a cost budget configured and the
  model — read the same way [Native passthrough model
  authorization](#native-passthrough-model-authorization) reads it, from
  the path or the request body — has no known price, the request is refused with
  **402** exactly like the unified routes, unless
  `allowUnpricedWithCostBudget` is set.

### Body-admission limit

Two MCP routes use the same slots and the same limit for each user. They are
`POST /mcp` and `/mcp/{name}` with a [tool list](#mcp-tool-lists). They hold
a slot only while they read and decode the body. A request without a slot gets
`503`. A body above 10MiB gets `413`.

The unified `chat/completions`/`embeddings` routes and the three media
routes (`images/generations`, `audio/speech`, `audio/transcriptions`)
each decode their request body into memory before doing anything else
with it — a step that can use several times the body's own byte size,
worst case, for an adversarially-shaped payload. To bound how many
requests can be doing that at once, each of those routes claims a slot
from a small in-process semaphore for exactly the duration of its own
read-and-decode step, and releases it immediately afterward — **not**
for the rest of the request. Resolving the model, checking the response
cache, and the upstream call itself (which can run for seconds to
minutes on a real completion) all happen with the slot already
released, so this never becomes a ceiling on total concurrent requests.

- `bodyReadTimeout` (default `5m`, `0` turns it off) limits the read of a
  body while it holds a slot. The limit moves with progress: each 64 KiB that
  arrives adds one second. A client that sends 64 KiB each second or faster is
  never cut, whatever the body size. The largest unified body, 64 MiB, needs
  67 seconds at 1 MB each second. A body that is too slow gets `408` and the
  gateway closes the connection.
- Under Traefik the plugin does not always control the connection deadline.
  The gateway always stops the read and frees the slot. The read itself can
  stay open until the client disconnects, or until the entrypoint read
  timeout of Traefik ends it.
- `maxBodySlotsPerUser` caps the slots that one user holds. `0` (the default)
  means half of the slots of one replica when it has 8 slots or more. With
  fewer than 8 slots there is no cap: half of a few slots refuses parallel
  uploads that one busy user can send without the cap. An explicit value
  always applies, up to the slot count. Each replica counts its own slots.
- A user over the cap gets `503` with `Retry-After`. The log line and a
  `capacity` event give the reason `one user holds too many request body
  slots`. A full server gives `server is at capacity`.
- All anonymous callers count as one user. Thus one anonymous caller can fill
  the anonymous share, and other anonymous callers then get `503`.
- When every slot is in use, a request waits for a free one for at most
  one second. At most 256 requests wait on one replica. After that the
  request gets a **503** with a `Retry-After` header.
- The slot count self-tunes from the host's own `GOMAXPROCS` by default;
  `maxInFlightBodyRequests` (see the `Config` table above) pins an exact
  value instead when set.
- The unified chat/embeddings routes decode against a **4MiB** cap —
  narrower than the 10MiB the media routes and `audio/transcriptions`'
  multipart body still use (see [Body limits](#image-and-audio-endpoints)
  above) — sized to comfortably fit a single inline base64-encoded image
  in a chat message while bounding worst-case decode memory.
- **Native passthrough is not gated by this at all**: it streams the
  request/response body straight through rather than decoding it into
  memory, so there is nothing here for this limit to bound (the one
  exception, a bounded 64KiB peek for model-restricted groups, is
  already capped independently — see [Native passthrough model
  authorization](#native-passthrough-model-authorization)). Under a cost
  budget, when the first 64KiB does not settle the top-level `model`,
  the gate buffers the body up to the smaller of `maxRequestBytes` (4MiB
  by default) and this 32MiB cap, then restores it for forwarding.) The
  check of [refused request fields](#refused-request-fields) also takes a slot
  when the body is above 64KiB.

## Retry

Same-provider retry for a transient upstream failure. Off by default
(`retry.enabled: false`); every config that predates this field keeps
making exactly one upstream attempt per request. See [Failover](#failover)
below for the separate, cross-provider mechanism.

- **Scope**: every adapter upstream call — chat, embeddings, model
  listing, and the three media endpoints (`images/generations`,
  `audio/speech`, `audio/transcriptions`) — across all three provider
  types. Native passthrough (`/{provider}/...`) and the MCP/A2A proxy are
  raw reverse proxies and are never retried; the client owns retry
  semantics there.
- **Attempts is retries, not tries**: `attempts` counts retries
  performed **after** the first try. The default, `1`, allows one retry
  — two tries total, not one. The maximum, `3`, allows three retries —
  four tries total.
- **Transient classification**: a connection error (dial/EOF/reset), HTTP
  429, or HTTP 5xx. Never a non-429 4xx, a translation error, a request
  that failed to build in the first place (a malformed method or URL
  fails identically on every attempt), or a context
  cancellation/deadline.
- **Zero-bytes rule**: retry only runs before any response byte reaches
  the client. A non-streaming call may retry its whole exchange. A
  streaming call retries only the initial request, up to the point the
  upstream's headers and status arrive — once the first chunk is
  forwarded, a stream that then dies mid-flight is not retried, since the
  client already holds partial data.
- **Waiting**: a 429 response carrying a `Retry-After` header that parses
  as a non-negative whole-second count is honoured, clamped to 30s when
  it asks for longer. Every other case — no header, an unparseable value
  (for example the HTTP-date form), a negative value, or a `Retry-After`
  on a non-429 5xx — falls back to exponential backoff
  (`backoff × 2^(attempt-1)`), capped at 2s per wait. The two caps are
  deliberately different: 2s bounds the wait the gateway computes for
  *itself*, 30s bounds only what an upstream may explicitly *ask* for.
  Before this was fixed, a `Retry-After` above 2s was discarded and
  replaced by the ≤2s ladder, so a saturated provider could not ask this
  gateway to pause for longer than two seconds — it answered an explicit
  overload signal by retrying sooner than asked.
  The computed backoff also carries **equal jitter** — each wait is a
  random value in `[d/2, d]` — so that many requests failing at the same
  instant do not retry in lockstep against the same upstream. A context
  canceled or timed out during a wait aborts the remaining retries
  immediately, rather than blocking out the wait in full.
- **Accounting**: only the final attempt's usage is recorded — a failed
  attempt's body is drained and discarded, never parsed for usage, so it
  is never double-counted. Request counters still increment once per
  client request, unchanged.

## Failover

Cross-provider failover for a bare model id more than one configured
provider serves — for example `whisper-1` configured on both `openai` and
`openai-audio`. **Off by default** (`failover.enabled: false` unless set
otherwise): a version upgrade with no config change preserves prior
behavior exactly, since failover changes which provider serves a request
and can shift cost attribution or mask a broken provider key behind an
apparent success. Set `failover.enabled: true` to opt in. A deployment
with no overlapping providers, or with a single provider, behaves
exactly as before regardless of this setting either way, since there is
never a second candidate to try.

- **Scope**: `POST /v1/chat/completions`, `POST /v1/embeddings`,
  `POST /v1/rerank`, and `POST /v1/messages` only. The image/audio endpoints
  (`images/generations`, `audio/speech`, `audio/transcriptions`) are not
  wired into failover yet — each has its own request-shape handling
  (multipart rebuild, binary/streaming responses) that needs its own
  scoped follow-up.
- **Eligible candidates**: a bare model id resolved via the collision
  winner (the same mechanism `GET /v1/models` documents for overlapping
  catalogs) offers every OTHER configured provider that also serves that
  id and that the caller's group is authorized to use. A `provider/model`
  request, or an alias whose target is `provider/model`, is an explicit,
  exact choice and is never eligible for substitution.
- **What falls through**: everything except HTTP 400 — connection
  failures, timeouts, HTTP 429/401/403/404, and any 5xx. A 400 never
  falls through: the request is malformed and every provider would reject
  it identically. A failover past a 404 is logged loudly, always, naming
  both providers and the model — a 404 usually means a real configuration
  mistake, not a transient outage. The routine "failing over from X to Y"
  line is rate-limited to once per 30s during a sustained outage (with a
  suppressed-count note on the next line), so it cannot itself become a
  blocking synchronous write on every request; the 404 line is exempt
  from that limit.
- **Cost guard (not optional)**: failover never routes to a candidate
  priced higher than the resolve winner, which is the provider that the model
  resolves to before health ordering. The winner stays the baseline while it is
  unhealthy. If no other candidate passes the guard, the gateway still tries
  the winner. The guard checks
  on BOTH input and output cost per token — a candidate cheaper on input
  but dearer on output is still rejected. Pricing is resolved exactly the
  way real billing resolves it: the canonical `provider/model` id in
  `pricing` first, falling back to the bare model id, so a per-provider
  `pricing` override correctly makes the identical model id cost
  different amounts on different providers. Unknown pricing is never
  treated as free: if the primary's price is known and a candidate's is
  not, the candidate is skipped (an unknown price cannot be proven
  cheaper); if the primary's price is unknown and a candidate's is known
  and non-zero, the candidate is skipped too (moving from unbilled to
  billed is itself a spend increase); both unknown, or both an explicit
  known-zero price, are treated as equal and allowed. There is no config
  flag for this — it applies unconditionally whenever failover is
  enabled.
- **The cost guard cannot see `modelMeta`'s `free: true`.** It resolves
  pricing only through `pricing` and the built-in table — the same
  source `unifiedCostMicros` actually bills against — deliberately never
  through `modelMeta` (see [Model metadata](#model-metadata) /
  `ModelMetaConfig`), since `modelMeta` drives GET `/v1/models` display
  only and never affects billing. A model declared free the `modelMeta`
  way is therefore treated as unknown-priced by the cost guard and loses
  redundancy: it is skipped as a failover candidate whenever the primary
  has a known price (fail-safe, and logged like any other cost skip).
  Declare the price through `pricing` (e.g. `{"inputPerM": 0,
  "outputPerM": 0}`) if you want a genuinely free model to remain
  eligible as a cheaper failover candidate.
- **Never mid-stream**: failover only happens while nothing has reached
  the client yet. Once the first byte of a response is written, status
  and body are committed and the request is never retried elsewhere.
- **Cut streams fail**: an OpenAI-compatible stream that ends with neither
  a `finish_reason` nor `data: [DONE]` (for example, the model server died
  mid-reply) counts as an upstream failure, not a finished answer. The same
  applies to an Anthropic stream with no stop reason and no `message_stop`,
  to a Gemini stream with no `finishReason`, and to an `error` object in
  either stream. Before
  any output it fails over like any other failure. After output, the
  client gets an error event instead of `[DONE]`: on `/v1/chat/completions`
  `data: {"error":{"message":"upstream stream ended before the response
  finished","type":"server_error"}}`, and on `/v1/messages` an Anthropic
  `event: error`.
- **Health signals, kept separate**: the discovery-endpoint health
  surfaced on the admin dashboard is an ordering hint only — a provider
  whose `/v1/models` is unhealthy is tried later, never skipped outright,
  since plenty of providers serve chat completions fine while their model
  listing is broken. The routing gate is a separate request-path breaker,
  in memory on each pod and not shown on the admin dashboard. A candidate
  is skipped while its model breaker or its provider breaker is open. If
  that leaves no candidate, the gateway tries them all.
- **Breaker scope**: a failure counts against one upstream model of one
  provider, so the other models of that provider stay in use. An upstream
  401, 402 or 403 describes the key or the account, so it counts against
  the provider and blocks all its models. A 403 for one model only counts
  against the provider too. A breaker opens after three consecutive
  LOGICAL requests fail (same-provider retries count as one outcome).
  Every status except HTTP 400 is a failure. A success closes the model
  breaker and the provider breaker, and resets both counts. A provider
  that is down opens one model breaker at a time. A model breaker with no
  new failure for 5 minutes after its cooldown counts as closed. The gateway tracks at
  most 1024 models. Above that limit, a new model has no breaker unless an
  idle one makes room.
- **One probe after a cooldown**: the skip lasts 30 seconds, and it doubles
  to 5 minutes. After it, the first attempt on that provider or model takes
  a probe lease on that route instance. While the lease is held, other
  requests try the other candidates first, and this one last. A probe of a
  provider breaker that fails with a status other than 401, 402 or 403
  leaves that breaker half-open. Requests that arrive
  together can probe together. A success lets every request in. This applies
  also when the shared breaker was open (see [Shared state across
  replicas](#shared-state-across-replicas)). The gateway applies this after the cost
  guard and the attempt limit, so the probe never removes a provider. A smart
  router applies it inside one tier. The lease ends when the probe
  has a result, when the client cancels it, or after 30 seconds. A model with
  one provider behaves as before. This limit is on by default.
  `failover.breakerProbeLease` sets the lease time (a Go duration, default
  `30s`). `0s` removes the limit, so every request probes.
- **Accounting**: a failover chain still counts as exactly one client
  request against `requestsPerMinute`/`requestsPerDay` — never once per
  attempt. Per-provider attempt/failure counters (the admin dashboard's
  success-rate badge) attribute every attempt to the provider that
  actually made it. **Fixed (admin dashboard redesign):** the per-model
  request counter (`GET /admin/api/usage/models`, `/usage/series?scope=
  model:...`) used to increment for EVERY candidate a failover chain ran,
  including one that failed before writing anything — a 3-candidate chain
  where only the last succeeded used to inflate that model's served-request
  count by 2 phantom attempts. It now only counts a candidate that either
  actually served something (a genuine response, even a zero-usage
  streaming one) or reported nonzero usage (a mid-stream failure that
  still delivered content) — a candidate that failed with nothing to show
  for it no longer touches the model counter at all (`routes_unified.go`).
  Token/cost counters were never affected by this defect: they were
  already gated on nonzero usage independently. A failed candidate is
  still visible on its own terms — via `fover`/`attempt`/`fail`, below.
- **Caching**: a cacheable response produced by a failover provider is
  stored under that provider's own cache key, never the first candidate's.
  Each candidate's own cache entry is checked immediately before that
  candidate's own attempt, in try order — never for every candidate up
  front. Checking every candidate's cache before any of them was
  attempted was tried and reverted: it silently served a DIFFERENT
  candidate's cached response even while the actual primary was
  perfectly healthy, which is failover with no failure. The
  request-path health signal above is what actually keeps a genuinely
  dead primary from being dialed again — once it is marked unhealthy it
  is excluded from the candidate list entirely, so a later request
  reaches the next candidate's cache without the dead one ever being
  attempted.
- **Configurable**: `failover.maxAttempts` caps how many different
  providers one request will try in total, primary included (default 3,
  maximum 10) — distinct from `retry.attempts`, which retries the SAME
  provider. `failover.enabled: false` (the default) turns the whole
  mechanism off.
- **Known limitation — per-attempt bounds do not compose**:
  `newAdapterHTTPClient` *does* set `Transport.ResponseHeaderTimeout`
  (from `requestTimeout`, five minutes by default), and `watchdogBody`
  adds an idle-progress bound on the response body. What it deliberately
  does not set is `http.Client.Timeout`, which would truncate a healthy
  long stream. Both existing bounds are therefore **per attempt**, not
  per request: nothing bounds their sum. With failover and retry both
  enabled, one admitted request can make up to
  `failover.maxAttempts × (retry.attempts + 1)` outbound calls — as many
  as 40 at the configured maxima, 6 with both merely switched on at their
  own defaults — and each attempt gets its own full `ResponseHeaderTimeout`
  budget rather than sharing one. The gateway logs the composed worst
  case at startup when it exceeds 12. The only aggregate bound is
  whatever deadline the incoming request's context already carries, which
  in the Traefik plugin form comes from the entrypoint's
  `respondingTimeouts` and in the standalone binary must come from a
  fronting proxy. A per-request outbound-call budget is not implemented.

## Request log, request ID and response metrics

### Request log

The gateway writes one JSON line to stderr for each request that it answers. It writes the line when the request ends: success, error, refusal, panic, client cancel or cache hit. A request that `passthroughUnknown` gives to the next handler gets no line.

| Field | Content |
|---|---|
| `time`, `log`, `gateway` | Arrival time (UTC), the constant `request`, the middleware name |
| `requestId`, `method`, `path`, `route` | The request ID, the method, the path without the query string, the route name |
| `user`, `group` | The authenticated caller |
| `model`, `servedModel`, `provider` | The model that the client asked for, the model and provider that served it |
| `tier`, `routerReason` | The smart router result |
| `attempts`, `status`, `outcome` | Providers that the gateway tried (`0` for a cache hit), response status, one of `ok`, `error`, `denied`, `canceled`, `deadline`, `panic` |
| `clientCanceled` | `true` when the client left. The status is `0` when the gateway sent nothing |
| `stream`, `streamCut`, `cacheHit` | A stream, a stream that failed after it started, a response cache hit |
| `promptTokens`, `completionTokens`, `costMicroUsd` | Usage that the gateway accounted |
| `firstByteMs`, `durationMs` | Time to the first response byte, and total time |
| `reason` | Why the gateway refused the request, when it has one |
| `upstreamError` | The last attempt that a provider refused, on the chat completions, messages, embeddings, rerank and media routes, and a 401 or 403 on native passthrough. See [Upstream errors](#upstream-errors) |
| `headers` | The request headers that `requestLog.headers` names |
| `router` | Routing facts of a smart router request, only with `requestLog.router: true` |

#### Upstream errors

`upstreamError` can be there with status `200`, when another provider answered. It can also name a different provider than the `provider` field, when the next attempt failed without a response.

| Field | Content |
|---|---|
| `provider`, `status` | The provider that refused the attempt, and its HTTP status |
| `type`, `code` | The error type and code of the provider, or `other` when the gateway does not know the value |
| `param` | The request field that the provider names, without indexes. An unknown part is `other` |
| `cause` | A guess from the message of a 400, 413 or 422, for example `contextOverflow` or `systemOrder` |

A provider can repeat the prompt or a key in its error. Thus the log holds only values from fixed lists, and never the message.

`requestLog.router` is off by default. With it on, a routed request gets a `router` object. Use it to join the steps of one conversation.

| Field | Content |
|---|---|
| `sessionHash` | The conversation, only for a router with sessions |
| `askHash` | The newest ask of the conversation, only for a router with sessions |
| `score`, `margin` | The score before the risk margin and the points that the margin added, only for a router with tiers |
| `floorCause` | Why the tier is above the score tier, or `none` |
| `bumpCause` | `toolFail` or `regenerate` when the session raised the tier |
| `cachedPromptTokens` | Prompt tokens that the provider served from its prompt cache |

The two hashes are HMAC-SHA-256 values with `redis.password` as the key. All instances with the same password write the same hashes. A change of the password changes the hashes. Without a Redis password, the hashes are plain SHA-256 values. Then a person with the log can test a guess. The session input holds the router, the caller, the client id and the start of the system prompt. The ask hash comes from a 31-bit fingerprint, so a test of short asks is easy and two asks can share a value. Set a long random Redis password before you turn this key on, if the log readers must not test guesses.

The line never holds a prompt, an answer, a key, an `Authorization` value or a query string. The gateway cuts each value that a client controls to 256 bytes and JSON escapes it. `requestLog.enabled: false` turns the log off. `requestLog.headers` is empty by default. The gateway refuses a credential header in that list at start.

### Request ID

The header is `X-Request-Id`, and `requestIdHeader` changes the name. The gateway keeps a client value that has 1 to 128 characters from `A-Z a-z 0-9 - _ . :`. Otherwise it makes a new ID. It returns the ID on the response, and writes it to the log line and to events. It does not add the ID to a request that it sends upstream. When a relayed response has its own value in the same header, the gateway moves that value to `X-Upstream-Request-Id`. `requestIdHeader: off` removes the response header and keeps the upstream header as it is.

### Denial events

The admin event feed records a refusal with kind `denied`: a `401`, a `403`, or a `404` for an unknown model. The gateway records at most one event for each status in each rate window, with the number of events that it did not record.

### Response metrics

With `metrics.enabled`, the endpoint also gives `llmgateway_responses_total{endpoint,code_class,stream}` and the histogram `llmgateway_response_duration_seconds{endpoint,stream}`. `code_class` is `2xx`, `3xx`, `4xx`, `5xx`, `canceled` (the client left before a response) or `stream_cut` (a stream that failed after it started). Each label value comes from a fixed set. These counters are per process, so add them with `sum()`. An MCP reply that the gateway refuses for its size is an upstream fault: it gets an upstream event and an error log line, and it counts against the target health.

## Total request duration

`maxTotalDuration` (a Go duration, empty by default) limits one request, with all its retries and failover attempts. The first write to the client stops the limit. Thus the gateway never cuts a response that started. When the limit ends first, the gateway cancels the upstream call and answers `504`. Empty or `0` means no limit.

## Request timeout

Every provider adapter call and every native passthrough
(`/{provider}/...`) request is bounded by a progress-based timeout:
aborted once this gateway observes no upstream read progress for the
configured duration, never simply because elapsed time crossed a fixed
deadline. The MCP/A2A target proxy (`/mcp/{name}/...`, `/a2a/{name}/...`)
shares the identical mechanism, with one exception: an MCP `GET` answered
with `text/event-stream` is the server-to-client message channel, which
stays silent until the server has something to send, so it runs without
the watchdog. It ends when the client disconnects or the server closes it.
The standalone binary also ends these streams when it shuts down or a
config reload replaces the gateway, so their clients reconnect elsewhere;
without that, one idle stream would hold a shutdown for its whole timeout.
The federated `/mcp` endpoint
(`mcp_federation.go`) does **not** — see the "Federated MCP" note below.

**Behavior change for every deployment, not an invisible bug fix.** Before
this feature, an adapter's `*http.Client` set no timeout of any kind: a
provider that accepted the connection and then went silent — sent no
headers, or sent headers and then stalled mid-body — hung the gateway
request forever. Default, when neither `requestTimeout` field is set:
**five minutes**.

- **Two mechanisms, one config value**: time to the first response header
  (`Transport.ResponseHeaderTimeout`), and idle time WITHIN the response
  body once headers arrive. The second is what catches a provider that
  answers promptly and then stalls mid-stream or mid-JSON-body —
  `ResponseHeaderTimeout` alone only bounds the wait for headers.
- **Progress-based, not total-duration.** A streaming response resets the
  idle timer on every chunk it forwards, so a long generation that keeps
  producing tokens completes even if the whole exchange runs for 20
  minutes — a total-duration cap was deliberately rejected for exactly
  this reason. Non-streaming responses share the identical mechanism: a
  large or slow-but-progressing body is unaffected; only a body that goes
  quiet for the full timeout is aborted.
- **What "progress" means, precisely.** The idle timer resets on bytes
  read from the *decoded* body — after `net/http`'s own transparent gzip
  decompression, when the upstream used it. A gzip'd response whose
  compressed bytes keep arriving on the wire but whose deflate stream
  yields no decompressed output for the whole timeout window is still
  aborted: this gateway has no visibility into wire-level progress
  without a transport or connection wrapper, which is disproportionate at
  the five-minute default. In the same vein, a streaming forwarder reads
  one chunk from the upstream, writes it to the client, then reads again
  — the write is not itself watched, so time spent blocked writing to a
  slow or stalled client counts against the SAME idle window as a silent
  upstream. Aborting in that case is still the right call (holding an
  upstream connection open indefinitely for a stalled client is its own
  problem), but the failure is not always the provider's fault even
  though the request is attributed to one for accounting purposes.
- **Never retried.** A `ResponseHeaderTimeout` failure surfaces as a
  `context.DeadlineExceeded`-shaped error, which [Retry](#retry)'s own
  transient classification explicitly excludes. A mid-body watchdog
  timeout happens after the retry mechanism has already returned its
  response to the caller, so it is never in a position to be retried
  either way. Not retrying a hang is the intended behavior — retrying a
  provider that just proved it cannot make progress would only waste the
  same amount of time again.
- **Scope and override**: `requestTimeout` (top level) sets the global
  default. A provider's own `requestTimeout` overrides it — an explicit
  override always wins. Native passthrough for a provider uses that same
  provider's resolved value, so a client hitting `/{provider}/...` gets
  the identical bound as a request through `/v1/chat/completions`. The
  MCP/A2A target proxy has no per-target override; it always uses the
  global default.
- **Config form and validation**: a Go duration string (`"5m"`, `"90s"`),
  matching `retry.backoff`/`cache.ttl`'s own convention. Empty means the
  default. A value that fails to parse, or parses to zero or a negative
  duration, is a construction error — unlike `cache.ttl`, zero/negative is
  never accepted here as "no timeout": that would silently reintroduce the
  exact hang this feature fixes.
- **Classification**: a timeout firing is always logged and reported to
  the client as an upstream failure (`502`, `server_error`), naming
  whichever provider or target the request was addressed to, and is never
  classified as a client disconnect (`context.Canceled`) — the two stay
  distinguishable in every log line. The log wording says "upstream
  progress stalled", not "provider timed out": for the reason described
  above (a slow client can trip the same watchdog a slow provider does),
  the message reports what was observed without asserting which side
  caused it.

**Federated MCP (`POST /mcp`) is bounded differently, not left unbounded.**
`mcp_federation.go`'s two direct upstream calls
(`doBackendJSONRPC`/`mcpBackendCloseSession`) are not wrapped by the
idle-progress watchdog described above — a federated backend that sends
headers and then stalls mid-body is not caught by it. They are not
unbounded either: both still run through `g.targetClient`, so
`Transport.ResponseHeaderTimeout` (the global `requestTimeout`) still
bounds the wait for headers, and each call additionally runs under its
own fixed `context.WithTimeout` — 20s for `tools/list`, 120s for
`tools/call`, 5s for the best-effort session-close DELETE. A worst-case
stall there is bounded at whichever of those applies, not indefinite.

## Caching

An opt-in, Redis-backed response cache for the unified, non-streaming
`POST /v1/chat/completions`, `POST /v1/messages`, `POST /v1/embeddings` and
`POST /v1/rerank` routes. Off by
default (`cache.enabled: false`); every config that predates this field
keeps calling the upstream on every request. Caching also requires
`redis` to be configured — without it, `cache.enabled: true` is silently
disabled with one warning logged at construction, never a per-replica
in-process fallback: divergent replicas would otherwise serve different
cached bodies for the same request.

- **What's cacheable**: a non-streaming chat or `/v1/messages` request
  (endpoint value `messages`), or a non-streaming
  embeddings request when `cache.cacheEmbeddings` is `true`, whose
  upstream response was HTTP 200 and no larger than `cache.maxBodyBytes`. A smart
  router also does not store a `bad` answer (see [Outcomes](#outcomes)).
  Never cached: a streaming request, native passthrough, MCP/A2A, the
  image/audio endpoints (see [Image and audio endpoints](#image-and-audio-endpoints)),
  or any non-200 upstream response.
- **Key**: `llmgw:cache:` plus a hex SHA-256 digest of the provider name,
  the resolved upstream model id, the client's own exactly-as-sent
  `model` string (`requestedModel`), the endpoint (`chat`,
  `messages` or `embeddings`), and the canonical JSON of the request body with
  `stream_options` and `user` removed. Numbers keep the text that the client
  sent, so `1` and `1.0` give two keys. For `/v1/messages`, the forwarded
  `anthropic-beta` set (split on commas, case preserved, sorted, de-duplicated)
  is also hashed in when present (a header made only of commas and spaces counts as absent and is not forwarded); with `stripClientAnthropicBeta: true` the
  header is ignored. Entries are shared across users and groups. `requestedModel` and the endpoint
  are both part of the key so that two different alias forms of the same
  upstream model (`claude-x` versus `anthropic/claude-x`) never collide
  into one cache entry: a translating adapter (`anthropic`, `gemini`)
  bakes the client's own alias into the cached response body's `model`
  field, so a second client using the other alias form would otherwise
  receive an id it never sent.
- **User identity is not part of the key.** Identical requests share one
  cache entry across every user and group that can reach the model — by
  design, since a provider's response to an identical request is
  provider-deterministic and carries no per-user data.
- **Hit/miss header**: every cacheable request's response carries
  `X-Llmgw-Cache: hit` or `X-Llmgw-Cache: miss`, set before the body is
  written either way.
- **Accounting**: a cache hit increments request counters exactly like
  any other request — `limiter.checkAndCount` runs before the cache
  lookup — but never touches token or cost counters, and never runs the
  streaming-response-with-no-usage estimate. Only a genuine upstream call
  (a miss) accounts real tokens and cost. This means a cache hit is
  request-quota-counted but token/cost-free.
- **Group override**: `GroupConfig.cache` (a `*bool`) overrides the
  top-level `cache.enabled` setting per group — `nil` inherits it, `false`
  opts the group out even when caching is globally on, `true` opts the
  group in. Setting `true` on a group when the top-level `cache` is not
  enabled — the block omitted entirely, or present with `enabled: false`,
  both read the same way — is a construction error: there is nothing
  configured to inherit `ttl`/`maxBodyBytes` from.
- **Group TTL override**: `GroupConfig.cacheTTL` sets the TTL written when
  this group's own request populates a cache entry — it is not a per-group
  scope. Cache entries are shared across groups, exactly like the "User
  identity is not part of the key" bullet above: whichever group's request
  happens to populate (or later refresh) an entry decides that entry's
  TTL, and a later request from a different group that hits the same
  entry reads it with the TTL already stored there, unaffected by its own
  `cacheTTL`. An empty value inherits the global TTL for that group's own
  writes; a set value must parse as a positive Go duration and requires
  the top-level `cache` block to be configured, or construction fails.
- **Storage**: values are stored via the same hand-rolled RESP2 client
  (`resp.go`) the limiter's distributed counters use — the identical
  Redis/Valkey/Dragonfly connection, not a second one. A Redis error
  during a cache read or write is treated as a miss (logged,
  rate-limited) and never fails the request; the upstream call still
  happens and the client still gets a correct answer.

## Prompt caching

Agent traffic repeats about 95% of the prompt on every turn. Only the model server can reuse that prefix. The gateway cannot cache it. The gateway does three things instead. It measures cache use, it prices it, and (opt-in) it helps the server hit its own cache.

### Measured fields

The gateway reads cache tokens from the upstream usage object. This works on stream, non-stream and passthrough paths.

| Provider | Cache-read field | Cache-write field |
|---|---|---|
| OpenAI-compatible | `usage.prompt_tokens_details.cached_tokens` | none |
| DeepSeek | `usage.prompt_cache_hit_tokens` | none |
| Anthropic | `usage.cache_read_input_tokens` | `usage.cache_creation_input_tokens` |
| Gemini | `usageMetadata.cachedContentTokenCount` | none |

If a provider sends both OpenAI and DeepSeek fields, the larger value wins. The gateway does not add them.

Cached tokens still count toward the day and month token limits. Only the per-minute window excludes cached reads.

### Cost

Set `cachedInputPerM` and `cacheWritePerM` under `pricing.<model>` (USD per million tokens, 0 or more, both optional). The built-in table carries LiteLLM cache prices. A missing cache price falls back to `inputPerM`. The gateway computes the cost as:

```
cost = (prompt - cached - cacheWrite) * inputPerM
     + cached * cachedInputPerM
     + (cacheWrite - cacheWrite1h) * cacheWritePerM
     + cacheWrite1h * cacheWrite1hPerM
     + completion * outputPerM
```

The gateway clamps `cached` and `cacheWrite` to the prompt size, so the uncached share is never negative. Cache writes can cost more than plain input, so a write-heavy first turn can cost more than an uncached one.

#### One-hour cache writes

Anthropic splits a cache write into a five-minute part and a one-hour part. The gateway reads `cache_creation.ephemeral_1h_input_tokens` and prices that part with `cacheWrite1hPerM`. When the key is unset:

- For a Claude model (the id contains `claude`), the price is twice the effective `inputPerM`, and never below the five-minute price.
- For any other model, the five-minute price applies.

A provider that reports only the total, without the split, is priced as before. The five-minute price does not change.

Release note: the spend figures of Claude one-hour cache writes rise, so cost budgets are consumed faster. To keep the earlier figure for a model, set `cacheWrite1hPerM` to its five-minute price.

Release note: cost now drops for cached traffic wherever a cached price is known. This corrects a prior over-count. Cost budgets (`costPerDayUSD`, `costPerMonthUSD`) therefore consume more slowly for cached traffic.

### Observability

- `/metrics`: `llmgateway_prompt_cache_tokens_total{provider,model,kind}`, where `kind` is `read`, `write` or `uncached`. With `redis` the counter is fleet-wide. Without it, the counter is per instance. See [Metrics](#metrics).
- Admin: limit-store counters (shared through Redis when Redis is configured) back the cache totals. `GET /admin/api/usage/models?detail=1` adds `promptCacheReadTokens`, `promptCacheWriteTokens` and `promptCacheSavedMicroUsd` to each row. Rows omit these fields without `detail`.
- Dashboard: a "Prompt cache" hit-rate column (read tokens divided by input tokens) on Usage by model and in the model panel, and a "Prompt-cache savings" tile.

### Options

Both options sit under `providers.<name>.promptCache`. Both default to off. With no option set, the gateway sends request bodies upstream unchanged.

```yaml
providers:
  anthropic:
    type: anthropic
    apiKey: env:ANTHROPIC_API_KEY
    promptCache: {inject: true}
  openai:
    type: openai
    apiKey: env:OPENAI_API_KEY
    promptCache: {key: true}
```

- `inject: true` (`anthropic` type only). The gateway adds up to 4 rolling `cache_control: {type: ephemeral}` breakpoints: the last tool, the last system block, and the last content block of the second-to-last and last user messages. If the request already carries any `cache_control`, top-level too, the gateway adds none. It applies to translated chat requests and to `/v1/messages`.
- `key: true` (`openai` type only). When the client sent no `prompt_cache_key`, the gateway sets one: a 32-character hex hash of the caller and the conversation id. A client value, even an empty one, always wins. The key never contains a raw id or prompt text. It does not change the response-cache key.

The chat-to-Anthropic translation always keeps a `cache_control` marker that the client put on a system message.


### Thinking on small replies

A thinking model spends a small output cap on reasoning and then stops, so the reply arrives with empty content (`finish_reason: "length"`). Title and summary requests with a `max_tokens` of a few hundred hit this on servers that think by default.

`providers.<name>.thinking.offBelowMaxTokens` (`openai` type only, default off) fixes it for one provider. When a chat request caps its output under the value, the gateway adds `chat_template_kwargs: {"enable_thinking": false}` to the body it sends upstream. It also does this on `/v1/messages` when it translates the request for that provider.

The gateway leaves the request alone when:
- it has no `max_tokens` or `max_completion_tokens`, or the cap is at or above the value;
- the client sets thinking itself through `reasoning_effort`, `reasoning`, `thinking`, `enable_thinking`, or `chat_template_kwargs.enable_thinking` / `chat_template_kwargs.thinking`.

A client's other `chat_template_kwargs` keys are kept. The response cache still keys on the client's body.

```yaml
providers:
  uni:
    type: openai
    thinking: {offBelowMaxTokens: 4096}
```
## Provider health (discovery circuit breaker)

A per-provider, in-memory, three-state circuit breaker (`closed` →
`open` → `half-open`) driven entirely by `discovery` refresh outcomes —
never by `/v1/chat/completions` or any other request-path traffic. It
exists so a provider whose discovery endpoint fails on every cycle (an
expired API key, a typo'd `baseUrl`, an upstream outage) is re-probed
LESS often the longer it stays broken, instead of at the same fixed
`discoveryInterval` forever, and so the admin dashboard can show that
provider as visibly broken instead of indistinguishable from a healthy
one.

- **States**: `closed` is normal — refreshes run on the provider's own
  `discoveryInterval`, exactly as if this feature did not exist.
  `breaker.failureThreshold` (default `3`) CONSECUTIVE failed refreshes
  open it; any success in between resets the count to zero. `open` skips
  refresh attempts until a backoff window elapses, starting at
  `breaker.openDuration` (default `1m`) and doubling on every further
  failed probe, capped at `breaker.maxOpenDuration` (default `6h`).
  `half-open` is exactly one probe refresh, deciding whether to close the
  breaker again (success) or reopen it with a doubled backoff (failure).
- **The backoff window is an ADDITIONAL gate on top of
  `discoveryInterval`, never a replacement for it** — whichever of the
  two is currently longer wins, and the shorter one is masked entirely
  rather than merely adding a little extra delay. This means
  `breaker.maxOpenDuration` only ever reduces re-probe frequency once it
  EXCEEDS `discoveryInterval`; set no higher, it changes nothing
  observable and the provider is refreshed at the same cadence a
  deployment without this feature would already see. The shipped
  defaults are chosen with this in mind: `maxOpenDuration` (6h) is
  deliberately longer than the default `discoveryInterval` (1h). The
  backoff only starts to matter once it exceeds that hourly gate: doubling
  from `openDuration`'s `1m` default reaches 64m, then 128m, then 256m,
  then caps at `maxOpenDuration` (6h) from then on. A permanently broken
  provider under stock config sees roughly 13 discovery attempts on the
  day the breaker trips (the hourly-gated ramp plus the first few
  backoff-governed probes), settling to a steady state of roughly 4
  attempts a day thereafter (24h ÷ 360m) — down from 24 without this
  feature. A custom
  `discoveryInterval` shorter than `maxOpenDuration` keeps this relationship;
  one set LONGER than `maxOpenDuration` reverts to plain interval-only
  throttling with no suppression from this feature at all.
- **Classification**: any refresh outcome with a non-nil error counts as
  a failure, including a malformed-`baseUrl` request-build failure — this
  is deliberately NOT the same classification `retry` above uses for
  deciding whether to retry a request, since a permanently broken
  provider must still be able to trip the breaker. A client-canceled
  context (plugin shutdown, an outer context canceled upstream) is
  NEUTRAL: it counts as neither a failure nor a success, and never resets
  or closes an open breaker.
- **A provider that never fails is completely unaffected** — every
  default is chosen so `closed` never diverges from plain
  `discoveryInterval` gating.
- **Scope**: this reflects the DISCOVERY endpoint only. A provider whose
  model listing 401s while its actual completion endpoint works fine
  (common behind a proxy that exposes chat but not model listing) is
  reported unhealthy here despite being entirely usable for real traffic
  — this signal must never be the sole reason to refuse routing to a
  provider.
- **Per-pod, not distributed.** Each replica learns a provider's
  discovery health independently — a latency optimization, not a
  correctness guarantee. Three replicas disagreeing briefly after a
  provider starts failing is expected, not a bug.
- **Dashboard**: the Models page's provider health panel shows a
  provider's current state and, while open, when it will next be
  probed — see [Admin](#admin).
- **Cold-start retry**: when a provider's synchronous warm-fill fetch
  fails at startup, the gateway schedules ONE background retry after a
  fixed 10-second delay (`warmFillRetryDelay`, not configurable). The
  retry uses the same `finishRefresh` bookkeeping as every other
  refresh, so the breaker state stays consistent with it. This recovers
  a transient cold-start blip, such as slow egress on the very first
  outbound call, not a provider that stays broken. If the retry also
  fails, the provider falls back to the breaker behaviour described
  above, unchanged. A successful retry logs one INFO line naming the
  provider. A failed retry logs the existing ERROR line. The retry
  shares its in-flight guard with the regular refresh cycle. It skips
  if a refresh is already running, or if one already completed since
  the warm-fill failure, so it never runs a second, overlapping
  request against the same provider. A warm fill that fails because
  the gateway itself is shutting down (its parent context canceled)
  schedules no retry at all.

## Unified vs. passthrough

| | Unified (`/v1/...`) | Native passthrough (`/{provider}/...`) |
|---|---|---|
| Wire format | Always OpenAI-shaped in, OpenAI-shaped out. | The provider's own native format, untouched. |
| Authorization | `group.allowsProviderModel` AND `group.allowsProvider`, both checked against the resolved provider (`modelRegistry.resolve` — see [Model routing](#model-routing)). | `group.allowsProvider`, always. `group.allowsProviderModel` (or, for a multi-group/personal-grant caller, `group.allowsPassthroughModelForPath`) too, but ONLY when the group's `models` list is non-empty — see the model-enforcement note below the table. `passthroughPaths`, when set, also gates the REST path, coupled to the same grant as the model check for a multi-group caller. |
| Translation | `openai`-type: body forwarded verbatim (model id rewritten, Gemini thought signature removed from tool call ids). `anthropic`/`gemini`: full bidirectional translation, including streaming, chunk by chunk. See [Translation details](#translation-details). | None — a raw reverse proxy. |
| Model alias in the response | Translated providers (`anthropic`, `gemini`) echo back the client's exact requested model string in the response's `model` field, even though the upstream call used the resolved provider model id. An `openai`-type response is a verbatim passthrough of the upstream body, so it carries whatever model id the upstream itself returned — this asymmetry is intentional, not a bug. | The upstream's own `model` field, verbatim — there is no alias to echo. |
| Embeddings | `openai`-type: passthrough. `gemini`: mapped to `:embedContent`/`:batchEmbedContents`. `anthropic`: **501** — Anthropic's API has no embeddings endpoint. | Whatever the provider itself supports at that path, subject to the same `models`/`passthroughPaths` authorization as every other native passthrough request. |
| Rerank | `openai`-type: passthrough to `/v1/rerank`, or translated to Workers AI's run endpoint when `rerankDialect: workers-ai`. `anthropic` and `gemini`: **501** — neither has a rerank API. | Whatever the provider itself supports at that path, subject to the same `models`/`passthroughPaths` authorization as every other native passthrough request. |
| Unsupported parameters | A semantically meaningful field the target provider cannot express (for example `n > 1`, `logit_bias` or `logprobs` on Anthropic) is a **400**, never silently dropped. [Translation details](#translation-details) lists the exceptions, which the gateway drops with a warning. | Not applicable — the request reaches the provider exactly as sent. |
| Non-2xx upstream response | Wrapped in the gateway's own error envelope, with the provider's own body embedded under `error.upstream`. A 401 or 403 keeps its status but has no `error.upstream`. | Forwarded to the client with the upstream's status, headers, and body. A 401 or 403 keeps only its status: the gateway replaces the body with its own error and relays no upstream header. See [Upstream 401 and 403](#upstream-401-and-403). |

### Upstream 401 and 403

The gateway calls a provider with its own key. Thus a 401 or 403 from a provider describes the operator's key or account. The gateway keeps the status and does not relay what the provider said. This applies to the unified routes, `/v1/messages`, `/v1/messages/count_tokens`, the media routes and native passthrough, with and without streaming. The request log keeps the allowlisted fields of the provider's error in [`upstreamError`](#upstream-errors), except for `count_tokens`. The `/mcp` and `/a2a` target proxies still relay these replies.

### Refused request fields

The gateway answers `400` to a field that it cannot account for correctly. It
does so before it calls the upstream.

- On chat, embeddings, rerank and `/v1/messages`, spell `model`, `stream` and
  `stream_options` exactly. A key such as `Model` or `Stream` gets `400`.
- On `/v1/chat/completions`, `stream` must be a boolean or `null`.
- Embeddings and rerank never stream. The gateway ignores a client `stream`
  field there for the cache and for accounting.
- `models`, `fallbacks`, `context_window_fallbacks` and
  `content_policy_fallbacks` (in any case) get `400` if the caller has a model
  restriction or a cost budget. A `null` value is permitted. This includes the
  media routes and `count_tokens`. In a multipart upload the names with `[]`
  count too.
- A `model` inside a `tools` entry must be a model that the caller can use. If
  not, the request gets `403`. A caller with a cost budget cannot name a tool
  model (`400`) unless `allowUnpricedWithCostBudget` is set. This applies to
  chat, `/v1/messages` and native passthrough. On the unified routes the check
  covers only the providers whose request keeps the entry's `model`:
  `openai`-type on chat, embeddings and rerank, and `anthropic`-type on
  `/v1/messages`. A translation drops it.
- On an `openai`-type passthrough path that ends in `/responses`, `background`
  must be `false` or `null` if the caller has a token or cost limit.

On native passthrough, the rules for the fallback fields and for tool models do
not apply to `gemini` providers. The passthrough rules check the body as follows:

- A compressed body gets `400`.
- A body that starts with `{` must be one complete JSON object. If not, the
  request gets `400`.
- The check reads up to the 32MiB passthrough cap. It holds the buffer until
  the gateway forwards the request. A body above the cap gets `413`.
- On a path billed by token (generation, embeddings, rerank), the body must be
  empty or one JSON object, whatever its `Content-Type` says. If not, the
  request gets `400`.
- On other paths, the gateway does not check a binary body, for example
  multipart or audio.

### Translation details

These rules apply to translated chat requests.

- **Gemini thought signatures.** Gemini returns a `thoughtSignature` with a function call and requires it on the next request. The gateway appends it to the tool call id, after the marker `__tsig__`, in base64url. Send the id back unchanged. An id can be some kilobytes long, so a client must not shorten it. The gateway removes the signature before it sends the id to another provider type. A call of the current turn with no signature gets Google's `skip_thought_signature_validator` value.
- **Call ids.** A call id that the gateway makes for Gemini has a random part, so it does not repeat between turns.
- **Large integers.** The gateway keeps number literals as the client sent them, above 2^53 too.
- **Tool schemas.** Gemini gets `parametersJsonSchema`. A tool without parameters gets an empty object schema on Anthropic.
- **`response_format`.** Gemini gets `responseMimeType` and `responseJsonSchema`. Anthropic gets `output_config.format` for `json_schema`. Anthropic has no `json_object` mode, so the gateway drops that field and logs a warning. It does the same for an unknown `type` and for a `response_format` without a `type`, for example `{}` or a plain string. Gemini answers `400` to these. Anthropic accepts a limited set of JSON Schema. If it answers `400` to a request with a schema, the gateway sends the request once more without the schema. If that works, the gateway logs the dropped field. `text` is accepted on both.
- **`temperature`.** Anthropic accepts 0 to 1. The gateway changes a value above 1 to 1 and logs a warning. Some newer Claude models refuse `temperature`, `top_p` and `top_k`. The gateway does not remove these fields. A passthrough `/v1/messages` request keeps its own value.
- **`parallel_tool_calls: false`.** Anthropic gets `disable_parallel_tool_use`. Gemini has no such switch, so the gateway drops the field and logs a warning. On a translated `/v1/messages` request, `tool_choice.disable_parallel_tool_use` becomes `parallel_tool_calls: false`.
- **Stop reasons.** `model_context_window_exceeded` gives `length`. These Gemini reasons give `length`: `MAX_TOKENS`, `CONTINUATION`. These give `content_filter`: `SAFETY`, `RECITATION`, `BLOCKLIST`, `PROHIBITED_CONTENT`, `SPII`, `LANGUAGE`, `ESCALATION`, `IMAGE_SAFETY`, `IMAGE_PROHIBITED_CONTENT`, `IMAGE_RECITATION`. These are upstream errors: `MALFORMED_FUNCTION_CALL`, `UNEXPECTED_TOOL_CALL`, `TOO_MANY_TOOL_CALLS`, `MISSING_THOUGHT_SIGNATURE`, `MALFORMED_RESPONSE`, `OTHER`, `IMAGE_OTHER`, `NO_IMAGE`, `PUP_LIMITED_DISABLED`.
- **Empty assistant turns.** The gateway sends the `refusal` text. It leaves out a turn with no content, refusal or tool call.
- **Cached tokens.** A response reports them in `usage.prompt_tokens_details.cached_tokens`.

### Native passthrough model authorization

A group's `models` glob authorizes native passthrough traffic too, but
only once it has something to authorize:

- **`models` empty (the default)** — nothing for `allowsProviderModel` to
  reject, so the request body is never even read for this purpose. Every
  request reaches the provider exactly as it did before this feature
  existed.
- **`models` non-empty** — the gateway authorises the model that the
  upstream will use. Some paths name that model, and then the gateway
  ignores the body:
  - For a `gemini` provider, only the whole path
    `{version}/models/{id}:{verb}` names a model. Every other Gemini path is
    refused with 403, which includes model listing and the
    OpenAI-compatible Gemini paths.
  - For other providers, `deployments/{model}` and `engines/{model}` name
    the model in the segment that follows. `run/{model}` names it in the
    whole remainder of the path.
  - A `baseUrl`, `pathBaseUrls` or `modelBaseUrls` value can end in `run`,
    `deployments` or `engines`. The gateway then reads the model from the
    start of the request path, because the upstream reads it there. The
    model restriction, the cost budget and the exempt kinds use that model.
  - A path with two such markers is refused with 403. A path with a marker
    and an encoded slash, an empty segment or a `.` segment is also refused.

  For every other path, the gateway reads up to 64KiB of a JSON request
  body and looks for a top-level `model` field. It never reads a binary
  body (multipart, `audio/*`, `image/*`, `video/*`,
  `application/octet-stream`). It checks the model against `models` as sent,
  without the prefix of the addressed provider, and in `provider/model`
  form. It does not remove the prefix of a different provider. A key that
  equals `model` only without regard to case is refused (403, model could
  not be determined), alone or beside `model`, and the gateway skips a
  leading UTF-8 BOM. **A `model` field that is not found within that 64KiB
  window is DENIED (403)**, so the gateway fails closed.

The same path model selects the `modelBaseUrls` upstream, prices the request
for a cost budget, supplies the billing model when the response names none,
and decides a kind exemption. Gemini passthrough stays outside the
unpriced-model refusal.

### Several upstreams per provider

One `openai`-type provider can front several servers. `baseUrl` stays the
default upstream; `modelBaseUrls` and `pathBaseUrls` override it. Both are
off when absent, and then every request goes to `baseUrl` as before.

```yaml
providers:
  gx10:
    type: openai
    baseUrl: http://llm-api.llm.svc.cluster.local:8000
    discovery: true
    models: ["current"]
    modelBaseUrls:
      Qwen3.8-27B: http://qwen27.llm.svc.cluster.local:8000
      text-embedding-multilingual-e5-base: http://embed-e5.llm.svc.cluster.local:8000
      text-embedding-bge-reranker-v2: http://rerank-bge-v2.llm.svc.cluster.local:8000
    pathBaseUrls:
      /v1/decide: http://thx02.llm.svc.cluster.local:8200
    kinds:
      text-embedding-bge-reranker-v2: reranking
      /v1/decide: decision
```

- **Unified routes** (chat, embeddings, images, audio): a request for
  `gx10/Qwen3.8-27B` goes to the `modelBaseUrls` entry for the bare id
  `Qwen3.8-27B`. A model without an entry goes to `baseUrl`.
- **Native passthrough** (`/gx10/v1/rerank`, `/gx10/v1/decide`): the gateway
  reads the body's top-level `model` (bare or `gx10/`-prefixed, within the
  first 64KiB). A `modelBaseUrls` hit wins; otherwise the longest matching
  `pathBaseUrls` prefix; otherwise `baseUrl`. Only providers that set
  `modelBaseUrls` read the body for this purpose.
- **Discovery and `metadataPath`** query `baseUrl` and every distinct
  `modelBaseUrls` upstream, one request per upstream. An id is taken only from
  the upstream its requests route to. Discovery fails as a whole only when `baseUrl`
  fails or the whole call is cancelled or times out, keeping the last-known set.
  Upstreams are queried concurrently, and each `modelBaseUrls` upstream has its
  own timeout (3/4 of the time left, or 30s without a deadline), so a hanging
  upstream cannot use up the budget of `baseUrl` or the others. A failing or
  timed-out `modelBaseUrls` upstream does not
  degrade the provider: its explicit `models` stay served, the other upstreams'
  ids still merge, and the admin overview lists it under `upstreamErrors` (also
  logged, at most once per 10 minutes). Metadata of an upstream that
  failed keeps its last known values, and the failure is listed under
  `upstreamErrors`. `modelBaseUrls` ids stay declared models.
  A provider keeps at most 10000 discovered ids, each at most 256 bytes. The gateway
  drops empty ids, ids with control characters, longer ids and the overflow, and logs
  the count at most once per 10 minutes.
- **Admin catalog**: each `pathBaseUrls` key appears as a pseudo-model row
  (`gx10/v1/decide`). It is display only and never routable as a model.
  `kinds` labels a model id or a path key. The Models page then groups the
  provider's rows into one sub-section per kind. Without `kinds`, the table
  stays flat.
- **Auth** reuses the provider's `apiKey` for every upstream.
- **Failover health** is tracked per model, not per upstream. A failing
  upstream opens the breaker of each model that fails on it. A 401 or 403 from
  one upstream opens the breaker of the whole provider, see
  [Failover](#failover).

## Anthropic Messages API (`/v1/messages`)

`POST /v1/messages` serves Anthropic SDK clients — including Claude
Code — directly, in Anthropic's own Messages API request/response shape:
the inbound counterpart to the outbound-only Anthropic support the
unified routes already had. From model resolution through response
caching, usage accounting, and adapter-error handling, this route shares
one implementation with `/v1/chat/completions`
(`runMeteredCall`, `routes_unified.go`) — the same group authorization
(see [`GroupConfig`](#groupconfig)), [limits and
accounting](#limits-and-accounting), and [caching](#caching) semantics
apply. Only the wire shape and the client-facing error envelope are
specific to this route.

### Authentication

Anthropic SDKs authenticate with the `x-api-key` header, not
`Authorization: Bearer`. This route accepts **both** — the identical
credential lookup (`authStore.identify`, `auth.go`) every other route
uses already reads either header, `Authorization: Bearer` taking
priority if a request somehow carries both — so no separate credential
path exists for this route. A failed auth answers in Anthropic's own
error shape (`{"type":"error","error":{"type":"authentication_error",
"message":"..."}}`), never the OpenAI-shaped
`{"error":{"type":...,"code":...}}` every other route uses.

### Translation vs. passthrough

Behavior depends entirely on the resolved provider's configured `type`:

| Resolved provider `type` | Behavior |
|---|---|
| `anthropic` | **Passthrough.** The request reaches that provider's own `/v1/messages` endpoint untranslated. The gateway changes only `model` and removes a Gemini thought signature from tool ids. The response reaches the client BYTE-FOR-BYTE identical, with one exception: `"model"` is rewritten to the client's own requested alias, the same routing rewrite every route applies before any adapter call — not a translation of the response body. This is a real byte-level guarantee, not an approximation: every other field's value is copied from the upstream's raw bytes without ever passing through a Go value, so a JSON integer beyond `float64`'s exact range (inside, say, a `tool_use` block's arbitrary `input`) survives intact instead of being silently rounded. |
| `openai` or `gemini` | **Full bidirectional translation**, through the same `providerAdapter.chatCompletion` a `/v1/chat/completions` request against that provider already uses — its contract is OpenAI-shape in, OpenAI-shape out regardless of provider type. The Anthropic-shaped request is translated to OpenAI's shape before the call; that provider's OpenAI-shaped response is translated back to Anthropic's shape before it reaches the client. |

A few translation specifics worth knowing:

- **`anthropic-beta` is forwarded** to an `anthropic`-type upstream (a header of only commas and spaces is dropped; an
  explicit allowlist — `Authorization`, `x-api-key`, `Cookie`, and every
  hop-by-hop header are never forwarded, and the gateway's own credential
  injection always overrides whatever the allowlist copied), so Claude
  Code and the SDKs can still opt into 1M context, token-efficient
  tools, computer use, and other beta features through this route.
- **Images in a `tool_result`** follow all the tool messages, in one
  `user` message. The model that serves each attempt decides what happens
  to them. Images that a user sends directly in a message do not change.
  - `modelMeta.<model>.vision: false`, or the same value from discovery:
    the gateway does not send the images. A short text note tells the
    model that an image was omitted. The gateway logs a warning.
  - `modelMeta.<model>.vision: true`, or the same value from discovery:
    the gateway sends the images. A refusal gets one retry without them,
    as below, but the gateway does not remember it.
  - Unknown, on an `openai`-type provider: the gateway sends the images.
    If the upstream answers `400`, `413`, `415` or `422`, the gateway sends the
    request once more without them. It does the same for a `500` whose
    text names image or multimodal input. An answer that reports a context
    overflow gets no retry, so that a [smart router](#smart-routers) can
    move to a larger model. If the retry works and the error text says
    that the model or server takes no image input, the gateway remembers
    the provider and model for one hour and leaves the images out at once.
    Any other error text is not remembered, so the next request sends the
    images again. Each replica keeps this memory for at most 256 models
    of each provider. A refused call does not count as a provider failure.
  - The gateway drops an image whose source is not `base64` and logs a
    warning.
- **Anthropic server tools** (`web_search_*`, `web_fetch_*`,
  `code_execution_*`, `advisor_*`, `tool_search_tool_*` and `mcp_toolset`)
  run inside the Anthropic API and have no OpenAI equivalent. The gateway
  drops them and logs a warning. A tool that the client runs, such as
  `bash_*`, `text_editor_*`, `computer_*` or `memory_*`, goes to the model
  by name with an object schema. So does a tool of an unknown type. The
  gateway drops a typed tool without a name, such as `computer_toolset_*`.
- **A forced tool that does not exist.** A `tool_choice` of type `tool` can
  name no tool in `tools`. A `name` that is not a string also names no tool.
  The gateway drops that `tool_choice` and logs a warning. The log cuts each
  dropped field name to 128 bytes.
- **Stop reasons.** A `content_filter` finish gives `refusal`. A `length`
  finish with incomplete tool arguments gives `max_tokens` without that
  tool call.
- **Cache reads** of a translated provider appear in
  `cache_read_input_tokens`. `input_tokens` then excludes them.
- **Prompt-cache tokens are billed.** Anthropic's
  `cache_creation_input_tokens` and `cache_read_input_tokens` fold into
  the same combined prompt-token count every other route's budgets
  track, alongside `input_tokens` — not dropped, and not priced at a
  separate cache-tier rate.
- **`tool_result.is_error`** has no native OpenAI tool-message field.
  `content` — a string, Anthropic's content-block array form (Claude
  Code sends this), or absent — is normalized to a plain string first
  (OpenAI's own tool message requires one; a `null` content is
  rejected), then gets an `"Error: "` prefix, so an OpenAI-backed
  agentic loop still sees the failure signal regardless of which shape
  the client sent.
- **Reasoning models** (OpenAI's `o1`/`o3`/`o4`/`gpt-5` families) get
  `max_completion_tokens` instead of `max_tokens` — the field those
  models reject with a 400.
- **`thinking`** (Anthropic's extended-thinking config) has no OpenAI
  equivalent and is dropped when translating to an `openai`/`gemini`
  target; the gateway logs a warning naming the dropped field rather
  than discarding it silently.
- **`output_config.format`** of type `json_schema` becomes OpenAI's
  `response_format`, with the schema name `response` and without `strict`.
  The gateway drops every other part of `output_config`, for example
  `effort`, and logs a warning. It also drops the format for a `gemini`
  provider when the request has tools, because Gemini 2.5 refuses both.

### Streaming

Set `"stream": true` and the route answers with the Anthropic Messages
event stream (`text/event-stream`). Any value other than `false`, `null`
or an absent key counts as streaming. The gateway flushes each event as
it arrives and never buffers the whole stream.

- **`openai` and `gemini` providers:** the gateway asks the upstream for a
  stream with `stream_options.include_usage: true` and translates each
  chunk. The client sees `message_start`, then one
  `content_block_start`/`content_block_delta`/`content_block_stop` group
  per block, then `message_delta` (stop reason, token usage) and
  `message_stop`. Text arrives as `text_delta`. Each OpenAI tool call
  becomes a `tool_use` block whose arguments arrive as
  `input_json_delta`. The stop reason uses the same mapping as a
  non-streaming answer. `message.model` is the model the client asked
  for. OpenAI reports prompt tokens only in its last chunk, so
  `message_start` carries `input_tokens: 0` and `message_delta` carries
  the real `input_tokens` and `output_tokens`.
- **`anthropic` providers:** the gateway relays each upstream event
  unchanged, except that `message.model` in `message_start` becomes the
  model the client asked for. An upstream `error` event reaches the
  client as is.
- **Billing** uses the stream's own usage: the last OpenAI usage chunk,
  or the `message_start` input and cache tokens plus the `message_delta`
  output tokens for an Anthropic stream. A stream that reports no usage
  is accounted like a stream on `/v1/chat/completions`.
- **Errors:** an upstream error before the stream starts gets the normal
  Anthropic JSON error. After the stream starts, the gateway sends
  `event: error` with `{"type":"error","error":{"type":"api_error",...}}`
  and ends the stream without `message_stop`.
- Streams are never cached.

#### Ping events

On a translated stream (`openai` and `gemini` providers) the gateway sends
`event: ping` while it has sent no event for `messages.pingInterval` (default
`15s`). Set `0` to send no pings. An `anthropic` provider stream passes
through, with the pings of the provider only.

- The first ping can only follow `message_start`. The gateway sends nothing
  before the first upstream byte, so failover and an error status stay
  possible. A long silence before that byte gets no ping.
- A ping does not count as tokens, as the first byte or as upstream activity.
  It does not reset the upstream idle timeout.
- As a Traefik plugin, pings do not reach the client on time, because the
  [plugin cannot flush](#known-limitations) events.

### Route takeover

On a deployment running `passthroughUnknown: true`, `POST /v1/messages`
used to fall through to `next` (the router's own backing service) before
this route existed — nothing in this plugin recognized the path. Now the
gateway intercepts it unconditionally: `next` is never reached for this
path again, regardless of `passthroughUnknown`. This is intended — the
whole point of this route is for the gateway itself to answer
`/v1/messages` — but it is a real behavior change for any deployment
currently proxying `/v1/messages` downstream through
`passthroughUnknown`. Route that traffic elsewhere, or expect the
gateway to answer it directly, before upgrading.

### Token counting

`POST /v1/messages/count_tokens` uses the same authentication, model access,
aliases and provider resolution as `/v1/messages`. The answer is
`{"input_tokens": N}`.

| Resolved model | Answer |
|---|---|
| A provider of type `anthropic` | The gateway forwards the request to the native endpoint of the provider. It changes only `model` and removes a Gemini thought signature from tool ids. |
| Any other provider type | A local estimate: one token for each four bytes of text in `system`, `messages` and `tools`, plus 1000 tokens for each image. |
| A [smart router](#smart-routers) name | The same local estimate. The router picks a model only for a real request. |

The estimate is not the count of the model. Use it only as a guide.

A count writes no session, no pin and no router statistic. It costs nothing
against a budget or a token window. It does not count against the request
limits of real requests, so a client that counts often does not lose quota.
Count requests have their own allowance: the `requestsPerMinute` value of the
user and of each group, held in the memory of each replica. A call above it
gets `429`.

Set `messages.countTokens: false` to remove the route. The path is then an
unknown route: `404`, or the next handler with `passthroughUnknown: true`.

## Rerank endpoint

`POST /v1/rerank` follows the same pipeline as `/v1/chat/completions` —
auth, model routing, group authorization, limits, adapter call, usage
logging, failover and smart router pools declared with `models` — and takes
the llama.cpp / vLLM / Jina / Cohere request shape:
`{"model", "query", "documents", "top_n", "return_documents"}`, where each
document is a string or an object with a `text` field. It answers
`{"object": "list", "model", "results": [{"index", "relevance_score",
"document"}]}`, sorted by score descending and cut to `top_n`. A malformed
request (no `query`, empty `documents`, a document with no text, a bad
`top_n`) is a **400** before any upstream call. An `openai`-type provider
forwards the body to `{baseUrl}/v1/rerank` and relays the answer; the
`workers-ai` dialect (above) translates to Cloudflare's native run endpoint.
Anthropic and Gemini answer **501** — neither has a rerank API. The route is
kind `reranking`, so `limitExemptKinds: ["reranking"]` exempts it exactly as
`"embedding"` exempts `/v1/embeddings`, and `cache.embeddings` also caches
its answers.

## Image and audio endpoints

`POST /v1/images/generations`, `POST /v1/audio/speech`, and
`POST /v1/audio/transcriptions` follow the same pipeline as
`/v1/chat/completions` — auth, model routing, group authorization, limits,
adapter call — minus response caching and token/cost accounting (below).

> **Upgrading from v0.1**: these three routes are now handled by the
> gateway unconditionally. They are matched and served before
> `passthroughUnknown` is ever consulted, so a request to any of them
> **never** falls through to `next` — not even with `passthroughUnknown:
> true`. If a v0.1 deployment pointed its router's backing service at one
> of these exact paths and relied on passthrough to reach it, that backend
> must move to a different path before upgrading.

| | `openai`-type | `gemini` | `anthropic` |
|---|---|---|---|
| `images/generations` | Native forward. | Translated to Imagen's `:predict` (below). | **501**. |
| `audio/speech` | Native forward; the binary response is streamed to the client as it arrives. | **501** — no OpenAI-compatible text-to-speech endpoint. | **501**. |
| `audio/transcriptions` | Native forward; see below for how the multipart body is forwarded. | **501** — no OpenAI-compatible speech-to-text endpoint. | **501**. |

- **Model routing**: `images/generations` and `audio/speech` read `model`
  from the JSON request body. `audio/transcriptions` reads it from the
  multipart request's `model` form field instead — the field can appear
  in any position among the request's parts, and a body with more than
  one `model` field is a **400**.
- **Multipart part headers**: each part must have exactly one
  `Content-Disposition` header of type `form-data`. It must have a non-empty
  `name` and no `name*` parameter. If not, the request gets **400**.
- **Multipart forwarding**: when the client's `model` field already
  equals the resolved upstream model id (a bare id, the common case), the
  original multipart body is replayed byte-for-byte, unchanged. When it
  does not — a provider-prefixed id (`openai/whisper-1`) or another alias
  resolves to a different upstream model string — the body is rebuilt
  with every other part copied verbatim and only the `model` part's value
  rewritten, so the alias never reaches the real provider. The rebuilt
  body uses a new multipart boundary; the client's exact boundary is not
  preserved, only an equivalent body.
- **Gemini image translation**: `{model, prompt, n, size,
  response_format}` maps to Imagen's `{instances:[{prompt}], parameters:
  {sampleCount, aspectRatio}}`. `size` maps to `aspectRatio`:
  `1024x1024`/`512x512` → `1:1`, `1792x1024` → `16:9`, `1024x1792` →
  `9:16`; an absent `size` defaults to `1:1`; any other value is a
  **400**. `response_format: "url"` is a **400** — the gateway stores
  nothing to host a URL from. A truthy `quality` or `style` is a **400**,
  the same convention chat's translators use for an unsupported field.
  Imagen's `predictions[].bytesBase64Encoded` maps back to OpenAI's
  `data[].b64_json`.
- **Never cached**: image and audio responses are excluded from the
  response cache (`cache.enabled`) regardless of its configuration.
- **Accounting**: request counters (`requestsPerMinute`/`requestsPerDay`)
  increment the same as any other route. Token counters never move, and
  cost is always recorded as 0 — images and audio are not
  cost-accounted.
- **Body limits**: `images/generations` and `audio/speech` share a 10MiB
  JSON cap — no longer the unified `chat/completions`/`embeddings`
  routes' own cap, which is narrower (4MiB, see below); the media routes
  kept the original 10MiB. `audio/transcriptions` enforces the same
  10MiB cap explicitly, returning **413** over it — unlike an oversized
  JSON body, which is silently truncated into a parse failure, a
  truncated multipart body can still parse a valid prefix and would
  forward cut-off audio upstream if it were not rejected outright.
- **Retry** (above) applies to all three the same as chat/embeddings; a
  streaming `audio/speech` response is retried only before the first
  response byte reaches the client, the same zero-bytes rule as chat's
  streaming path.

## Admin

A read-only dashboard and JSON API for operational visibility — providers,
groups, model aliases, per-user/per-group/total usage against configured
limits, usage charts, and a fleet-wide feed of rate-limit/budget/upstream
events. No mutation of any kind; config
stays owned by GitOps/Traefik as usual. Off by default (`admin.enabled:
false`, or the `admin` block omitted entirely): none of the routes below
are registered at all, and a request to any of them falls through to the
plugin's existing 404/`passthroughUnknown` handling.

The dashboard itself is a small Vue 3 + Pinia + Chart.js single-page app
([`webui/`](webui/)), built once with `vite build` and baked into the
plugin as generated Go source (`admin_assets_gen.go` — see
[Development](#development)); nothing under `webui/` is needed at runtime
or in CI.

- **Enabling it**: set `admin.enabled: true`, then flag at least one user
  `admin: true` (`UserConfig.admin`) so someone can actually reach
  `/admin/api/*`. An admin user is otherwise ordinary — their own keys,
  group, and limits still apply everywhere except the admin routes
  themselves (see "Admin traffic is never counted" below).
- **`GET /admin`** serves the built app's `index.html` shell, and
  **`GET /admin/assets/{hashedname}`** serves its content-hashed JS/CSS.
  Both are deliberately served **with no authentication at all** once
  `admin.enabled` is true (disabled still falls through to the same
  404/`passthroughUnknown` handling described above): a browser navigating
  straight to the URL has no way to attach a custom `Authorization` or
  `x-api-key` header, so gating the page itself would make it unreachable
  from a browser in the first place. This is safe because the shell and
  its assets carry **zero data of their own** — every value is fetched
  client-side from the JSON routes below, which stay fully gated — and the
  built JS/CSS is exactly what `vite build` emits from `webui/`, publicly
  inspectable by any admin dashboard user already. Each asset response
  carries a long-lived `Cache-Control: public, max-age=31536000,
  immutable` (the hash in the filename changes whenever the content does,
  so a cached response never goes stale); an unrecognized asset name is a
  `404` in the same error envelope every other unknown route returns.
- **Browser key-entry flow**: the page reads an admin API key from the
  current tab's `sessionStorage` (a Pinia store owns this). Absent a
  stored key, or on any `401`/`403` from a JSON route, it shows an inline
  key-entry form instead of the dashboard. A submitted key is kept **only
  in `sessionStorage`** — never a cookie, `localStorage`, or any
  persistent store — so it disappears when the tab closes, and it is sent
  only as the `x-api-key` header on this page's own `/admin/api/*`
  fetches.
- **`GET /admin/api/overview`** and **`GET /admin/api/usage`** share one
  gate: unauthenticated → 401, authenticated non-admin → 403, admin →
  serve. `overview` returns the provider list, groups, the configured
  model alias table (`alias`/`target` pairs, sorted by alias — see
  [Model aliases](#model-aliases)), redis/cache/retry status (`retry`'s
  `enabled`/`attempts`/`backoff` are the EFFECTIVE values after
  [Retry](#retry)'s own defaulting, not the raw config — `attempts` and
  `backoff` are both omitted when retry is disabled), the plugin version
  string, and three process-identity/health fields: `replica` (this
  process's own id — `os.Hostname()`, falling back to the `HOSTNAME`
  environment variable, then the literal `"unknown"`, so it is never
  empty; **caveat**: under Kubernetes `hostNetwork: true`, every pod on a
  node shares the node's own hostname, so `replica` no longer uniquely
  identifies one gateway instance), `instance` (the plugin instance name
  Traefik passed to `New`'s own `name` argument), and `warnings` (every
  configuration warning logged while this process was constructed —
  `metrics.path` colliding with another route or sitting under a reserved
  prefix, a `cache.ttl` of zero or negative, a bare model id served by
  more than one provider, and `failover.maxAttempts` × `retry.attempts`
  multiplying out to many outbound calls for one admitted request — always
  an array, never `null`, capped at 50 entries with any excess counted in
  the sibling `warningsDropped` field, omitted when nothing was dropped; a
  warning logged after construction finishes, from ordinary request
  handling, is never collected here, only written to the plugin's own log
  output). Each provider entry also carries `discoveryEnabled`
  (the configured `discovery` flag, so the dashboard can tell "discovery
  is off" apart from "discovery is on but has not refreshed yet" — both
  otherwise show the identical zero `lastRefresh`), `attemptsDay`/
  `failuresDay`/`attemptsMinute`/`failuresMinute` (the provider's own
  current-window success-rate counters — see [Limits and
  accounting](#limits-and-accounting)), `modelRates` (the identical
  `attemptsDay`/`failuresDay` pair per known model, keyed by model id — no
  per-model minute figures, since nothing displays them; the dashboard's
  per-model badge falls back to a day-window-only detail instead), and
  `modelMeta` (the resolved context window and cost per known model —
  see [Model metadata](#model-metadata)), and `healthState`/`openUntil`
  (the discovery circuit breaker's current state — `"closed"`, `"open"`,
  or `"half-open"` — and, while open, when it will next attempt a
  half-open probe; see [Provider health](#provider-health-discovery-circuit-breaker)).
  `openUntil` is the zero time when `healthState` is not `"open"`. Each
  alias entry carries its own `modelMeta` too. `usage`
  returns every user's and every group's
  current-window counter values — `requestsPerMinute`, `tokensPerMinute`, `requestsPerDay`,
  `rejectionsPerDay` (every `checkAndCount` rejection attributed to this
  scope today — fleet-wide via the shared store, folded into the same
  round trip the rejection itself already pays, so it costs no extra
  read; a user's, group's, and the `total` row's own `rejectionsPerDay`
  are all incremented together on one rejection, so the `total` row
  answers "how many rejections today, across everyone" directly),
  `tokensInPerDay`/`tokensOutPerDay`, `tokensInPerMonth`/
  `tokensOutPerMonth`, `costPerDayMicroUsd`, `costPerMonthMicroUsd`,
  `lastSeen` (unix seconds of this scope's most recent admitted request;
  `0` when never seen or unknown — see [Statistics: always-on vs
  opt-in](#statistics-always-on-vs-opt-in) for the write side) —
  alongside their configured limits, plus one extra `total` row: the
  synthetic all-traffic scope (see [Limits and accounting](
  #limits-and-accounting)), limits always `null`. A group row also carries
  its configured `providers`/`models`/`mcpServers`/`agents` access lists,
  omitted when unrestricted. `overview` also carries `features`
  (`{"userModelStats","latencyStats","cacheStats","lastSeen","failover"}`,
  every value a `bool` — which of the new statistics families this
  Gateway currently exposes; `GET /admin/api/config` and every
  `stats_read.go` endpoint's own feature-gated `404` echo the identical
  struct, so the dashboard gates a whole page section on one flag without
  guessing at a second endpoint's availability) and `pricing`
  (`{"override","builtin","litellm","free","unpriced"}`, every value an
  `int` — the live model catalog's row count by billing price source,
  summing to the catalog's total model count; a one-glance "how much of
  my fleet is actually priced" figure for the dashboard's Home page,
  without a second round trip to `GET /admin/api/catalog`). Polled every
  5 seconds by the dashboard's shared background store (`stores/
  dashboard.ts`) for as long as the app is open — a single poll behind
  every page, not scoped to whichever one is showing (the redesign
  renamed the old flat "Providers"/"Usage" tabs — see
  [Dashboard](#dashboard)).
- **`GET /admin/api/usage/history`** returns a bucketed series for one
  scope/metric/window. Predates the admin dashboard redesign; kept for
  API stability, but the dashboard itself no longer calls it — `GET
  /admin/api/usage/series` (below) superseded it as the redesigned
  dashboard's own multi-scope time-series source. Query parameters:
  - `scope`: `user:{id}`, `group:{id}`, `model:{provider}/{model}`, or the
    literal `total`.
  - `metric`: `req`, `tokin`, `tokout`, or `cost`.
  - `window`: `hour`, `day`, or `month`.
  - `span` (optional): number of buckets, oldest-first, inclusive of the
    current (possibly partial) bucket. Defaults to the window's max —
    `48` for `hour`, `35` for `day`, `13` for `month` — and a larger
    value is a `400`.

  An unrecognized `scope`/`metric`/`window`, or an out-of-range `span`,
  is `400`; a `user`/`group` id that names no configured entity — or a
  `model` id outside the live catalog — is `404`; the configured store
  being unreachable is `503` (a chart must never read an outage as "zero
  usage"). Response shape:
  `{"scope","metric","window","points":[{"bucket":"2026082114","value":123},...]}`.
- **`GET /admin/api/usage/models`** ranks models by usage — the data
  source for the Spend page's model breakdown and the Models page's
  catalog table. Query parameters:
  - `metric`: `req`, `tokin`, `tokout`, or `cost`.
  - `window`: `hour`, `day`, or `month`.
  - `limit` (optional): 1-100, default 20.
  - `span` (optional): number of buckets, ending at and including window's
    current (possibly partial) bucket, summed into each model's `value` —
    the identical span convention `usage/history` uses. Empty means `1`
    (the window's current bucket alone — this endpoint's original,
    pre-`span` behavior, unchanged for a caller that never passes it),
    otherwise an integer from `1` to the window's own max (`48`/`35`/`13`
    for `hour`/`day`/`month` — see `usage/history`'s own `span` entry
    above), and a value outside that range is `400`.
  - `prefix` (optional): narrows the catalog to model ids that start with
    it — applied BEFORE the store is read and before `limit` caps the
    result, so a search narrowed to one provider's own ids (`id`s look
    like `provider/model`) never pays a catalog-sized read for ids the
    prefix already excludes, and `limit` caps the FILTERED set's own
    top-N rather than silently returning fewer than `limit` matches. Up
    to 256 bytes; longer is `400`. Empty (the default, and what the
    redesigned dashboard always sends — it filters client-side instead,
    below) ranks the whole catalog. A prefix that matches nothing is not
    an error, just an empty `models` array. The Models page's own search
    box (`q`) and provider narrowing instead filter the already-fetched,
    unfiltered response client-side (`lib/model-filter.ts`, joined
    against `GET /admin/api/catalog` and `GET /admin/api/performance` in
    `ModelCatalogTable.vue`) — a harmless server round trip either way at
    the fleet sizes this plugin targets, and simpler than keeping a
    second server-side query in sync with the global scope filter.
  - `detail` (optional): `1` or `true` adds `requests`, `tokensIn`,
    `tokensOut`, `costMicroUsd` and `free` to every entry, and includes a
    model when ANY of those four totals is non-zero, not only the ranked
    `metric`. A free model with traffic therefore appears even under
    `metric=cost`, with `value` `0`. In detail mode ties break on
    `requests` descending, then `id`. `free` is `true` when a `modelMeta`
    entry marks the model free, or when its resolved price is known and
    both per-1M prices are `0`. Empty, `0` or `false` (the default) keeps
    the response exactly as described below; any other value is `400`.
    Detail mode (admin dashboard redesign) also adds `priceSource`
    (`billingPriceSource`'s own `"override"`/`"builtin"`/`"litellm"`/
    `"free"`/`"unpriced"` classification — the same vocabulary `GET
    /admin/api/catalog`'s `priceSource` uses) and `r402` (how many
    requests for this model were refused as unpriced under a caller's
    cost budget over the requested span) — `r402` is ALWAYS present in
    detail mode, regardless of whether the response cache is configured
    (it has nothing to do with caching), and is read over the SAME
    `window` the request asked for: model-scoped `r402` counters exist at
    both `hour` and `day`, so `window=hour`/`window=day` read it exactly;
    `window=month` has no `r402` bucket of its own and converts to the
    exact covering `day` buckets instead (calendar-aligned, so this is
    exact, not an approximation — bounded by `day`'s own retention).
    `cacheHits` and `cacheSavedMicroUsd` are added too, but only when
    `features.cacheStats` (the response cache is configured) AND `window`
    is `day` or `month` — omitted for `window=hour` as well as when the
    cache is unconfigured: a model's cache counters only ever have a
    `day` bucket (never `hour`), so an hour-window value cannot be
    recovered without also counting hours outside the requested range: no
    exact answer exists, so none is given. `window=month` converts to the
    covering `day` buckets, the same way `r402` does. The dashboard's
    Models tab always sends `detail=1`, ranks by requests by default, and
    lists every column in a table under the chart, with a "free" badge
    instead of `$0`.
  - `offset` (optional): shifts the span this many whole window-steps
    back from now, for a period-over-period comparison read — `0`
    (default) is this endpoint's original, pre-`offset` behavior
    unchanged; the resolved value is echoed back as `offset` (an integer
    from `0` to the window's own max minus `span`, else `400`).

  Response shape:
  `{"metric","window","span":1,"offset":0,"models":[{"id":"uni/qwen3-next","value":4100},...]}`
  (`span`/`offset` echo the resolved values — always present, even when
  the request carried no `?span=`/`?offset=` of its own), sorted by
  `value` descending, ties broken on `id` ascending so a ranking stays
  stable between polls. **Only models with non-zero usage are returned**
  — a catalog runs to hundreds of models, so an empty `models` array means
  "nothing used in this window", never "nothing configured". Validation
  mirrors `usage/history`: a bad `metric`/`window`/`limit`/`span`/
  `prefix`/`offset` is `400`, an unreachable store is `503`.

  Each `id` is the canonical `provider/model` of the provider that
  actually **served** the request, so a request that failed over is
  attributed to the provider that answered it, and one bare model id
  reachable through two providers ranks as two separate rows. Per-model
  counters are written after the response (that is the first point at
  which the serving model is known), which is also why a passthrough reply
  whose upstream reports no model id is counted for its user, group and
  total but for no model. The media routes (`/v1/images/generations`,
  `/v1/audio/speech`, `/v1/audio/transcriptions`) write the per-model
  request counter on a successful (2xx) response too — never tokens or
  cost, since media calls are not token- or cost-accounted.
- **`GET /admin/api/usage/series`** (admin dashboard redesign) is the
  redesigned dashboard's own time-series source — one or more scopes'
  bucketed history for a single metric/window/span/offset, in one
  batched store read, replacing per-scope charting with a single request
  the Spend/Consumers/Models/Reliability pages all share. Query
  parameters:
  - `scope` (repeated, 1-100): `total`, `user:{id}`, `group:{id}`,
    `model:{canonical}`, `provider:{name}`, or `provmodel:{canonical}`.
    An unrecognized scope, or one naming an entity that does not exist,
    is skipped and listed in the response's `unknown` array rather than
    failing the whole request; absent entirely is `400`, more than 100 is
    `400`.
  - `metric`: which metric is valid depends on the scope kind —
    `user`/`group`/`total` accept `req`/`tokin`/`tokout`/`cost` (any
    window) plus `rej` (hour/day only); `total` additionally accepts
    `chit`/`cmiss`/`csave`/`r402` (hour/day only); `model` accepts
    `req`/`tokin`/`tokout`/`cost` (any window) plus `chit`/`csave`/`r402`
    (day only); `provider` accepts `attempt`/`fail`/`timeout`/`fover`
    (hour/day); `provmodel` accepts `attempt`/`fail` (hour/day). A
    metric outside its scope kind's own set is `400 "unknown metric for
    scope kind"`.
  - `window`: `hour`, `day`, or `month`.
  - `span`/`offset`: the same convention `usage/models` uses above.

  Response shape: `{"metric","window","span","offset","buckets":[...],
  "series":[{"scope","points":[...]}],"unknown":[...]}` — `buckets` is
  oldest-first bucket labels shared by every series; `unknown` is always
  an array, never `null`. A key-count estimate over `adminMaxKeysPerRequest`
  (below) is `400` before any store read; an unreachable store is `503`.
- **`GET /admin/api/usage/totals`** (admin dashboard redesign) ranks
  entities of one kind by their totals over a span — the Home page's
  top-users/top-models cards, and the Spend page's group→user attribution
  drill-down. Query parameters:
  - `kind`: `user`, `group`, `usermodel`, `modeluser`, or `targetcaller`.
  - `window` (default `day`): `user`/`group` accept `hour`/`day`/`month`;
    `usermodel`/`modeluser`/`targetcaller` accept only `day`/`month`.
  - `span` (default `1`), `offset` (default `0`): the same convention
    `usage/models` uses above.
  - `metrics` (optional, comma list): defaults to every metric `kind`
    allows — `req`/`tokin`/`tokout`/`cost` for `user`/`group`/`usermodel`/
    `modeluser`, `req` only for `targetcaller` (target requests carry no
    token/cost dimension — see [MCP and A2A](#mcp-and-a2a)); an unknown or
    duplicate entry is `400`.
  - `limit` (optional, default 200, 1-1000): rows beyond it are dropped,
    with `truncated: true` on the response.
  - `group` (optional, `kind=user` only): narrows to one group's members.
  - `user` (required for `kind=usermodel`), `model` (required for
    `kind=modeluser`), `target` (optional for `kind=targetcaller`, either
    `mcp/{name}` or `agent/{name}` — omitted ranks every configured
    target × every user).
  - `usermodel`/`modeluser` answer `404 "per-user-model statistics are
    not enabled (admin.stats.userModel)"` when that stat is off — checked
    only AFTER every other parameter is already known valid, so a
    malformed request always reports what is actually wrong with it
    rather than a blanket "feature disabled". A `usermodel` read narrows
    the model catalog down to models with ANY recent usage first (a
    single-metric read over covering month buckets), before ever reading
    a per-user counter for one — the catalog can run to hundreds of
    models, while a real user typically used only a handful.

  Response shape: `{"kind","window","span","offset","metrics":[...],
  "rows":[{"id","values":{"req":123,...}}],"truncated"}` — an all-zero
  row (across every requested metric) is dropped before ranking; rows
  sort by the first requested metric descending, ties by `id` ascending.
  `id` is a plain name for `user`/`group`, a canonical `provider/model`
  id for `usermodel`, a user name for `modeluser`, or
  `"mcp/{target}/{caller}"`/`"agent/{target}/{caller}"` for
  `targetcaller`. A key-count estimate over `adminMaxKeysPerRequest` is
  `400`; an unreachable store is `503`.
- **`GET /admin/api/performance`** (admin dashboard redesign) reports
  provider/model availability and, when `admin.stats.latency` is on,
  latency percentiles — the Models page's per-row p50/p95 columns and the
  Reliability page's fleet-wide provider panel. Query parameters:
  - `kind`: `provider` or `model`.
  - `window`: `hour` or `day` only (a latency percentile over a month is
    not actionable enough to justify the extra retention this endpoint
    would need).
  - `span`/`offset`: the same convention `usage/models` uses above.
  - `id` (repeated, optional, up to 50): which entities to report.
    Omitted defaults to every configured provider (`kind=provider`) or
    the top 50 models by request count over the span (`kind=model`).
  - `series` (optional, `0` or `1`): `1` returns bucket-by-bucket figures
    for exactly one `id` instead of one summed row per `id` — `400` when
    `series=1` and `id` does not name exactly one entity.

  `rows` is always present in the response, never `null` — one row per
  `id` in the default (`series=0`) mode, or an empty array in `series=1`
  mode (whose own figures land in `buckets`/`points` instead).
  `attempts`/`failures` (and, for `kind=provider`, `timeouts`/
  `failovers`) are always present; `count` is also always present (`0`
  means no recorded sample, whether because `admin.stats.latency` is off
  or the entity simply has none in the span — its JSON field carries no
  `omitempty`). `p50Ms`/`p95Ms`/`p99Ms`/`ttfbP50Ms`/`ttfbP95Ms` are the
  ones present only when `admin.stats.latency` is on AND that entity has
  at least one recorded sample in the span (a `nil` percentile is "no
  data", never a fabricated `0`) — computed
  server-side by linear interpolation within a latency histogram bucket
  (the same 13 bounds `latencyBucketBounds`, [Metrics](#metrics), uses,
  0.1s to 600s, plus one overflow bucket); an observation that landed in
  the overflow bucket reports `overflow: true` with its percentile
  clamped to `600000` (the largest bound in milliseconds — a true value
  past that point is unknown by construction). `latencyEnabled` on the
  response echoes whether `admin.stats.latency` is on, so the dashboard
  can render "latency not enabled" once rather than per row. A key-count
  estimate over `adminMaxKeysPerRequest` is `400`; an unreachable store
  is `503`.
- **`GET /admin/api/catalog`** (admin dashboard redesign, on-demand —
  the Models and Reliability pages' own 5-minute-stale data source, not
  polled with `overview`) returns every configured provider's full model
  catalog: id, context window, per-1M-token prices, `priceSource`
  (`billingPriceSource`'s own `"override"`/`"builtin"`/`"litellm"`/
  `"free"`/`"unpriced"` classification — the actual billing resolution a
  real request gets, distinct from the display metadata `overview`'s
  `modelMeta` already carries: a model can have a discovery-captured
  context window with no configured price at all), `displayFree` (a
  `":free"`-suffixed model id with no configured price — billing
  unchanged, display-only), and its configured aliases — plus the same
  alias table `overview` carries. Needs no counterStore round trip at
  all: every field is either static configuration or the registry's own
  discovery state, read from the identical snapshot `overview` reads.
- **`GET /admin/api/consumers`** (admin dashboard redesign, on-demand)
  returns every active user and every configured group for the Consumers
  page's directory and access-matrix views. A user row's `source` is
  `"inline"` or `"file"` (which config block actually defined this user —
  see [Users file format](#users-file-format)); `providers`/`models` are
  that user's own personal grant, when configured (see [Model
  routing](#model-routing)); `admin` is that user's own `admin: true`
  flag. A group row carries its configured access lists (`providers`/
  `models`/`mcpServers`/`agents`/`passthroughPaths`) AS CONFIGURED, plus
  two RESOLVED views against the live catalog: `allowedProviders` (every
  currently catalogued provider name this group can reach at all, never
  `null`) and `modelAccess` (per provider, `{"allowed","total"}` model
  counts — computed via the identical `allowsProvider`/
  `allowsProviderModel` check a real request's own authorization uses, so
  this view can never disagree with what the proxy actually enforces). A group row
  also has `visibleModels`: each name that a member of this group alone
  sees at `/v1/models`. Each entry has `id`, `kind` (`router`, `alias` or
  `model`) and `provider` (not present for a router). The "Models by group"
  view of the Users & groups page uses this field.
  `usersFile` names the configured users-file PATH only — its contents
  are never read or exposed here (see [Users file format](
  #users-file-format)).
- **`GET /admin/api/config`** (admin dashboard redesign, on-demand) is
  the Config page's own read-only source: the live configuration,
  redacted, plus the same `warnings` array `overview` carries and the
  same `features` flags every stats endpoint echoes. `config` is `g.cfg`
  round-tripped through JSON and walked recursively — every `apiKey`/
  `password` JSON key redacted (an `"env:NAME"`/`"file:/path"` indirection
  is kept verbatim, since it names WHERE the secret is, not the secret
  itself; any literal value is replaced with `"[redacted]"`), every
  `baseUrl`/`url` JSON key passed through the same userinfo/query-string
  stripping `overview`'s own provider `baseUrl` already applies. A
  redaction failure (not expected on any real running Gateway) degrades
  to an empty `config` map with a warning appended, never a `500`. The
  Config page renders this as read-only YAML (`lib/yaml-emit.ts`) — see
  [Dashboard](#dashboard) below for the change-helper that turns an
  intended edit into a paste-ready config snippet; this endpoint itself
  has no write counterpart of any kind.
- **`GET /admin/api/events`** (F3, v0.3 dashboard task) returns this
  deployment's most recent operational events — rate-limit/budget
  rejections and upstream/timeout/unpriced/capacity signals — for the
  dashboard's "Events" tab. Same gate as every route above; never calls
  `checkAndCount` either. Query parameter: `limit` (optional), empty
  means `50`, otherwise an integer from `1` to `200` inclusive, else
  `400`.

  Response shape:
  `{"events":[{"time","replica","instance","user","group","model","provider","route","kind","message","status"},...],"source","replica","capacity":200,"degraded"}`,
  newest first, `events` always an array, never `null`.
  `instance`/`user`/`group`/`model`/`provider`/`status` are each omitted
  when not applicable to the event's own kind. `kind` is one of
  `rate_limit`/`budget` (a `checkAndCount` rejection that also increments
  `usage`'s own `rejectionsPerDay` for the violated scope and for
  `total`, in the same round trip), `store_down` (a rejection because the
  configured store itself was unreachable — never counted toward
  `rejectionsPerDay`, since there was nothing to increment it in),
  `upstream`, `timeout`, `unpriced` (a model with no configured price,
  cost recorded as `0`), or `capacity` (the body-admission semaphore
  refusing a request before it is even attributed to a user — this is
  the one event kind recorded with no `user`/`group` at all). `route` is
  one of `chat/completions`, `embeddings`, `messages`, `images`,
  `audio/speech`, `audio/transcriptions`, `passthrough`, `mcp`, `a2a`,
  `mcp-federated`, `pricing`, or `capacity`.

  Events are kept in two places: an in-process ring buffer (`capacity`
  entries, oldest overwritten first — every event always lands here,
  regardless of Redis) and, when Redis is configured and currently
  reachable, best-effort mirrored onto a shared, capped Redis list (key
  `llmgw:events`, one `LPUSH` of the new entry plus an `LTRIM` to
  `capacity - 1` entries in the same pipelined round trip — no separate
  expiry; the list is bounded by size alone) so a dashboard reading
  through **any** replica in a multi-instance deployment sees every
  replica's own events, not just the one it happened to poll. The mirror
  is throttled to 50 pushes/second/replica — a rejection or failure storm
  must never turn it into an unbounded write amplifier against the
  shared store — the local ring is never throttled. `source` is
  `"redis"` when this read was actually answered from that shared list,
  or `"replica"` when it fell back to this replica's own local ring
  instead (Redis not configured at all, currently latched down, or this
  particular read failed); `degraded` is `true` only for the latter two
  cases — a plain "Redis was never configured" read is ordinary
  operation, not degradation, and stays `false`. `replica` at the
  response's top level is always this answering replica's own id
  (`overview.replica`, above), regardless of which replica's events are
  actually being shown.
- **`GET /admin/api/targets`** returns every configured MCP server and
  agent for the dashboard's "MCP & Agents" tab:
  `{"mcpServers":[...],"agents":[...]}`, each entry
  `{"name","url","access","counters","health"}`. `url` has any userinfo/query
  string stripped, same as a provider's `baseUrl` in `overview`. `access`
  is the list of group names actually allowed to reach that target,
  computed via the identical glob match `mcpServers`/`agents`
  authorization itself uses (`GroupConfig.mcpServers`/`agents`), so this
  view can never disagree with what the proxy enforces; `null` when
  every configured group can reach it, `[]` when no group can. `counters` is
  `requestsPerMinute`/`requestsPerDay`/`requestsPerMonth` — requests
  only, no tokens or cost (see [MCP and A2A](#mcp-and-a2a) for why).
  `health` is `{"state","lastCheck","lastError","consecutiveFailures","latencyMs","source"}`
  — see [MCP and A2A](#mcp-and-a2a)'s "Target health" section for the
  full contract. `state` is `"unknown"`, `"healthy"`, or `"unhealthy"`,
  and `consecutiveFailures` is always present. Every other field is
  omitted only while this target has never once been observed; `state`
  alone does not decide the omission, since `"unknown"` also covers a
  target that has been observed but has not yet succeeded, and that case
  keeps every field. This route always reads existing state; when
  `targetHealth.enabled`, it additionally triggers a background probe
  sweep when one is due, so the response itself never waits on that
  sweep. Polled every 5 seconds, in the same batch as `overview` and
  `usage`.
- **What's exposed**: provider names, types, base URLs (with any
  userinfo/query string stripped before it's ever echoed), model counts,
  discovery status, group/user names, membership, limits, MCP/agent
  target names/URLs/access, live usage counters, and — via `GET
  /admin/api/config` — the redacted config tree itself. **Never
  exposed**: API keys (not even digests), provider keys, the Redis
  password, or users-file path contents — every secret-bearing field is
  redacted from every response (see `GET /admin/api/config`'s own
  redaction rules above).
- **Admin traffic is never counted**: none of the twelve `/admin/api/*`
  JSON routes call `checkAndCount` — admin polling never moves any
  user's or group's `requestsPerMinute`/`requestsPerDay` counters, and
  usage statistics reflect real LLM traffic only (operator directive: an
  admin dashboard tab left open, however aggressively it polls, must
  never itself distort the numbers it displays). The direct consequence:
  an admin's own `requestsPerMinute`/`requestsPerDay` limit, if
  configured, is never enforced against admin-route traffic either — an
  admin key holder can poll any of the twelve routes as fast as they
  like. This is an accepted trade-off, not an oversight: these are
  admin-gated, cheap reads, and an admin holder polling aggressively is a
  self-inflicted, not a shared, resource cost. `GET /admin` and
  `GET /admin/assets/*` count nothing either, for the simpler reason that
  they are unauthenticated — there is no identified user to count a
  request against.
- **Response headers**: all twelve JSON routes set
  `X-Content-Type-Options: nosniff` and `Cache-Control: no-store`; every
  hashed asset sets `X-Content-Type-Options: nosniff` and its own
  immutable `Cache-Control` (above). Every one of these routes — `GET
  /admin`, every hashed asset, and the twelve JSON routes — shares one
  `Content-Security-Policy` header (`default-src 'none'; script-src
  'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:;
  frame-ancestors 'none'; base-uri 'none'; form-action 'none'`) — no
  `'unsafe-inline'`, since the built app has no inline script or style of
  any kind, only external `/admin/assets/*` references; `img-src`
  additionally allows `data:` for the page's inlined favicon. A browser
  only enforces CSP against the top-level document that names it, so an
  asset response's own header governs nothing when the browser fetched it
  as a `<script src>`/`<link>` sub-resource of `GET /admin` — it matters
  only if that asset URL is ever navigated to directly, and every other
  admin route already sends the identical header, so there is no reason
  for asset responses to be the exception. The dashboard loads no
  external asset of any kind and works in an air-gapped cluster.

### Statistics: always-on vs opt-in

The admin dashboard redesign adds several new counter families on top of
the ones [Limits and accounting](#limits-and-accounting) already
describes. Every one of them is gated on `admin.enabled` — none is
written at all with the admin dashboard off — and each is either
**always-on-with-admin** (zero/near-zero cost, rides an EXISTING
`counterStore` round trip, no config needed beyond `admin.enabled: true`)
or **opt-in** (`admin.stats.userModel`/`admin.stats.latency`, both
default `false`, each its own cardinality/cost trade-off an operator
chooses explicitly).

- **Always-on-with-admin**: last-seen, hourly provider attempt/fail/
  timeout, failover (`fover`), rejections/hour, unpriced refusals
  (`r402`), target × caller totals, and cache hit/miss/saved counters
  (the last three additionally need the response cache itself
  configured — `features.cacheStats` on `GET /admin/api/overview`/
  `/admin/api/config` reports whether it is).
- **Opt-in**: `admin.stats.userModel` (per-(user, model) usage
  breakdown) and `admin.stats.latency` (per-bucket upstream latency
  histograms) — see [`AdminStatsConfig`](#adminstatsconfig-adminstats)
  above.

**Redis cost — measured, not estimated** (`stats_read_test.go`, a real
`Gateway` driven through one single-group chat request, counting calls to
its `counterStore`; a `redisStore` call always pipelines its whole batch
into ONE network round trip regardless of how many entries it carries, so
counting calls is exactly counting round trips):

| Configuration | `counterStore` round trips per request |
|---|---|
| `admin.enabled: false` | 3 (2 sync — `checkAndCount`, `accountWith` — + 1 async — `recordProviderAttempt`) — `l.statsAdmin` (`adminEnabled(cfg)`, `newConfiguredLimiter`) is false, so no "always-on-with-admin" family, last-seen included, ever writes (`TestRoundTrips_SingleGroupChat_Defaults_TwoSyncOneAsync`, `stats_read_test.go`) |
| `admin.enabled: true` (`admin.stats.userModel`/`latency` on or off — **both default off, and neither changes this row**: `l.statsAdmin` is `adminEnabled(cfg)` alone, so last-seen and the rest of the always-on family are gated on `admin.enabled` by itself), cache miss or no cache, this scope's last-seen already written within `lastSeenGateThrottle` by this replica | 3 — every new counter family except last-seen rides one of the two existing sync batches above, never a new round trip; `userModel`/`latency`, when on, add entries to those SAME batches, never a new call |
| Same as above, but this scope's last-seen is DUE (its first admitted request ever, or `lastSeenGateThrottle` — 60s — has elapsed since this replica's last write for it) | 4 — adds `recordLastSeen`'s own async write (P9 fix, moved off `checkAndCount`'s own batch — see [Limits and accounting](#limits-and-accounting)). This is the common case for a request from a SCOPE'S FIRST admitted request under a fresh limiter, `admin.enabled: true` regardless of the opt-in stats (`TestRoundTrips_SingleGroupChat_AdminEnabledStatsOff_FourRoundTripsWhenLastSeenDue`, `TestRoundTrips_SingleGroupChat_AllStatsOn_NoNewSyncRoundTrips`, `stats_read_test.go`) |
| Cache hit (`cache.enabled: true`, `admin.enabled: true`), last-seen already throttled | 2 (`checkAndCount` + `recordCacheHit`'s async write) — `accountWith`/`recordProviderAttempt` never run at all, since the hit branch returns before either is reached |
| Cache hit, last-seen due | 3 — adds `recordLastSeen`'s own async write, same condition as the row above |

Two exceptions to "round trip count never changes with load": a
response-cache hit trades away the two calls a miss would have paid
(`accountWith`, `recordProviderAttempt`) for one (`recordCacheHit`) — a
net DECREASE versus a miss, not an increase — and a `402` refusal under a
cost budget adds one FURTHER async round trip of its own
(`recordUnpriced402` via `countAsync`, `events.go`) on top of whatever
`checkAndCount` already paid to admit the request.

With every stat on, the EXISTING `checkAndCount`/`accountWith` round
trips each carry more `counterIncr` entries per batch: a failover
candidate that also misses its own cache lookup can add up to 5 entries
to `accountWith`'s own batch (`cmiss`: up to 3 — 2 total + 1 model day —
plus `fover`: 2), never a new round trip for either. Last-seen no longer
rides `checkAndCount`'s admission batch at all (P9 fix): it is its own
fire-and-forget `SET`, one per `user`/`group` scope in the request (never
the synthetic `total` scope, and never more than one per scope per
`lastSeenGateThrottle` per replica) — which is why it appears as its own
table row above instead of as extra entries on an existing one.

**Key vocabulary** (`llmgw:{kind}:{id}:{metric}:{window}:{bucket}`,
[Limits and accounting](#limits-and-accounting)'s own key format, except
last-seen, below, which carries no window/bucket at all):

| Vocabulary | Meaning | TTL |
|---|---|---|
| `umodel` (kind) | Per-(user, model) breakdown scope (`admin.stats.userModel`) — id is `strconv.Itoa(len(user)) + ":" + user + canonical` (length-prefixed so a user name containing any character can never collide with the canonical model id immediately after it) | 35d (day) / 400d (month) |
| `tcaller` (kind) | Per-(target, caller) breakdown scope — id is `"{mcp\|agent}/{target}/{caller}"` | 35d (day) / 400d (month) |
| `llmgw:seen:{kind}:{id}` | Last-seen absolute key (below) — fixed key, no window/bucket, `kind` is `"user"` or `"group"` | 400d |
| `timeout` (metric) | Provider-level "did not answer within budget" counter (`isDeadlineExceeded(err) \|\| matchesSentinel(err, errProviderTimeout)`) | 48h (hour) / 35d (day) |
| `fover` (metric) | Failover counter — `prov/{from}`, incremented for every candidate after the first, keyed by the PREVIOUS candidate's provider name | 48h (hour) / 35d (day) |
| `r402` (metric) | Unpriced-refusal counter — `total/all` and `model/{canonical}` | 48h (hour) / 35d (day) |
| `rej` hour (metric+window) | Rejection counter, now also at hour granularity (day already existed) — same scopes as the existing `rej`/day | 48h |
| `chit` / `csave` / `cmiss` (metric) | Cache hit / saved-µUSD / miss counters — `total/all` gets hour AND day; `model/{canonical}` gets day only, for all three | 48h (hour) / 35d (day) |
| `ld00`..`ld13` (metric) | Per-bucket upstream call-duration histogram (`admin.stats.latency`) — 13 configured bounds (`latencyBucketBounds`, [Metrics](#metrics), 0.1s–600s) plus one overflow bucket, `%02d`-padded | 48h (hour) / 35d (day) |
| `lt00`..`lt13` (metric) | Per-bucket upstream time-to-first-byte histogram (`admin.stats.latency`, only when the candidate reported a TTFB) | 48h (hour) / 35d (day) |

**Last-seen** (`llmgw:seen:{kind}:{id}`, DECISIONS Q6) is written as an
ABSOLUTE `SET key <unix seconds> EX <ttl>` — not an `INCRBY` — via its own
fire-and-forget async write (`recordLastSeen`, `countAsync`), for every
`user`/`group` scope in the request (never the synthetic `total` scope: a
fleet-wide "when was anyone last seen" has no meaning). Called ONLY once
`checkAndCount` has already reported the request admitted, never for one
it refuses: `lastSeen` genuinely tracks a scope's most recent ADMITTED
request, matching `GET /admin/api/usage`'s own field doc below — an
earlier version appended this to `checkAndCount`'s own pre-admission
batch, which moved a scope's last-seen timestamp forward even for a
request that turned out to be rejected. **Throttled to once per 60
seconds per (scope, replica)**: each replica tracks, in an in-process map
starting at a 4,096-entry rotation threshold (rotating to a fresh
generation past that, with the previous generation still consulted on
lookup so an active scope's own throttle survives the rotation), the
last instant IT wrote a last-seen SET for that scope, and skips the
write entirely if less than 60s has passed — so a busy scope's last-seen
key gets at most one `SET` per minute per replica, for up to roughly
8,192 concurrently active `user`+`group` scopes (2x the base threshold,
current and previous generations both full). Above that, the rotation
threshold itself DOUBLES each time a generation refills within one
throttle window of the previous rotation — direct evidence the live
scope population outgrew it — capped at 65,536 (`lastSeenGateMapCapMax`,
`limits.go`), so the throttle keeps holding for populations up to
roughly 131,072 concurrently active scopes (2x the ceiling) before it
degrades back to the same fixed-size rotate/discard behaviour a
below-ceiling gate always had; it never grows further, and never
shrinks. This still bounds one replica's last-seen throttle memory to at
most two generations' worth of entries (int64 key + value, tens of MB at
the ceiling) rather than one entry per distinct scope ever seen — a
displaced or never-revisited scope's entry is simply dropped on the next
rotation, matching `rejectionCounter`'s own trade-off. `GET
/admin/api/usage`'s own `lastSeen` field (unix seconds, `0` for
never/unknown) is this key, read back.

**`adminMaxKeysPerRequest` (64000)** is the hard cap on how many
`counterStore` keys any single stats-read endpoint (`usage/models`,
`usage/series`, `usage/totals`, `performance`) may read in one request —
a caller whose scope/span/offset/metric combination would exceed it gets
`400 "range too large; narrow span or filter"` before any store read is
attempted, rather than an unbounded pipeline against the shared store.

**404 when a feature is off**: `GET /admin/api/usage/totals?kind=
usermodel` or `?kind=modeluser` answers `404 "per-user-model statistics
are not enabled (admin.stats.userModel)"` when that stat is off — checked
only AFTER every other query parameter is already known valid, so a
malformed request always reports what is actually wrong with it, never a
blanket "feature disabled" for an unrelated mistake. Every other endpoint
degrades instead of erroring: `admin.stats.latency` off simply omits the
percentile fields from `GET /admin/api/performance` (`latencyEnabled:
false` on the response says so); `features.cacheStats` off simply omits
`cacheHits`/`cacheSavedMicroUsd` from `GET /admin/api/usage/models`'
detail mode.

### Dashboard

The dashboard has a left sidebar of nine pages (`webui/src/lib/pages.ts`). A request answers one question per page. The sidebar groups them (`webui/src/lib/nav-groups.ts`):

- **Overview**, **Usage & spend** and **Reliability** hold the fleet-wide views.
- **Users & groups**, **Models & providers**, **Smart routers** and **MCP & agents** hold the directories. Each row opens a detail panel.
- **Events** and **Config** complete the list.

Page details:

- **Usage & spend**: a Cost avoided card prices the free-tier tokens (input and output) against two reference models. The first is MiniMax M3.1 Flash. The card uses the gateway catalog price when the catalog has one, else a built-in list price of 0.15 USD input and 0.60 USD output per million tokens. The second is the latest priced `anthropic/claude-sonnet-*` model in the catalog. It shows `n/a` when the catalog has none (`webui/src/lib/cost-avoided.ts`).
- **Users & groups** is a collapsible tree of groups and their users. A user in several groups shows under each one, and a user with no group shows under `unassigned`.
- **Users & groups**: the user and group detail panels show a Tokens/min meter next to Requests/min. The meter reads `tokensPerMinute` from `GET /admin/api/usage`, the live fixed-window count per scope.
- **Usage & spend** also shows a "Prompt cache" hit-rate column on Usage by model and a "Prompt-cache savings" tile. The model panel shows the same hit rate. See [Prompt caching](#prompt-caching).
- **Models & providers**: the model panel shows Vision as `yes`, `no` or `unknown`, from `modelMeta.vision`.
- **Smart routers**: the router panel shows the decision model settings, the heuristic-by-model tier grid and the outcome counts. See [Decision model assist](#decision-model-assist).

- **Global filter bar** (`GlobalFilterBar.vue`, under the header, applies
  to every page except MCP & Agents): a `range` preset — `24h`, `48h`,
  `7d` (default), `14d`, `30d`, `3mo`, `6mo`, or `12mo`, each a fixed
  `(window, span)` pair (`lib/range.ts`) matching `GET /admin/api/usage/
  series`'s own `window`/`span` parameters exactly — a `cmp` toggle
  ("vs previous period", `none` by default), and a `scope` filter (`all`,
  `group:{id}`, `user:{id}`, or `provider:{name}`). **Comparison
  availability depends on the range**: a period-over-period comparison
  reads the SAME span twice (the current period and the one immediately
  before it), so it needs `2 × span` buckets total against a window's own
  retention ceiling (`historyMaxSpan` — 48 hourly / 35 daily / 13 monthly
  buckets) — the `48h` preset (span 48 of 48), `30d` (span 30 of 35 —
  `2×30=60` already exceeds it), and `12mo` (span 12 of 13) cannot be
  compared (the toggle disables itself with a "retention limit" reason);
  the other five ranges can.
- **Hash schema**: `#<page>?range=7d&cmp=prev&scope=group:friends&<page params>`. Global filters and page params share one `location.hash`, so a link or a reload restores what was showing. A default value is omitted from the hash. Page params include `by` and `metric` on Usage & spend, `q`, `provider`, `kind` and `price` on Models & providers, `q` and `group` on Users & groups, and `sel` for the open detail panel. **Legacy mapping** (`LEGACY_PAGE_MAP`, `lib/hash-state.ts`): `#home` opens `overview`, `#spend` and `#charts` open `usage`, `#consumers` opens `users`, and `#providers` opens `models`. A legacy hash drops its old query params.
- **Config page's change helper** (`ChangeHelperPanel.vue`) is seven forms —
  limits, an access grant, pricing, model metadata, a provider, a smart
  router, and a new user — each
  producing a paste-ready YAML or `users.json` snippet
  (`lib/snippets.ts`/`lib/yaml-emit.ts`) in the exact shape the
  production config repo actually uses (nested at
  `spec.plugin.llmgateway.<section>` for YAML; `users.json`'s own fixed
  key order for a user line). **It emits snippets only — there is no
  write API of any kind.** `GET /admin/api/config` (above) is, and stays,
  read-only; an operator copies the generated snippet into their own
  GitOps-managed config and applies it the normal way. Client-side
  validation (`isValidName`, `isValidNonNegative`, and a personal-grant
  rejection mirroring `auth.go`'s own "models without providers" check)
  catches a malformed value before it is ever rendered into a snippet,
  but nothing here ever mutates a running Gateway.
  The provider form adds a new provider. Its key field takes only an
  `env:NAME` or `file:/path` reference, and removes any other text. It
  refuses the name of a configured provider. The smart router form starts
  from the running settings when you type the name of a configured router.
  For a tiered router, the form also edits `shadowClassifier`,
  `targetTopShare`, `askTextTail`, `toolFailAnchored`, `capCutNeutral`, `firstOutputSignal`, `firstOutputDeadline` and, when sessions are on,
  `session.pinIgnoresMargin`. The router panel shows these settings.
  `targetTopShare` shows only for a router with classifier `v2` or `v3`.
  The limits, access grant, pricing and model metadata forms also start from
  the running entry. A key that you do not edit keeps its value. A limit or
  a field that you clear goes out of the snippet. An empty access list allows
  everything, so the form shows a warning when a new or emptied group list
  is empty. The admin API does not send a users file. When the form cannot
  know the present values of a user, it says which block the snippet
  replaces. The new user form refuses a name that exists. All forms that read
  the running config build no snippet when the form cannot read it.
- **Still true from the earlier dashboard**: usage-vs-limit bars (amber
  at 80% of a configured limit, red at 100%+), the cost forecast card
  (`lib/forecast.ts`, nothing shown for the first 2% of the UTC calendar
  month), CSV export (RFC 4180, client-side, clipboard fallback with no
  `Blob`/`URL` API), the config-warnings banner, replica labels on
  per-process figures, and polling pausing the instant a browser tab is
  backgrounded (`lib/polling.ts`, `document.hidden`) with an immediate
  catch-up fetch when it is looked at again — all carried over into their
  new pages rather than dropped.

## Metrics

A hand-written Prometheus text-exposition endpoint — the plugin is
stdlib-only under Yaegi, so it cannot use `client_golang` or any other
metrics library. Off by default (`metrics.enabled: false`, or the
`metrics` block omitted entirely): the route is not registered at all,
the same nil-disables convention [Admin](#admin) uses. Served at
`/metrics` by default, overridable via `metrics.path`. `metrics.path` must
start with `/`, or construction fails. A path that sits at or under
another fixed route (`/admin`, `/v1`, `/mcp`, `/a2a`) is still accepted,
so a config that already worked keeps working, but logs one warning at
construction. `ServeHTTP` matches only `GET /v1/models` and the admin
dashboard's GET paths before the metrics route: a `metrics.path` equal to
one of those is unreachable (the warning says so). Any other such path
serves metrics instead of whatever normally lives at that exact path. Works identically
with any scraper that speaks the standard text exposition format —
Prometheus with a `ServiceMonitor`/`PodMonitor`, or
[VictoriaMetrics](https://victoriametrics.com) with a `VMServiceScrape`;
the format is the same either way, only the CRD kind that points a
scraper at this endpoint differs, and that is entirely outside this
plugin's config.

- **This endpoint exposes per-user and per-group cost and usage data**
  (everything [Admin](#admin)'s `GET /admin/api/usage` exposes, in
  Prometheus form), so it is never reachable unauthenticated by default.
  Two ways in, either is sufficient on its own:
  - **Admin bearer token** (the default, and always works): the identical
    gate `GET /admin/api/*` uses — present a key belonging to a user
    flagged `admin: true` as `Authorization: Bearer <key>` or
    `x-api-key: <key>`. Unauthenticated → 401; authenticated non-admin →
    403; admin → served. There is no second credential path — this reuses
    `authStore.identify` exactly.
  - **`metrics.allowedCIDRs`** (optional, off by default): CIDR blocks
    whose **source address** may scrape with no key at all — for a
    Prometheus/VictoriaMetrics server that should not need to carry a
    credential. Checked against the request's source address exactly as
    Traefik's own `net/http` server sees it (`RemoteAddr`, never a
    client-supplied header like `X-Forwarded-For`) — **only meaningful for
    a caller whose real source address actually survives to this
    gateway**. Behind a Kubernetes `Service` or a second reverse proxy
    that does not preserve the original address, every caller looks
    identical to this check, and the allowlist becomes either "everyone"
    or "no one" depending on what address arrives; confirm `RemoteAddr`
    reflects the scraper's own address in your deployment before relying
    on this instead of a key.

  > **Running the [standalone binary](#deployment-modes) inverts this
  > allowlist from closed to open.** In form (B) every request arrives
  > from Traefik, so `RemoteAddr` is always Traefik's own pod address —
  > and on a Kubernetes cluster that address is inside the pod CIDR, which
  > is precisely the block `allowedCIDRs` is supposed to be narrowed to.
  > `allowedCIDRs: ["10.42.0.0/16"]` therefore stops meaning "cluster
  > scrapers only" and starts meaning "anyone who can reach Traefik",
  > with no key, against an endpoint serving per-user cost data.
  > `clientIP` (`auth.go`) reads `RemoteAddr` and deliberately ignores
  > `X-Forwarded-For`, so the header does not rescue this.
  >
  > **Drop `metrics.allowedCIDRs` entirely from a standalone-binary
  > config** and let every scrape carry an admin bearer token, or serve
  > metrics on a second listener that Traefik does not route to. Do not
  > carry the plugin form's `allowedCIDRs` across unchanged. The same
  > single-source-address collapse also applies to the auth-failure
  > throttle and to audit log lines, which in form (B) see one address
  > for every client.

  **On CIDR sizing — this is the mistake that actually breaks security,
  live-reproduced, not a theoretical warning**: always scope
  `allowedCIDRs` to the **narrowest block that covers only your actual
  scrapers** — a cluster's Prometheus/VictoriaMetrics pod network, e.g.
  `10.42.0.0/16`. **Never configure a whole RFC1918 range** such as
  `10.0.0.0/8`, `172.16.0.0/12`, or `192.168.0.0/16`. The failure mode is
  not "the allowlist does not work" — it is "the allowlist works exactly
  as configured, and what survives to `RemoteAddr` is an address you never
  intended to trust": a SNAT-ing router or load balancer makes
  **external** traffic arrive from an address inside that same private
  range. `allowedCIDRs: ["10.0.0.0/8"]` paired with a router's own SNAT
  address has been reproduced returning full per-user cost data to an
  external caller with no key at all.

- **`metrics.modelLabel`** (`false` by default) adds a `model` label to
  the provider attempt/failure counters
  (`llmgateway_provider_model_attempts_total`/
  `llmgateway_provider_model_failures_total`), breaking them out per
  `(provider, model)` pair in addition to the always-on per-provider
  totals. Left off by default because a deployment with hundreds of
  discovered model ids across several providers is a series-count
  explosion waiting to happen — enable it only when your scraper's
  retention and cardinality budget can absorb one series per
  `(provider, model)` pair actually seen.

- **What's exposed** (families; see each one's own `# HELP` line in the
  live output for the exact contract):
  - `llmgateway_requests_total{scope_kind,scope_id}`,
    `llmgateway_tokens_total{scope_kind,scope_id,direction}`,
    `llmgateway_cost_micro_usd_total{scope_kind,scope_id}` — the
    identical per-user/per-group/total accounting `GET /admin/api/usage`
    already exposes as JSON, today's UTC-calendar-day window (resets at
    UTC midnight).
  - `llmgateway_budget_consumed_ratio{scope_kind,scope_id,budget}` —
    fraction of a configured limit already consumed in its own window
    (`0.0`–`1.0`+; above `1.0` means the limit has been breached), for
    Prometheus's own alerting to threshold on. Emitted only for a scope
    with that particular limit configured.
  - `llmgateway_provider_attempts_total{provider}` /
    `llmgateway_provider_failures_total{provider}` (+ opt-in
    `_model_` variants, above) — the identical `attemptsDay`/`failuresDay`
    counters `GET /admin/api/overview` already exposes.
  - `llmgateway_upstream_ttfb_seconds{provider,stream}` /
    `llmgateway_upstream_duration_seconds{provider,stream}` — always-on
    histograms of time-to-first-byte and total upstream response body
    duration. With `metrics.modelLabel` also on, a separate, additional
    pair of families —
    `llmgateway_upstream_model_ttfb_seconds{provider,stream,model}` /
    `llmgateway_upstream_model_duration_seconds{provider,stream,model}` —
    carries the identical measurements broken out per `(provider, stream,
    model)` too. These are distinct metric names, not the unlabelled pair
    re-emitted under a wider label set, so a query against the unlabelled
    families is unaffected either way. With `redis` and
    `admin.stats.latency`, all four read the shared latency counters (UTC
    day window; counters restart at the day rollover, which `rate()` treats
    as a reset) and `_sum` starts at the deploy, so it can lag `_count` on
    the first day; otherwise they are per process. On rollout day,
    streaming latency recorded before the upgrade shows as `stream="false"`
    until the day rolls over.
  - `llmgateway_router_requests_total{router,tier,reason}` /
    `llmgateway_router_escalations_total{router,from_tier,to_tier}` —
    counters for [smart routers](#smart-routers). They appear after the
    first routed request. With `redis` and `admin.enabled`, they and the
    decision families read the shared router counters (month window), so
    every replica reports the fleet-wide value; otherwise they are per
    process.
  - `llmgateway_prompt_cache_tokens_total{provider,model,kind}` — prompt
    tokens by `kind`: `read`, `write` or `uncached`. With `redis` it reads
    the model-scope counters (UTC month window), so it is fleet-wide;
    otherwise it is per instance. See [Prompt caching](#prompt-caching).
  - `llmgateway_provider_healthy{provider}` — `1`/`0` gauge from the
    discovery circuit breaker (`healthState` in the admin API); see
    [Provider health](#provider-health-discovery-circuit-breaker).
  - `llmgateway_provider_breaker_open{provider,source}`: `1` while a circuit
    breaker is open, else `0`. With `source="request"` it is the
    [failover](#failover) provider breaker, which only a 401, 402 or 403
    opens. It no longer fires on 5xx answers or timeouts. Use
    `llmgateway_model_breaker_open` for those. It stays `1` after the
    cooldown until a request succeeds. The series appears after failover has
    used the provider. With `source="discovery"` it is the model listing
    breaker, for providers with `discovery`. Both include the shared breaker
    when `redis.sharedState` is on. Take `max()` across replicas.
  - `llmgateway_model_breaker_open{provider,model}`: `1` while the failover
    breaker of one model is open. A closed breaker has no series. Take
    `max()` across replicas.
  - `llmgateway_limit_fail_open_total`: requests that this replica admitted
    on its own counters because the limit store failed. Each request counts
    one time. Present only with a limit store. Take `sum()`.
  - `llmgateway_limit_store_errors_total{op}`: failed limit store operations,
    where `op` is `get`, `incr` or `incr_get`. Calls that the 5s failure
    latch skips do not count. Present only with a limit store. Take `sum()`.
  - `llmgateway_router_outcomes_total{router,tier,reason,outcome}`: finished
    smart router requests. `outcome` is `ok`, `error`, `escalated`, `bad` or
    `slow`. It reads the same counters as
    `llmgateway_router_requests_total`.
  - `llmgateway_target_healthy{kind,target}` — `1`/`0` gauge for an MCP
    server or A2A agent's tracked health; `kind` is `"mcp"` or `"agent"`.
    No sample at all for a target this tracker has never observed — see
    [MCP and A2A](#mcp-and-a2a)'s "Target health" section. The whole
    family, HELP and TYPE lines included, is absent entirely when no MCP
    servers or agents are configured.
  - `llmgateway_config_reload_failed`: `1` while the last reload of the config
    file failed, else `0`. The replica then serves an older config. A file
    that the binary cannot read counts as a failure. Only the
    [standalone binary](#config-reload-in-the-binary) has this gauge. Take
    `max()`.
  - `llmgateway_limit_store_up` — `1`/`0` gauge for this replica's own
    connection to the configured limit store (Redis); absent entirely
    when no store is configured. Every store-backed family above simply
    goes silent, scope by scope, for whatever it cannot currently read —
    the honest choice for those families, but on its own that gives a
    store outage no independent signal on this endpoint (with
    `redis.failOpen: false` and a store flapping faster than its 5s fail
    latch, every store-backed family can be absent scrape after scrape
    with nothing else here saying why). This gauge is that signal.
  - `llmgateway_rate_limit_rejections_total{scope_kind,scope_id}` — how
    many requests a rate or budget limit actually refused, by scope. This
    one has no equivalent in the admin JSON API: nothing else tracks it.
    With `redis` it is a UTC-month counter shared by all replicas
    (`user` and `group` scopes only; `store_down` rejections stay local and
    are not exported; a series disappears when its user or group is
    removed from config). Without `redis`, it does **not** reset only on
    process restart: a scope's own count
    also resets to `0` when that user is removed via a hot-reloaded users
    file, and **every** tracked scope resets together, in one bulk cliff,
    the instant more than 2000 distinct scopes have ever been seen in
    this process's lifetime (a bounded-memory safeguard, not a graceful
    per-scope decay). A value that unexpectedly drops is one of these
    events, not a scrape anomaly — see the live `# HELP` line for the
    exact current threshold.

- **Aggregation across replicas — read this before wiring an alert**: with
  `redis` configured, **every replica reads the SAME shared counters**
  (the underlying key carries no per-instance component), so
  `llmgateway_requests_total`, `llmgateway_tokens_total`,
  `llmgateway_cost_micro_usd_total`, `llmgateway_budget_consumed_ratio`,
  and both `llmgateway_provider_*_total` families are the
  **gateway-wide total, identical on every replica's own `/metrics`
  response**. Prometheus scrapes each replica as its own target, so
  `sum(rate(llmgateway_requests_total[5m]))` (or any other `sum()`) across
  a 3-replica deployment **triple-counts** — a cost alert built on `sum()`
  fires at a third of its intended threshold. **Aggregate these with
  `max()`, never `sum()`.** Without `redis` (the in-process fallback), the
  identical families become genuinely **per-replica** instead — each
  replica counts only the traffic it personally handled — and `sum()`
  becomes the correct aggregation instead. This flips on that one config
  bit; know which one you are running before wiring an alert. Four
  families do **not** follow this rule:
  - Without `redis`, `llmgateway_rate_limit_rejections_total` and the
    `llmgateway_usage_provenance_*` families live only in each replica's
    own process memory — `sum()` is correct for them. With `redis` they
    read shared month-window counters instead and follow the `max()`
    rule, like the router, latency and prompt-cache families.
  - `llmgateway_provider_healthy` reflects each replica's own,
    independently-running discovery circuit breaker, so two replicas can
    legitimately disagree about one provider's health at the same
    instant. With `redis.sharedState` on, the gauge is also 0 while the
    shared discovery breaker is open (see
    [Shared state across replicas](#shared-state-across-replicas)), and
    replicas agree within about 1 second. Read it per-instance where
    possible; if you must aggregate, `min()` surfaces "at least one
    replica sees this provider as unhealthy" — `sum()` is meaningless for
    a 0/1 gauge.
  - `llmgateway_target_healthy` reflects each replica's own tracker,
    fed by its own passive traffic and, if enabled, its own active
    probes — never shared via Redis. Same guidance as
    `llmgateway_provider_healthy`: read per-instance, `min()` if you must
    aggregate.
  - `llmgateway_limit_store_up` reflects each replica's own, locally
    -discovered connection health to the configured store — it cannot
    itself be read from the store it describes, so it is inherently
    per-replica too. Same guidance as `llmgateway_provider_healthy`:
    prefer per-instance, `min()` if you must aggregate.

- **Store-backed families**: with `redis` configured, these families
  read shared counters and take `max()`: `llmgateway_requests_total`,
  `llmgateway_tokens_total`, `llmgateway_cost_micro_usd_total`,
  `llmgateway_budget_consumed_ratio`, the `llmgateway_provider_*_total`
  families, `llmgateway_rate_limit_rejections_total`, the
  `llmgateway_usage_provenance_*` families and
  `llmgateway_prompt_cache_tokens_total`. The `llmgateway_router_requests_total`,
  `llmgateway_router_escalations_total` and `llmgateway_router_decision_*`
  families need `admin.enabled` as well. The upstream
  latency histograms need `admin.stats.latency` as well. Without `redis`,
  or without those options, they are per process and take `sum()`.
  `redis.sharedState` does not change which metric families are
  store-backed.

- **Labels are escaped**: a label value that is user- or
  upstream-controlled (a user/group name, a model id) is escaped for
  backslash, double quote, and newline — the exact rule the
  text-exposition format requires. This matters more than it looks: an
  unescaped quote or newline breaks the exposition format's own lexical
  structure (an unterminated quoted string), and Prometheus reports an
  unparseable scrape as the **whole target being down**, not as one bad
  line — so a single unescaped quote in a model id would otherwise take
  the entire endpoint offline from Prometheus's point of view, not just
  that one series. A raw, invalid UTF-8 byte is escaped too, as a
  deterministic `\xHH` marker rather than passed through unchanged: an
  invalid-UTF-8 label value is independently fatal to a real Prometheus
  scrape (measured against `promparse.go`), so the escaping keeps every
  distinct input distinguishable (no two different names collapse onto
  one series) while guaranteeing the output stays valid UTF-8 either way.

- **A store outage never fabricates a zero**: if the configured Redis is
  unreachable, an affected scope's request/token/cost/provider counters
  are **skipped entirely** for that scrape rather than reported as `0` —
  a temporary gap in the series is the honest signal; a fabricated `0`
  would read to Prometheus as a counter reset followed by a phantom spike
  the instant the store recovers. This holds regardless of
  `redis.failOpen`: with `failOpen: false` the request itself
  is refused during the outage, and with `failOpen: true` (the default)
  requests keep flowing against the in-process fallback, but `/metrics`
  still treats the affected scopes as unreadable rather than presenting
  the fallback's own, non-authoritative zero as real gateway-wide usage.
  `llmgateway_provider_healthy` is unaffected either way — it never reads
  from the store.

## MCP and A2A

- **Registry** (group-filtered, sorted by name):
  `GET /v1/mcp/servers` → `{"servers":[{"name","url"}]}`;
  `GET /v1/agents` → `{"agents":[{"name","url","card"}]}`.
- **Proxy**: `/mcp/{name}/{rest...}` and `/a2a/{name}/{rest...}`
  reverse-proxy `{rest...}` to the configured target's `url`, streaming
  (SSE) preserved via a flush-per-write proxy. The gateway's own
  `Authorization`/`x-api-key` credential is stripped before proxying. The
  gateway injects a credential only when an MCP server has `headers` (see
  [MCP server headers](#mcp-server-headers)). Otherwise the target trusts
  the network position of the gateway. A target `url` carrying
  its own query string keeps it — the incoming request's own query string
  is merged in alongside it, neither one overwriting the other. The query
  string is not the only channel: userinfo in the `url` is accepted and
  sent as Basic auth. `AgentConfig` has no header field. A target that carries a query string and
  answers with a 3xx `Location` gets a 502 instead, so the configured query
  cannot reach the client through a redirect. The gateway removes the
  configured credential from its logs and error text on a best-effort
  basis, so treat the gateway log as sensitive.
- Request-rate limits (`requestsPerMinute`/`requestsPerDay`) apply to
  target-proxy calls the same as everywhere else; token/cost metrics do
  not, since there is no usage to parse from an arbitrary MCP/A2A
  response. Every proxied call (per-server proxy or federated `/mcp`) is
  additionally counted against its own target's request-rate counters —
  requests only, no configurable limit of its own this round — visible via
  `GET /admin/api/targets` above.
- Group visibility (`mcpServers`/`agents` glob lists) gates both the
  registry listing and the proxy path itself — a denied name is a 403 at
  the proxy, not just hidden from the listing.
- <a id="mcp-server-headers"></a>**MCP server headers**
  (`mcpServers.<name>.headers`):
  - The gateway sends them with each request to that server: the direct
    route, the federated route and the health probes.
  - A configured header replaces a client header of the same name. The
    gateway does not send `Accept-Encoding`.
  - The gateway replaces a configured value with `***` in replies, error
    texts and logs. It does this for each value of 4 bytes or more, and for
    each word of such a value. Values of `Accept`, `Content-Type`,
    `User-Agent` and `Mcp-Protocol-Version` are not replaced.
  - The gateway does not follow redirects. On the direct route, a 3xx reply
    from a server with headers becomes a 502.
  - The gateway reads `env:` and `file:` values for each request. If a value
    cannot be read, the gateway does not contact the server.
- <a id="mcp-tool-lists"></a>**MCP tool lists** (`groups.<name>.mcpTools`):
  - A tool is allowed only if one group of the user grants both the server
    (`mcpServers`) and the tool. The gateway does not merge the lists of
    two groups. A group without an entry for a server allows all its tools.
    A personal grant gives no MCP access.
  - The globs use `path.Match` and are case-sensitive. A `*` does not match
    `/`, so `["*"]` denies a tool name that contains `/`.
  - `tools/list` and `tools/call` use the same rule on both routes. A denied
    call gets the same JSON-RPC error as an unknown tool.
  - The list restricts tools only. It does not restrict `resources/*` or
    `prompts/*`.
  - When a list applies to a user and a server, the direct route
    `/mcp/{name}` accepts only `POST` with one JSON-RPC object. It refuses
    batches, duplicate keys, keys in the wrong case, unknown methods, a
    subpath and a query string. The gateway forwards the body in its own
    encoding.
  - The JSON-RPC object and the `params` of `tools/call` can each have 64
    members at most. More members get `400`.
  - The route holds a [body-admission slot](#body-admission-limit) while it
    reads the body.
  - `GET` and `DELETE` get a 405, so the client receives no server stream
    and cannot end a session. A server with the legacy `/sse` transport is
    not available to that user.
  - The gateway filters JSON and SSE replies. It drops an SSE event that it
    cannot read, and it answers 502 for a JSON reply that it cannot read.
  - An SSE event above 10 MiB ends the stream. In its place, the gateway
    sends one JSON-RPC error event with the id of the request. The id is `null`
    only when the request has no id. It sends no part of the refused event.
- <a id="mcp-session-ids"></a>**MCP session ids** (`/mcp/{name}/...`):
  - An MCP server that gets a shared credential cannot tell gateway users
    apart. The gateway therefore binds each session id to the user and the
    server. It returns `<id>.<hmac>` in the `Mcp-Session-Id` header, where
    `<hmac>` is 64 hexadecimal characters. It removes the tag before it
    forwards the request, so the server sees its own id.
  - An id that the gateway did not issue to this user for this server gets
    404 on each method. An unsigned id and a request with two
    `Mcp-Session-Id` values get 404 too. A Streamable HTTP client then starts
    a new session. A refused request does not count against a rate limit.
  - The legacy SSE transport carries the session id in the query. The gateway
    signs it in the `endpoint` event and checks each query parameter named
    `sessionId` or `session_id` (letter case, `_` and `-` do not matter). It
    also gives 404 for a query that it cannot read in one way only, for
    example a badly escaped parameter name.
  - The gateway derives the HMAC key at startup from the provider `apiKey`
    values and the MCP server credentials (`headers`, and userinfo and query
    of the `url`). Replicas with the same configuration accept the same ids.
    When one of these secrets changes, open sessions get 404 after the
    restart or reload.
  - With no such secret, ids pass unchanged and are not bound to a user. The
    gateway logs a warning at startup when MCP servers are configured.
  - A2A agents are not affected.
- **Federated `POST /mcp`**: a single JSON-RPC 2.0 endpoint aggregating
  every MCP server the caller's group can reach — for clients built
  against a single aggregated endpoint (the earlier, pre-plugin gateway
  this replaces) rather than the per-server `/mcp/{name}/...` proxy above.
  Unlike that proxy, this is not a byte-level reverse proxy: the gateway
  decodes the request itself, answers `initialize`/`ping` locally, and for
  `tools/list`/`tools/call` issues its own outbound JSON-RPC call(s) to
  the relevant server(s) as part of handling that one request — no
  session state is cached across separate CLIENT requests (per-request
  upstream sessions, matching the per-server proxy's own complete absence
  of gateway-side session tracking); a session a handshake retry opens
  (below) lives entirely inside the one client request that triggered it.
  Any other HTTP method on exactly `/mcp` is a `405` with an
  `Allow: POST` header, checked before authentication.
  - The route holds a [body-admission slot](#body-admission-limit) while it
    reads the body. A body above 10MiB gets `413`.
  - `tools/list` keeps at most 2000 tools and 8MiB of results for each server.
    The same two limits apply to the merged reply. The merge takes one tool
    from each server in turn. The gateway logs each cut.
  - `tools/list` fans out to every allowed server concurrently — the
    WHOLE fan-out shares ONE 20s budget, not 20s per server, so a server
    dialed later in the fan-out inherits whatever budget remains rather
    than a fresh 20s of its own — and merges the results, prefixing each
    tool's name `"<serverName>_<toolName>"` — the same underscore-
    separator convention the earlier agentgateway used and that existing
    MCP clients (pugbot's `mcpclient`, agentkit) already persist in their
    own tool-id records (e.g. `brave-search_brave_web_search`). Every
    other field of a tool object (`title`, `annotations`, `outputSchema`,
    `_meta`, ...) passes through unchanged — only `name` is rewritten. A
    paginated server is followed via its own `nextCursor` up to a
    per-server page cap, still inside that server's share of the shared
    20s budget, never a fresh timeout per page. `tools/call` routes a name
    to the allowed server with the longest matching `"<serverName>_"` prefix.
    `tools/list` drops and logs a tool that resolves to another server, so
    every listed tool is one that the call reaches. A server that errors, times out, or
    answers with a response that is not valid JSON-RPC is skipped, not
    surfaced as a whole-call failure — the aggregate degrades to every
    other server's tools. If EVERY attempted server fails, the response is
    a JSON-RPC `internal error` (`"no MCP server reachable"`) instead of a
    silently-empty tools list, which would otherwise be indistinguishable
    from "this caller's group has no MCP access at all".
  - `tools/call` resolves the target server by the LONGEST matching
    `"<serverName>_"` prefix against the caller's allowed servers (so two
    configured servers where one name prefixes the other, e.g. `foo` and
    `foo_bar`, resolve unambiguously), strips the prefix, forwards the
    call — including the caller's own `_meta` object verbatim — under a
    120s timeout, and relays the result under the caller's own JSON-RPC
    `id`. A global `requestTimeout` configured below 120s shortens this
    in practice, since both
    the fan-out and this call share the same
    `Transport.ResponseHeaderTimeout` — see [Request
    timeout](#request-timeout)'s "Federated MCP" note. An unresolvable
    prefix — including one that names a real but group-restricted or
    transport-excluded server (below) — is a JSON-RPC `invalid params`
    error (`-32602`), not an HTTP `404`: the request reached a real route
    and method, it just named a tool nothing could route.
  - **Session handshake fallback**: each outbound backend call tries bare
    (no session) first. A retry fires only on a narrow "you need a
    session" signal, never on HTTP `429` (that asks for backoff, not a
    retry): HTTP `400`/`404` triggers it for either method; a JSON-RPC-
    level error additionally triggers it for `tools/list` unconditionally,
    but for `tools/call` only when the error message itself mentions
    "session" — a generic tool-level failure must not be retried, since
    retrying could silently double-execute a non-idempotent tool that
    already ran. On that signal: `POST initialize` (this gateway's own
    protocol version and minimal `clientInfo`), capture the
    `Mcp-Session-Id` response header if the backend sets one, send the MCP
    lifecycle's own best-effort `notifications/initialized` (logged, never
    surfaced, on failure), re-issue the real call carrying that session
    header, then best-effort `DELETE` the session afterward (failure
    logged, never surfaced). A network failure, timeout, or `5xx` never
    triggers this retry either. This ruling was verified against all 11
    production MCP servers behind this gateway: 8 answer bare outright, 2
    (`readitall`, `fetch`) need exactly this handshake, and one — see
    below — needs neither because it cannot be reached this way at all.
  - **Legacy HTTP+SSE transport is excluded, not handshaken around**: an
    MCP server configured with a URL whose path ends in `/sse` speaks the
    superseded HTTP+SSE transport, not Streamable HTTP — its client must
    drive a persistent SSE session no simple POST-per-call model (with or
    without a session handshake) can replicate. Such a server never
    appears in `tools/list`'s aggregate and can never be resolved by
    `tools/call` — it is invisible to federation for every caller,
    independent of group access — but stays fully reachable via the
    per-server proxy (`/mcp/{name}/...` above), where the real client
    drives the transport end to end.
  - `notifications/*` gets a `202 Accepted` with no body (no response is
    ever due for a JSON-RPC notification); any other method is a JSON-RPC
    `method not found` (`-32601`). Malformed JSON is a JSON-RPC `parse
    error` (`-32700`) with `id: null`, per spec. A non-2xx backend
    response, or one whose body is valid JSON but carries neither
    `result` nor `error`, is always treated as a failure — never silently
    relayed as an empty success.
  - `initialize`'s `protocolVersion` echoes the caller's own requested
    value only when it names one of a small, explicit set of recognized
    revisions (`2024-11-05`, `2025-03-26`, `2025-06-18`, `2025-11-25`);
    an unrecognized or omitted value gets this gateway's own default
    (`2025-11-25`) instead — never an arbitrary caller string echoed back
    as a capability claim this plugin cannot back up.
  - `checkAndCount` runs once per request (the caller's own user/group/
    total scopes); each backend server actually ATTEMPTED — not
    necessarily reached or succeeded — is additionally attributed its own
    per-target counters, batched into one write per request, see `GET
    /admin/api/targets` above and the request-rate note below. Applies to
    MCP servers only, not agents: there is no equivalent aggregated
    `/a2a` endpoint.
- **Target health**: a per-replica, in-memory health tracker for every
  configured MCP server and A2A agent — providers already have a health
  signal (the discovery circuit breaker); this is the equivalent for
  targets. Exposed via `GET /admin/api/targets`'s own `health` field
  (above) and the `llmgateway_target_healthy` gauge (see
  [Metrics](#metrics)). **Never gates routing**: federation and the
  per-server proxy keep contacting every configured target regardless of
  its recorded health — this tracker is observe-only.
  - **Passive recording, always on**, independent of `targetHealth.enabled`:
    the per-server proxy (`/mcp/{name}/...`, `/a2a/{name}/...`) records a
    failure when the proxy attempt itself fails (excluding a client
    cancel, which records nothing) or the upstream answers `5xx`; any
    status under `500`, `4xx` included, counts as reachable. Federated
    `POST /mcp`'s `tools/list` fan-out and `tools/call` record a failure
    only when the outbound call itself fails (`err != nil` from the
    backend call) — a JSON-RPC-level `error` in the backend's own
    response still counts as reachable, since the server answered. A
    context-caused failure is split two ways: the caller hanging up
    (`context.Canceled`) records nothing, the same client-cancel rule the
    per-server proxy above applies, but a server this gateway actually
    dialed that never answers before the shared fan-out budget expires
    (`context.DeadlineExceeded`) records a real failure — it had a chance
    to answer and did not. A server still waiting for a free fan-out slot
    when that same budget expires — never dialed at all — records
    nothing, since this gateway never gave it the chance.
  - **Active probes are opt-in** (`targetHealth.enabled: true`) and lazy:
    no timer, no background goroutine running on its own. A probe sweep
    is triggered by `/metrics`, `GET /admin/api/targets`, `GET
    /v1/mcp/servers`, or `GET /v1/agents` — whichever is polled first
    once `targetHealth.probeInterval` has elapsed since the last sweep —
    and runs at most one sweep at a time, contacting every configured MCP
    server and agent concurrently. Each probe gets its own timeout: the
    configured `requestTimeout`, capped at `10s`.
    - An MCP server on the Streamable HTTP transport gets an
      `initialize`/session-close handshake; a JSON-RPC error answering
      `initialize` is a failure carrying that message.
    - An MCP server whose URL ends `/sse` (legacy HTTP+SSE transport,
      same exclusion federation itself applies) gets a plain `GET`; the
      response body is closed immediately, **never read** — an SSE
      endpoint streams indefinitely. Reachable iff no transport error and
      the status is under `500`.
    - An A2A agent gets a `GET` of its agent-card path (`AgentConfig.card`,
      or the default `/.well-known/agent-card.json`); a `404` still
      counts as reachable — for example an umbrella agent whose root
      carries no card of its own.
  - **State**: `"healthy"` (succeeded at least once,
    `consecutiveFailures` below `targetHealth.failureThreshold`), or
    `"unhealthy"` (`consecutiveFailures` at or above the threshold,
    whether or not the target has ever succeeded). A target with one or
    two recent failures after a success still reads `"healthy"` until the
    threshold is actually crossed.
  - **`"unknown"` reads two ways**, both sharing one JSON `state` value:
    1. never observed at all — no probe or passive traffic has reached
       this target yet. `GET /admin/api/targets` omits every health field
       but `state`/`consecutiveFailures` for this case.
    2. observed, but never once succeeded, and still below
       `targetHealth.failureThreshold` — the threshold's protection
       against a single transient first failure still applies, so this
       does not jump straight to `"unhealthy"`, but a target this tracker
       has never seen answer is not `"healthy"` either. Every other
       health field is still present here, since there is a real
       observation to show.

    Either way, `llmgateway_target_healthy` emits no sample while `state`
    is `"unknown"` — a gap in the series is honest, a fabricated `1` is
    not.

## Security notes

- API keys are never retained in memory as plaintext after construction —
  only their SHA-256 digests. Lookup is a map lookup on the presented
  key's SHA-256 digest, so the plaintext key is never compared byte by
  byte against a stored secret and a near-miss key leaks no timing
  information about the real one.
- Provider API keys are injected server-side (native passthrough's
  `injectAuth`) and never reach the client; a client's own gateway key is
  stripped before any upstream or target request and never reaches a
  provider, MCP server, or A2A agent. In the other direction, native
  passthrough strips upstream account-identifying response headers
  (`OpenAI-Organization`, `OpenAI-Project`, `Anthropic-Organization-Id`)
  along with `Set-Cookie`, `Strict-Transport-Security`,
  `Content-Security-Policy` and every `Access-Control-*` header
  (`routes_passthrough.go`'s `dangerousResponseHeaders`), so a tenant
  never learns which upstream account serves it. Every response outside
  `/admin` carries `X-Content-Type-Options: nosniff` and
  `Content-Security-Policy: sandbox`, so a browser does not run a
  relayed body as a page under the gateway origin. An upstream
  `X-Content-Type-Options` value replaces the default; an upstream
  `Content-Security-Policy` is always stripped.
- Native passthrough and the MCP/A2A proxy do not forward client identity
  headers: `Cookie`, `Forwarded`, `X-Forwarded-*`, `X-Auth-*`,
  `X-Authentik-*`, `Cf-Access-*`, `X-Real-Ip`, `True-Client-Ip`,
  `Remote-User`, `Remote-Groups`, `Remote-Email`, `Remote-Name`,
  `X-Remote-User` and `X-Remote-Groups`. They also remove every header that
  a `Connection` header names, on the request and on the response. One limit
  applies. When a response `Connection` header contains `close`, Go removes
  that header before the gateway reads it, so the headers that it names pass
  through.
- Native passthrough and the MCP/A2A proxy also do not forward
  `X-Http-Method`, `X-Method-Override`, `X-HTTP-Method-Override`,
  `X-Original-URL` or `X-Rewrite-URL`. An upstream
  can act on these headers instead of the real request line.
- A request that runs as `anonymous` and has an `Origin` header gets 403, except
  a passthrough CORS preflight (see [Anonymous access](#anonymous-access)).
- The per-server MCP proxy binds each session id to its user and server (see
  [MCP session ids](#mcp-session-ids)).
- A client upload that the gateway cannot read to the end gets 400. It does
  not count as a failure of the provider or target.
- Neither kind of key is ever written to a log line — the logging helpers
  (`logger.go`) carry an explicit "never log key material" contract.
  `providerHTTPError`'s `Error()` string (`providers.go`) separately omits
  the upstream response body it still holds as a struct field, so a future
  caller that ever formats the error bare (`%v`) cannot accidentally echo
  provider response content into a log line; today's only caller
  (`writeProviderUpstreamError`) reads that body directly and puts it in
  the client-facing response, never in a log.
- **Every authentication attempt is logged**, through one shared helper
  (`logAuthEvent`, `logger.go`) called at each of the six routes that
  authenticate a request (`llmgateway.go`'s `ServeHTTP`, and
  `routes_unified.go`'s `handleModels`). A failed attempt logs the request
  method, path, and remote address, and returns the usual 401 JSON
  envelope. A successful attempt logs the resolved user's name and the
  route. Neither line ever includes the presented API key — only the
  identity it resolved to, never the key material itself.
- **`GET /metrics` (see [Metrics](#metrics)) exposes per-user and
  per-group cost and usage data**, the identical sensitivity as the admin
  dashboard's JSON API, so it is gated the same way: an admin bearer
  token by default, with an optional, narrowly-scoped `allowedCIDRs`
  bypass for a co-located scraper — never leave it reachable with neither.

## Anonymous usage reporting

Release builds send **one** anonymous "plugin loaded" ping per process, at
startup, so the project can see roughly how many installs exist and which
versions are in use.

**What is sent** — the whole payload:

```json
{ "project": "traefik-llmgateway", "version": "1.0.3", "ts": 1747782200 }
```

**What is never sent:** no identifiers, no hostname or IP in the payload
(the receiving server sees the connection's source address), no machine
information, no configuration, no provider names or base URLs, no API
keys, no user or group names, no model names, and nothing derived from a
request. The gateway sends the three fields above and nothing else.

**When it does not happen at all:**

- **Builds from source stay silent.** The version constant is stamped only
  at release time, so a checkout, a local build, and every test run carry
  the `0.0.0-dev` sentinel and never ping.
- **Failed startups stay silent.** The ping is sent only after the plugin
  constructs successfully, so a rejected configuration is never counted.
- Only once per process, however many routes use the plugin.

**How to turn it off** in a release build — set any one of these in
Traefik's environment to `1`, `true`, `yes` or `on` (case-insensitive;
any other value is ignored and reporting stays enabled):

```bash
DO_NOT_TRACK=1                          # honours the do-not-track.dev convention
OSS_TELEMETRY_DISABLED=1
TRAEFIK_LLMGATEWAY_DISABLE_TELEMETRY=1  # this project only
```

In Kubernetes, add it to the Traefik deployment:

```yaml
env:
  - name: DO_NOT_TRACK
    value: "1"
```

**It cannot affect your gateway.** The call runs in its own goroutine with
a 2-second timeout, never blocks request handling or startup, never
retries, never persists anything, and swallows every error. If the
endpoint is unreachable or blocked by egress rules, nothing happens.

The client is [oss-telemetry](https://github.com/lukaszraczylo/oss-telemetry),
vendored in this repository, so you can read exactly what it does — it is
the plugin's only non-standard-library runtime dependency.

## Known limitations

- **Streaming is delivered buffered, not token-by-token, in the plugin
  form, under the current Traefik + Yaegi combination.** This limitation
  is specific to form (A); the [standalone binary](#deployment-modes)
  streams incrementally, because a compiled `http.Flusher` assertion
  succeeds where Yaegi's synthetic `ResponseWriter` erases the interface.
  The plugin's own code streams correctly
  (proven by its unit tests, which drive the exact same code compiled, not
  interpreted): content is always complete and correct, but a Yaegi
  limitation strips the `http.Flusher` interface from the
  `http.ResponseWriter` crossing from Traefik's compiled dispatcher into
  the interpreted plugin, so no per-chunk flush actually reaches the
  client — the whole response arrives in one batch once the handler
  returns. This is a confirmed, external, still-open upstream bug
  ([traefik/traefik#10269](https://github.com/traefik/traefik/issues/10269),
  labelled `kind/bug/confirmed` by Traefik's own maintainers; see also
  [traefik/yaegi#1600](https://github.com/traefik/yaegi/issues/1600)), not
  a defect in this plugin, and no code-level workaround is known. The
  integration suite's true incremental-delivery timing assertion is gated
  behind `INTEGRATION_STREAMING=1` and skipped by default for exactly this
  reason — re-run it once the upstream issue is fixed.
- **`POST /v1/messages` now intercepts unconditionally, even with
  `passthroughUnknown: true`.** Before this route existed, that path
  fell through to `next` on a `passthroughUnknown` deployment like any
  other unrecognized path. The gateway now answers it directly and
  `next` is never reached for it again — intended, but a real behavior
  change for a deployment currently proxying `/v1/messages` downstream.
  See [Anthropic Messages API — Route
  takeover](#route-takeover).
- **A request rejected before it reaches a provider never consumes
  request-rate quota.** On the unified routes, a malformed body, a missing
  `model` field, or an unknown/denied model (404/403) is rejected before
  `limiter.checkAndCount` runs. `/v1/messages` also decodes the body before
  the rate limiter runs, the opposite order from the admission-before-decode
  default of the unified routes (see [Anthropic Messages
  API](#anthropic-messages-api-v1messages)). On native passthrough and the MCP/A2A proxy, denied provider/target
  access (403), an unsupported `Upgrade` request (501), and a
  path-traversal attempt (400) are all checked before the limiter too.
  Once a request *does* reach a provider adapter,
  though, a translate-time 400 (an unsupported parameter combination) or
  Anthropic's embeddings 501 still count toward the caller's request-rate
  limit — the limiter already ran by then — though neither ever bills a
  token or cost, since usage stays at zero either way. The federated
  `/mcp` endpoint follows the same shape: an unreadable body, an
  unsupported `Upgrade`, or a malformed JSON-RPC envelope are all rejected
  before the limiter runs, but a JSON-RPC-level error discovered AFTER
  dispatch — `method not found`, an unresolvable `tools/call` prefix —
  still counts, since `checkAndCount` already ran by the time the method
  is even looked at.
- **Gateway-to-client responses on passthrough and MCP/A2A routes are
  identity-encoded.** The gateway strips a client's own `Accept-Encoding`
  header before forwarding to the upstream, so Go's `http.Transport` adds
  its own `Accept-Encoding: gzip` and, per its documented contract,
  transparently decompresses a gzip response and strips its
  `Content-Encoding`/`Content-Length` headers before handing it back — the
  client sees plain, uncompressed bytes with no `Content-Encoding` header,
  regardless of what it originally asked for. This covers the gzip case
  Go's `Transport` auto-negotiates; an upstream that used a different
  encoding on its own initiative (never observed against OpenAI,
  Anthropic, or Gemini) would pass through unmodified instead.
- **Image and audio responses are never cost-accounted.** Request
  counters (`requestsPerMinute`/`requestsPerDay`) increment as usual, but
  `images/generations`, `audio/speech`, and `audio/transcriptions` never
  move a token counter and always record cost as 0, regardless of what a
  provider itself would charge for them — a real gap for an operator
  billing on these endpoints, not just an accounting nuance.
- **An upstream response over 32MiB (`maxResponseBytes`, `providers.go`)
  is silently truncated, not rejected.** Every adapter response read — the
  unified chat/embeddings JSON, and the three media endpoints — is capped
  at this limit. `audio/speech`'s streaming copy (`openaiAdapter.audioSpeech`,
  `provider_openai.go`) already committed the upstream's 200 status before
  it starts copying bytes, so a response over the cap simply ends early: no
  error, no truncation signal of any kind, a shorter audio file
  indistinguishable from a genuinely short one. `images/generations` and
  `audio/transcriptions` (`forwardMediaBody`) read their whole response
  before writing a status, so they hit the identical cap with the same
  silent-truncation-into-200 outcome. 32MiB is generous for any of these
  payloads in practice, but nothing enforces or signals the cutoff.
- **The response cache shares entries across every user and group that
  can reach a model.** `cache`'s key (see [Caching](#caching)) carries no
  user identity by design, so two different callers sending the same
  request receive the exact same cached response, including the exact
  same `id`/timing-shaped fields a provider embeds in it. This is
  intentional — a provider's response to an identical request is
  provider-deterministic — but it means the cache is not a per-tenant
  isolation boundary: don't enable it for a deployment where two callers
  must never observe evidence that another caller made the identical
  request.

## Kubernetes

See [`examples/kubernetes.yaml`](examples/kubernetes.yaml) for a complete,
YAML-validated example manifest that `kubectl apply -f` applies cleanly
once Traefik's CRDs (`Middleware`, `IngressRoute`) are installed in the
cluster: a `Secret` holding the users file, a `Middleware` custom resource
carrying the plugin's own configuration (validated against the real `Config`
struct — every field in that example round-trips through `New()`
cleanly), a dummy backing `Deployment`/`Service` (Traefik requires a real
router backend even though this middleware never actually reaches it —
see [Quickstart](#quickstart)), an `IngressRoute` wiring it all to a
host, a second, Host-free `IngressRoute` plus a `VMServiceScrape` for
scraping [`/metrics`](#metrics) (a `ServiceMonitor` works the same way on
a Prometheus-operator cluster — only the CRD kind differs), and a Traefik
Helm values snippet for loading the plugin and wiring provider keys in
from Secrets via environment variables.

The short version:

- Provider keys and the Redis password live in `env:VAR` form inside the
  `Middleware`, sourced from Kubernetes `Secret`s mounted as environment
  variables on the Traefik pod — never as literals in the CR.
- The users file lives in its own `Secret`, mounted as a volume, referenced
  by `users.file` in the `Middleware` spec. Editing that `Secret` (and
  letting it propagate to the mounted file, or restarting the pod if your
  cluster's kubelet doesn't sync `Secret` volumes fast enough for your
  needs) updates the live user set within the 5-second reload window — no
  Traefik restart required.
- Point `redis.address` at your cluster's existing Redis/Valkey/Dragonfly
  rather than standing up a dedicated instance for this plugin — the
  distributed limiter is a client, not a datastore.
- [`/metrics`](#metrics) is served by Traefik itself, not by any backend
  Service, so scraping it needs its own Host-free route (see the example
  manifest's own comment on this — a Host-restricted router alone 404s an
  in-cluster scrape) and its own CIDR/admin-key auth — never point a
  scraper at it without one or the other configured.

### Config hot-reload

Editing the `Middleware` custom resource applies with no pod restart and no
manual reload step. The Kubernetes CRD provider watches `Middleware`
resources natively: on a change, Traefik builds a whole new plugin
instance from the updated config, lets it warm-fill discovery for every
provider with `discovery: true` (see [Model routing](#model-routing)), then
swaps it in for new requests. This repository does not carry evidence of
Traefik's exact draining mechanism for requests already in flight on the
old instance at swap time. What is verified: the integration suite's
sustained-traffic reload test (`TestConfigHotReload`,
`integration/config_hot_reload_test.go`) sends requests throughout the
whole rewrite-and-propagation window and sees zero non-200 responses.
That result means different things depending on whether Traefik's
directory watch actually picks up the change within the test's own
bound. When it does, zero non-200s is evidence of a blip-free reload.
When it does not — a host-dependent propagation delay, not a plugin
defect — the same zero-non-200s result only shows the stack stayed
healthy through an unreloaded rewrite attempt, not that a reload itself
is blip-free.

A rebuilt instance keeps some state and resets the rest:

- **Survives a rebuild**: request/token/cost counters and cached responses,
  both stored in Redis. A counter's key comes from `windowKey`'s
  `(kind, id, metric, window, time)` alone (see
  [Limits and accounting](#limits-and-accounting)) — never from anything
  specific to one Gateway instance — so a new instance reads the exact
  counters the old one wrote. The response cache's keys work the same way.
- **Resets on a rebuild**: the in-process fallback counters (used whenever
  no Redis is configured, and also transparently during a Redis outage
  when `failOpen` is true — the default; see `limiter.storeIncrMulti`,
  `limits.go`), the limiter's and cache's own Redis-outage down-latches,
  and the model registry's discovery cache — a new instance always runs
  its own full warm-fill before serving, rather than inheriting the old
  instance's listing. This is separate from the fallback's own
  TTL-bounded retention (a window's counter still expires and resets on
  its own, per-window schedule, even between rebuilds — see [Limits and
  accounting](#limits-and-accounting)'s "Fallback" bullet): a rebuild
  loses every fallback counter at once, TTL or not.

Two practical implications follow:

- **New models need no config edit at all.** A provider's own
  `discoveryInterval` polls the upstream directly on its own schedule;
  adding a model upstream needs neither a `Middleware` change nor a
  rebuild.
- **The users `Secret` must be a whole-volume mount, never `subPath`.** A
  `subPath` volume mount binds once at pod start — the kubelet never
  updates it again, so a `Secret` change behind a `subPath` mount stays
  invisible to the running pod for its whole lifetime (a documented
  kubelet limitation, not a plugin one). Mount the whole `Secret` as its
  own volume instead, exactly as `examples/kubernetes.yaml`'s
  `additionalVolumeMounts` snippet does: a whole-volume mount updates by
  the kubelet swapping a symlink, and the plugin's own 5-second mtime poll
  (`reloadEvery`, `users_file.go`) picks that swap up with no pod restart.

If you run Traefik's file provider in Kubernetes instead of the CRD
provider — a `ConfigMap`-mounted dynamic config file rather than
`Middleware` resources — point it at the mount with `directory:`, never
`filename:`. A `ConfigMap` update reaches the pod the same way a `Secret`
does: the kubelet swaps a symlink for the whole mounted directory, which
Traefik's single-file `filename:` watch never observes; `directory:`
watches the directory itself and picks the swap up. The same
`directory:` requirement also holds for local/Docker Desktop development
against this plugin: a single file's fsnotify watch does not fire
reliably over Docker Desktop's VirtioFS bind mount, which is why this
repository's own integration stack (`integration/traefik/traefik.yml`)
uses `directory:` rather than `filename:`.

## Development

```sh
make test            # go test ./... -count=1
make lint            # gofmt -l . && go vet ./...
make yaegi-check      # interprets the plugin with Yaegi, exercises .traefik.yml's testData
make admin-ui         # rebuilds webui/ (npm ci && vite build) and regenerates
                      # admin_assets_gen.go — needed only after a webui/ source change
make integration      # docker-compose: real Traefik, real Redis, mock providers; brings the
                      # stack up, waits for it, runs the suite, always tears it down after
make integration-keep # same run, but leaves the stack up afterward for debugging —
                      # tear it down yourself with `make integration-down` when done
make build-binary     # builds the standalone binary (form B) to bin/llmgateway
make docker-build     # multi-arch image via buildx; override IMAGE/PLATFORMS/DOCKER_OUTPUT
make run-local        # builds, then runs the binary against LLMGW_CONFIG
```

The tests stay beside the code, because they use private code of the package.
Name a test file after the source file that it tests: `limits.go` has
`limits_test.go`. If that file is too long, add a topic: `limits_store_test.go`.
Put shared test helpers in `helpers_test.go`. The repository checks are in
`repository_test.go`, and the security regressions are in `security_test.go`.

`make admin-ui` needs Node (developed against v22 / npm 11) but nothing
else does: `admin_assets_gen.go` is committed, so `make test`/`make
lint`/`make yaegi-check`/`make integration`/CI never invoke Node at all.
Regenerate it after editing anything under `webui/`, then commit both the
`webui/` change and the regenerated `admin_assets_gen.go` together.

Also run before committing (not wired into `make lint`, since it needs a
separate binary): `golangci-lint run ./...` and
`golangci-lint run --enable=gosec ./...` (gosec applies to `_test.go`
files too), plus `fieldalignment ./...`
([`golang.org/x/tools/go/analysis/passes/fieldalignment`](https://pkg.go.dev/golang.org/x/tools/go/analysis/passes/fieldalignment)).
All are 0-issues on this repository as of this commit.

The interpreted plugin package is effectively stdlib-only — a hard
constraint of Yaegi interpretation, not a style preference.
[`resp.go`](resp.go) is the clearest example: a hand-rolled, ~400-line
RESP2 client instead of `go-redis`, which proved unsuitable for Yaegi
interpretation. Two third-party modules exist in `go.mod` and neither
weakens that: [oss-telemetry](https://github.com/lukaszraczylo/oss-telemetry)
is the root package's one runtime dependency (see [Anonymous usage
reporting](#anonymous-usage-reporting)), and `go.yaml.in/yaml/v3` is
imported **only** by `cmd/gateway`, never by the root package.

That second constraint is deliberate and load-bearing: keeping YAML out of
the root package keeps the interpreted surface small and the catalog story
honest. Nothing enforces it automatically — `make yaegi-check` resolves
the module out of `vendor/` and stays green even with the import moved to
the root — so it is a review rule, noted here and in `cmd/gateway`'s own
package comment.

### Catalog

The plugin is listed, and the catalog serves the released tags.

[`.traefik.yml`](.traefik.yml) carries a `basePkg` override
(`traefikllmgateway`) because Traefik's Yaegi middleware loader otherwise
binds the interpreted package under
`strings.ReplaceAll(path.Base(import), "-", "_")` — `traefik_llmgateway`
— which does not match this package's actual `package traefikllmgateway`
declaration. This was discovered running the plugin in real Traefik for
the first time; see the comment in `.traefik.yml` itself. The catalog's
own analyzer (piceus) accepts the override the same way real Traefik
does, which the successful listing confirms.

Note that the catalog renders `.traefik.yml`'s description with a plain
CommonMark renderer: GitHub callout syntax (`> [!WARNING]`) and mermaid
blocks appear as literal text there, so keep that file's prose to plain
Markdown.

## License

[MIT](LICENSE) — Copyright (c) 2026 Lukasz Raczylo.
