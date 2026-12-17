# YTsaurus Task proxy

YTsaurus operations often require deploying web services. These can be debugging UIs (such as Spark UI in [SPYT](https://ytsaurus.tech/docs/en/user-guide/data-processing/spyt/overview)), ML model inference servers, or APIs inside jobs.

Operation jobs run on cluster exec nodes, so services bind to network ports on these nodes — to receive incoming traffic. However, when attempting to directly access services inside a job, difficulties arise:

- Network isolation: the user may not have direct network access to exec node IP addresses (they may be in a closed perimeter).
- Dynamic addressing: even with network access, jobs can move between nodes, so the host and port of services constantly change.
- Security: direct access to a port on a node bypasses YTsaurus authentication mechanisms. Access control to the operation is not enforced.

_Task proxy_ solves these problems by providing a single entry point. It allocates stable domains (FQDN) for each service and verifies user access rights before redirecting the request inside the job.

For more information, refer to:
- [User docs](https://ytsaurus.tech/docs/user-guide/proxy/task) for usage examples,
- [Spark UI](https://ytsaurus.tech/docs/user-guide/data-processing/spyt/spark-ui) to learn how to open UI of [SPYT](https://ytsaurus.tech/docs/en/user-guide/data-processing/spyt/overview) clusters and jobs,
- [Admin docs](https://ytsaurus.tech/docs/admin-guide/install-task-proxy) for installation instructions.

## Configuring routing

All three routing modes are enabled by default. Set the corresponding startup
flag or Helm value to `false` to disable a mode independently.
The chart omits arguments for enabled modes so the defaults work with older
server images. To disable a mode, use a server image that supports these flags
and select it with `server.image.tag`.

| Routing mode | Server flag | Helm value | When to use it |
| --- | --- | --- | --- |
| Hostname | `-routing-hostname` | `routing.hostname` | Browser UIs such as Spark UI that need separate origins. |
| Request headers | `-routing-headers` | `routing.headers` | API clients that can set task selector headers on a shared endpoint. |
| URL path | `-routing-path` | `routing.path` | API clients that select a service by URL on a shared endpoint. |

For example, set these Helm values to allow only path routing:

```yaml
routing:
  hostname: false
  headers: false
  path: true
```

Disabling all three modes makes service requests return HTTP 404 with or without
authorization enabled. The `services` table continues to list the hash-based
hostname as the service identifier.

## Accessing a service by path

Path routing accepts the configured base domain and `task-proxy.<base-domain>`.
Point DNS for the chosen hostname at task proxy, include it in the TLS certificate,
and preserve the request hostname if an ingress forwards the traffic.

- `/tasks/<service-descriptor-hash>`
- `/tasks/alias/<operation-alias>/<task-name>/<service>`
- `/tasks/id/<operation-id>/<task-name>/<service>`

Operation aliases must be 1–30 characters long and may contain only lowercase
ASCII letters (`a-z`), digits (`0-9`), and underscores (`_`).

For example, request
`https://task-proxy.my-cluster.ytsaurus.example.net/tasks/alias/my_operation/worker/api/status`
with an `Authorization: OAuth <token>` or `Authorization: Bearer <token>` header
or the configured YTsaurus authentication cookie when authorization is enabled.
When header routing is enabled, task selector headers take precedence over path
routing.

The proxy forwards this example as `/status`. It preserves the query string and
forwards a bare selector, with or without a trailing slash, as `/`.

Browser documents served by path on the same host and port share an origin
across services. Path routes strip cookies before forwarding requests and
responses. When YTsaurus authorization is enabled, the proxy also strips
`Authorization` before forwarding to the service. When it is disabled, the
service can use `Authorization` for its own authentication.

## Annotating an operation

To publish services from a regular YTsaurus operation, add the `task_proxy` annotation to its specification. `enabled` is required; `tasks_info` describes services by task name, service name, protocol, and zero-based job port index.

```yson
<"task_proxy"={
    "enabled"=%true;
    "tasks_info"={
        "worker"={
            "api"={
                "protocol"="http";
                "port_index"=0;
            };
            "grpc"={
                "protocol"="grpc";
                "port_index"=1;
            };
        };
    };
}>
```

`protocol` must be `http`, `grpc`, or `websocket`. A `websocket` service is proxied like `http`, but Envoy additionally accepts the `Upgrade: websocket` handshake on its routes; after the upgrade the connection is tunneled to the job. Note that `stream_idle_timeout_seconds` still applies to an idle WebSocket connection, so raise it or set it to `0` for connections that stay silent for a long time. If `tasks_info` is omitted, task-proxy publishes every job port as an HTTP service named `port<N>`.

The annotation can also override request timeouts for every service in that operation:

```yson
<"task_proxy"={
    "enabled"=%true;
    "route_timeout_seconds"=600;
    "stream_idle_timeout_seconds"=120;
}>
```

- `route_timeout_seconds` is the maximum time to receive a complete upstream response after Envoy has received the full request.
- `stream_idle_timeout_seconds` is the maximum period without request or response traffic.
- Both values are non-negative integer seconds. `0` explicitly disables the corresponding timeout; an omitted value inherits the global Helm setting.

The Helm defaults are 2 seconds for connecting to a job, 15 seconds for a complete response, and 300 seconds for a stream idle period. Configure them through `timeouts.connectTimeoutSeconds`, `timeouts.routeTimeoutSeconds`, and `timeouts.streamIdleTimeoutSeconds`.

## Authorization and YT request timeouts

| Helm value | Server flag | Default | Scope |
| --- | --- | --- | --- |
| `timeouts.authCheckTimeout` | `-auth-check-timeout` | `800ms` | Entire Envoy `ext_authz` check. |
| `timeouts.ytLightRequestTimeout` | `-yt-light-request-timeout` | `10s` | One light YT SDK call, including retries and backoff, for both service and user clients. |

Use positive Go durations with units, such as `800ms` or `2.5s`. With
`helm upgrade --reuse-values`, missing settings use the defaults.

On a cache miss, `WhoAmI` and `CheckOperationPermission` share the same Envoy
authorization deadline. The server logs both configured values at startup.

## Monitoring requests by user

Per-user request metrics are off by default. To expose
`yt_task_proxy_user_requests_total{user,cache,auth_result}` on
`/metrics/prometheus`, set `monitoring.userRequestMetricsEnabled: true` in Helm
or pass `-user-request-metrics-enabled` to the server. With
`monitoring.enabled: true`, the Helm chart configures scraping for server and
Envoy metrics through the internal `<release>-metrics` service. Run one Task
Proxy release per namespace.
The `job` label keeps the release name and the `service` label uses the new
service name. Update custom scrape targets and queries that filter on the old
service name.

Before enabling per-user metrics, restrict access to TCP port 9102 on Task Proxy
Pods to trusted scrapers and restrict access to the monitoring backend. The
metrics endpoint accepts unauthenticated requests on the Pod IP. For Kubernetes
workloads, use an ingress NetworkPolicy supported by your network plugin. Allow
TCP 9102 from the scraper Pods, preserve ingress needed on other ports, and
check that other policies selecting Task Proxy Pods grant no broader access to
TCP 9102. [Kubernetes Network Policies](https://kubernetes.io/docs/concepts/services-networking/network-policies/#the-two-sorts-of-pod-isolation)

The counter increments once for each authorization request with a verified
YTsaurus login, including requests denied by the operation permission check.
Requests that bypass authorization or fail before a login is known are excluded.
For gRPC streams and WebSockets, the counter measures authorization of the
request or handshake.

- `user` is the verified YTsaurus login.
- `cache` describes the operation permission cache. It is `hit` when a valid
  entry is available on the initial lookup, `miss` when there is no valid
  entry on that lookup (including requests waiting for an in-flight check),
  or `disabled` when the cache is off.
- `auth_result` is the final authorization outcome. The current outcomes are
  `allowed`, `permission_denied` for an operation ACL denial,
  `invalid_operation_id`, and the existing `infra_*` failure reasons such as
  `infra_context_deadline_exceeded` and `infra_grpc_unavailable`. A cached
  decision retains its outcome. Background cache refreshes are excluded from
  this counter.

Each replica periodically removes series that have had no requests for at
least 24 hours. The number of retained series depends on the number of
distinct label combinations seen within that window. Set
`monitoring.userRequestSeriesTTL` in Helm or `-user-request-series-ttl` on the
server to change the idle TTL. Use a positive Go duration longer than the
scrape interval and the query windows used for
`rate` and `increase`. The first request after removal creates a counter
starting at one. Previously scraped samples remain in the monitoring backend
according to its retention policy.

Set `monitoring.userRequestMaxUsers` in Helm or `-user-request-max-users` on
the server to cap the number of distinct logins tracked by each replica.
The default of `0` tracks all verified logins. A tracked login keeps all
its cache and outcome series and frees its slot when its last series expires.
Each scrape exports at most the configured number of logins. A login admitted
during a full scrape can appear in the next scrape.
At capacity, requests from other verified logins increment
`yt_task_proxy_user_requests_overflow_total` without creating per-user
series. The limit affects metric collection only.

When rate limiting is added, a rejected request can use
`auth_result="rate_limited"` in the same counter. The `cache` label will still
describe the ACL lookup.

Use these PromQL expressions for a single user. Filter by deployment labels
such as `namespace` and `job` when sharing a monitoring backend.

```promql
# Graph the user's average RPS over the last 5 minutes.
sum by (user) (rate(yt_task_proxy_user_requests_total{user="alice"}[5m]))

# Estimate the user's total requests over the last hour.
sum by (user) (increase(yt_task_proxy_user_requests_total{user="alice"}[1h]))

# Break down the user's requests by cache status over the last hour.
sum by (cache) (increase(yt_task_proxy_user_requests_total{user="alice"}[1h]))

# Break down the user's denied and failed requests by cache status and result.
sum by (cache, auth_result) (increase(yt_task_proxy_user_requests_total{user="alice",auth_result!="allowed"}[1h]))
```

Calculate `rate` or `increase` for each series before summing across replicas
so that Prometheus can account for counter resets. `increase` extrapolates
between scrapes and may return a fractional count. For each new series,
Prometheus uses the first scrape as the starting value and calculates changes
from subsequent samples. For example, if the first denial creates a series and
every scrape reads `1`, the counter still shows one denial, but `increase`
reports zero. This applies per replica and combination of labels.

Example Prometheus alerting rule for sustained load from one user:

```yaml
groups:
  - name: task-proxy-user-requests
    rules:
      - alert: TaskProxyHighUserRPS
        expr: sum by (user) (rate(yt_task_proxy_user_requests_total{user="alice"}[5m])) > 100
        for: 10m
        annotations:
          summary: "Task Proxy request rate for {{ $labels.user }} exceeds 100 RPS"
```

## Development

Run the PromQL checks for newly observed user request series with
`promtool test rules tests/promql/user_requests_test.yaml`.

Install chart to cluster from local directory using:

```sh
helm install task-proxy \
    -n ${NAMESPACE} \
    -f values.yaml \
    ./chart
```

Run all Go tests (including startup validation and delayed HTTP checks for both YT clients) with `make test`. With Helm installed, this also runs chart regressions for default/custom values and upgrades reusing old values; CI installs Helm for these checks. The optional Envoy integration test requires Docker Desktop or Colima with `host.docker.internal` support and a local Envoy image:

```sh
docker pull envoyproxy/envoy:v1.36-latest
cd server
TASK_PROXY_ENVOY_IMAGE=envoyproxy/envoy:v1.36-latest \
  go test ./pkg -run '^TestEnvoyAuthorizationTimeout$' -v -count=1
```

It publishes generated snapshots over xDS, reads back the active timeout from Envoy's `config_dump`, and exercises the real authorization handler against a delayed local YT stub. It verifies the old 800ms deadline, acceptance of a 1s response with a 2s budget, cache population, and failure after the new deadline. It creates and removes its own local container and does not contact a YT cluster.
