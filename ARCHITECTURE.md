# Architecture

[简体中文](ARCHITECTURE.zh-CN.md)

## Target shape

```text
Internet
  -> VM static public IP
  -> platform gateway container :80/:443
    -> embedded Caddy runtime
    -> route table
    -> explicit private upstreams or co-located Docker containers

Operators
  -> management UI/API :8080 or management host route
```

The platform is intentionally packaged as one gateway image. The control plane owns route and certificate policy state and renders Caddy JSON configuration. Caddy is built with the Azure DNS provider and handles HTTP, HTTPS, HTTP-01/DNS-01 certificate management, websocket upgrades, and reverse proxy behavior.

## Runtime components

- Gateway process: starts the API server, reconcile loop, and Caddy runtime.
- Caddy runtime: required child process that listens on the default 80/443 endpoints plus configured listener ports and receives generated config over a local admin endpoint: by default a `0600` Unix socket under the platform state directory, with Caddy config autosave disabled. Startup or unexpected runtime failure terminates the container for orchestrator restart.
- Route sources: persisted listeners, backend pools, and routing rules, plus optional Docker discovery for co-located workloads.
- Reconciler: serializes rendering, Caddy loading, and applied-revision commits. Startup/background runs use applied resources; manual Apply captures desired resources. The API reads request bodies before the mutation lock, rechecks authentication under it, and releases it at local commit. Health and separately serialized Azure operations run outside both locks with cancellation and generation-checked status publication.
- Request security baseline: emits native Caddy matchers and handlers before each proxy for body-size limits, denied methods and paths, and direct-client IP/CIDR policy.
- Settings store: atomically persists Console-managed security, authentication, desired deployment, and Azure settings. Security, token and certificate policy updates confirm Caddy loading before persistence and API-state publication, using applied routes and compensating runtime rollback on failure. Deployment and Azure client changes activate on restart.
- Health checker: probes upstream health paths with at most 8 concurrent requests and a 10-second round budget, preserving route order and recording readiness.
- Audit logger: appends route, bind, reconcile, DNS, and NSG change summaries to JSONL state.
- Management UI: static assets embedded in the Go binary and served by the API process.
- Runtime probes: `/livez` reports control-plane liveness; `/readyz` and compatibility endpoint `/healthz` require Caddy readiness.

## VM flow

```text
listeners + backend pools + routing rules -> route compiler -> runtime route model -> Caddy config
legacy Route API / Docker bind ------------^             ^
local Docker Engine -> optional discovery ----------------+
```

On a standalone gateway VM, Docker discovery is disabled and Console/API routes point to private VNet IPs or DNS names. On a co-located Docker host, discovery can read labels through a restricted socket proxy. Workloads should not publish host ports directly; they should share a private Docker network with the gateway container.

## State and persistence

The platform stores versioned routing resources, audit data, the Console certificate policy, and Console-managed settings under `/data/platform`. `settings.json` contains the admin token; it and other sensitive state are created with mode `0600` on POSIX filesystems. Legacy route files are atomically migrated to listeners, backend pools, and routing rules. Caddy certificate storage uses `/data/caddy`. All of `/data` must be persistent in production. The Azure VM deployment bind-mounts `/var/lib/caddy-reverse-proxy`; `start.sh` uses `~/docker_files/caddy-reverse-proxy` on an existing host.

The v3 routing envelope atomically stores desired/applied snapshots and revisions; the public resource/ZIP format remains v2. Old v1/v2 files become an applied baseline on migration. Pending ordinary edits survive restart without activation. ZIP imports are staged in memory, then persisted per file after Caddy accepts the candidate; returned failures trigger compensation, but cross-file crash atomicity is not guaranteed.

The envelope also retains one previous successful routing snapshot. Preview binds the exact explicit snapshot and import identity under the same mutation lock used for confirmation. A rollback uses the ordinary load/commit path, not a file swap; applied-only retries never publish desired state. The dashboard reads confirmation and inventory samples rather than initiating discovery, issuance or cloud queries.

Empty and `/` path prefixes share one canonical empty root. Equivalent root rules on the same listener are rejected, including in legacy files; ambiguous files remain untouched for operator correction.

Azure ownership is a stable local `azure-instance-id`, excluded from configuration archives. DNS writes/deletes validate that owner and use ETags; NSG names are instance-scoped. Legacy or foreign resources are not automatically adopted. HTTP and HTTPS endpoints render as separate Caddy servers. The internal management proxy preserves API credentials to loopback while business protected proxies strip them; management static assets are public and API authentication is mandatory when a management hostname is configured.
