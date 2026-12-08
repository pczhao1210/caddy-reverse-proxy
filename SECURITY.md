# Security

[简体中文](SECURITY.zh-CN.md)

## Public edge model

The platform container is a public edge gateway. Only ports 80 and 443 should be exposed to the Internet by default. Expose a custom listener port only when a route requires it, and constrain its NSG source prefixes where possible. The management port 8080 should be private, bound to localhost, protected by VPN, or exposed through a dedicated authenticated management host.

## Management API

The lightweight management API uses an admin token or token allowlist. An SSH tunnel is a transport boundary, not a replacement for API authentication. Bind both tunnel endpoints to loopback, restrict SSH sources, retain the Caddy Admin Unix socket and isolate untrusted Docker peers. Do not give application users a management token. Set `GATEWAY_ADMIN_TOKEN` or `GATEWAY_ADMIN_TOKENS` to random values (32–512 characters from `A-Z a-z 0-9 . _ ~ -`). Invalid tokens are rejected, token comparison is constant-time and Caddy access logs drop gateway token headers.

The Console **Settings** page can rotate the admin token. Rotation takes effect immediately and invalidates the old token only after Caddy accepts the configuration and settings are persisted. An uncommitted update returns HTTP 503 and retains the previous management credentials; failed runtime restoration is reported and requires operator attention. Console-managed settings are stored in `/data/platform/settings.json` with mode `0600`; the file contains the token in the form required for authentication. Protect the persistent disk, backups, and all of `/data` as secret-bearing state.

Protected routes remove every enabled gateway credential header before proxying the request. If an upstream needs its own `Authorization` header, disable bearer-token gateway auth and use a dedicated gateway header.

The Console **Security** page controls request-body limits, denied methods and paths, direct-client CIDR policy, internal route ranges, and which token headers protected routes accept. Keep at least one protected-route token policy enabled. `remote_ip` is the peer connected directly to Caddy; do not treat forwarded headers as trusted client identity without a separately configured trusted-proxy design.

## Docker socket

Do not expose `/var/run/docker.sock` directly to untrusted containers or networks. The VM profile can use `make compose-up-proxy` to route discovery through a Docker socket proxy with limited inspection permissions.

## Caddy admin endpoint

By default, Caddy's admin endpoint is a Unix socket at `<GATEWAY_STATE_DIR>/caddy-admin.sock` with mode `0600`, so other processes in the same network namespace (including the host network used by the standalone Azure deployment) cannot reach it over TCP. Caddy config autosave is disabled because the control plane persists desired state. An explicit `GATEWAY_CADDY_ADMIN_ENDPOINT=http://127.0.0.1:2019` restores the loopback TCP listener; it must never be publicly reachable.

## Azure identity

Prefer the VM system-assigned managed identity for both control-plane Azure operations and Azure DNS-01. The standalone VM script creates that identity, but role assignment remains manual. Grant `DNS Zone Contributor` on managed zones and `Network Contributor` on the target NSG when NSG reconciliation is enabled. App Registration is available for DNS-01 in environments without managed identity; its client secret is stored only in `/data/platform/certificate.json` and is never returned by the API. The file is created with mode `0600` on POSIX filesystems. Never bake client secrets, service principal passwords, or local Azure tokens into the image.

## Network rules

The VM NSG should allow public TCP 80/443 and only the custom listener ports that are intentionally public; restrict TCP 22 to an operator CIDR or private management path. Port 8080 remains bound to VM loopback and must not have an inbound rule. Restrict backend ports to the gateway VM private IP or subnet. The deployment script does not change backend NSGs or host firewalls.

## Dependency applicability evidence

Custom Caddy builds carry audited Smallstep JOSE v4 migration patches and target-specific import/binary evidence. OpenPGP applicability statements must be used only through the hash-verifying scan wrapper, never as a global ignore. Publishing requires both architecture candidates and the patched upstream base-version SBOM to pass scanning. Raw findings remain available; zero applicable findings are not a permanent security attestation. Patch provenance, compatibility changes and removal criteria are documented in [operations](docs/operations.md#local-jose-migration-and-evidence-bound-scanning).
