# Architecture & Reference

Detailed transport architecture, event inference logic, SSE streaming semantics, full environment variable reference, and upstream parity notes for `gopowerwall`. For quick-start installation and usage, see [README.md](README.md).

## Backend Transport & Failover

`gopowerwall` supports five Powerwall transports selected explicitly or auto-detected (`--host` picks `local`; otherwise FleetAPI config, then Cloud auth file in `--authpath` / `$PW_AUTH_PATH`):

- **`local`**: Gateway HTTPS REST API using self-signed TLS and session cookie/token auth.
- **`tedapi`**: Protobuf queries over `/tedapi` on the gateway's own WiFi AP (`192.168.91.1`).
- **`v1r`**: RSA-signed TEDAPI transport for Powerwall 3 over wired LAN/vendor subnets (`--rsa_key_path`).
- **`cloud`**: Tesla Owner API using `.pypowerwall.auth` (or bootstrapped from `TESLA_REFRESH_TOKEN`), refreshing expired OAuth2 access tokens automatically and persisting them back to disk.
- **`fleetapi`**: Official Tesla Fleet API using `.pypowerwall.fleetapi` with automatic OAuth2 token refresh.

After initial connection, `Powerwall.Connect` cascades **Local → FleetAPI → Cloud → Local** on failure within a single call.

## Upstream Parity & Known Gaps

- Tracks [pypowerwall](https://github.com/jasonacox/pypowerwall) `v0.27.0` (Proxy `t117`, commit `193f44c121`).
- Implemented CLI commands: `get`, `set`, `scan`, `proxy`, `version`.
- Guidance-only CLI stubs (print instructions instead of running interactive OAuth/RSA registration flows): `setup`, `authtoken`, `register`, `cloudcheck`, `tedapi`.
- Proxy route `/fans/pw` is not yet implemented.
- `PW_HTTPS` is honored by the standalone `proxy` binary (`cmd/proxy`) using `localhost.crt`/`localhost.key` (or `PW_HTTPS_CERT`/`PW_HTTPS_KEY`). The `gopowerwall proxy` subcommand currently serves plain HTTP only.

## `GET /event` — Storm Watch & Backup Event Inference

Returns JSON describing whether a storm watch or backup event is active:

```json
{
  "active": true,
  "kind": "backup",
  "source": "cloud",
  "real_mode": "self_consumption",
  "reserve_percent": 20,
  "grid_charging": true,
  "inferred": true
}
```

- `kind` is `storm_watch`, `backup`, or `none`; `source` is `cloud`, `tedapi`, or `fleetapi`; optional fields are omitted when unknown and timestamps are UTC.
- `storm_watch`: Tesla's `live_status` reports `storm_mode_active`.
- `backup` (reported): TEDAPI reports a backup event (including manual/scheduled max-backup; `ends_at` omitted since TEDAPI does not supply it) or operation mode is `backup`.
- `backup` (`"inferred": true`): Cloud and FleetAPI do not expose manual max-charge events, so the proxy infers one when:
  - mode is `self_consumption` and `storm_mode_active` is false;
  - battery charges at least `1 kW` and at least `1 kW` above solar while importing from the grid;
  - state of energy is more than `2` points above reserve.
  - Once active, it stays active while charging remains `300 W` above solar and clears when charging stops or SOE drops to reserve. `ends_at` is never set.
- Mode and reserve come from `site_info` rather than the defaulting `/api/operation` view. Missing signals never infer `none`; unavailable upstreams return HTTP `504` (`501` for local-only connections).
- Cached for `30` seconds.

## Server-Sent Events (`/stream`)

`GET /stream` pushes updates only when JSON changes instead of forcing clients to poll `/aggregates` and `/soe`:

```bash
curl -N http://localhost:8675/stream
curl -N 'http://localhost:8675/stream?events=aggregates'
```

| Event | Data |
| --- | --- |
| `aggregates` | Identical JSON body to `/aggregates` |
| `soe` | Identical JSON body to `/soe` |
| `meta` | `{"source":"local"\|"cloud","interval_ms":N}` on connect and after recovery |
| `error` | `{"error":"gateway fetch failed"}` once when upstream fetches begin failing |

- `id` is the gateway fetch time in unix milliseconds; `: ping` keepalive sent every `15s`; `retry: 3000`.
- A single shared poller runs **only while at least one client is connected**, polling every `PW_STREAM_INTERVAL` (minimum `250ms` locally; never below `30s` in cloud/FleetAPI modes) and backing off exponentially up to `10s` on errors.
- `/aggregates` and `/soe` include `X-PW-Fetched-At` (unix ms). `GET /stream/meta` returns `{"subscribers","interval_ms","last_fetch_unix_ms","last_error","source"}`.

## Proxy Route Surface

Default listen address is `0.0.0.0:8675`:

- Telemetry: `/aggregates`, `/soe`, `/vitals`, `/strings`, `/csv`, `/csv/v2`, `/pod`, `/freq`, `/temps/pw`, `/alerts/pw`
- Events & streaming: `/event`, `/stream`, `/stream/meta`
- Operations & health: `/stats`, `/health`, `/version`, `/help`
- Control: `/control/*` (disabled unless `PW_CONTROL_SECRET` is set)
- Facade & gateway passthrough: `/pw/*`, allow-listed `/api/*`, and embedded web UI at `/`

## Environment Variables (`PW_*`)

| Env var | Default | Purpose |
| --- | --- | --- |
| `PW_HOST` | (empty) | Powerwall gateway IP/hostname |
| `PW_PASSWORD` | (empty) | Customer password |
| `PW_EMAIL` | `email@example.com` | Tesla account email (cloud mode) |
| `TESLA_REFRESH_TOKEN` | (empty) | Refresh token from [tesla_auth](https://github.com/adriankumpf/tesla_auth); bootstraps `.pypowerwall.auth` |
| `TESLA_ACCESS_TOKEN` | (empty) | Optional access token from `tesla_auth` to seed bootstrap |
| `PW_GW_PWD` | (empty) | Gateway WiFi password (TEDAPI/`v1r`) |
| `PW_RSA_KEY_PATH` | (empty) | RSA private key path (`v1r`) |
| `PW_TIMEZONE` | `America/Los_Angeles` | Local timezone for time-based fields |
| `PW_SITEID` | (empty) | Tesla energy site ID (multi-site cloud/FleetAPI accounts) |
| `PW_AUTH_PATH` | (empty) | Directory holding auth/config files |
| `PW_AUTH_MODE` | `cookie` | Local gateway auth mode: `cookie` or `token` |
| `PW_CACHE_FILE` | `.powerwall` (under `PW_AUTH_PATH`) | Local session cache file |
| `PW_BIND_ADDRESS` | (empty — all interfaces) | Proxy bind address |
| `PW_PORT` | `8675` | Proxy listen port |
| `PW_DEBUG` | `false` | Enable debug logging |
| `PW_CACHE_EXPIRE` | `5` | Response cache TTL (seconds) |
| `PW_BROWSER_CACHE` | `0` | Static asset `Cache-Control` max-age (seconds) |
| `PW_TIMEOUT` | `5` | Gateway request timeout (seconds) |
| `PW_POOL_MAXSIZE` | `15` | HTTP connection pool size |
| `PW_HTTPS` | `no` | `yes` / `http` / `no` (standalone `proxy` binary only) |
| `PW_HTTPS_CERT` | (empty) | Custom TLS certificate path when `PW_HTTPS=yes` |
| `PW_HTTPS_KEY` | (empty) | Custom TLS private key path when `PW_HTTPS=yes` |
| `PW_STYLE` | `clear` | Web UI background style |
| `PW_CONTROL_SECRET` | (empty) | Shared secret required for `/control/*` |
| `PW_WIFI_HOST` | (empty) | Fallback WiFi TEDAPI host for `v1r` and multi-PW3 followers |
| `PW_TEDAPI_API_VERSION` | `V2024_06` | TEDAPI query version (`V2024_06` or `V2026_06`) |
| `PW_TEDAPI_AUTH_MODE` | `basic` | TEDAPI auth mode: `basic` or `bearer` |
| `PW_NEG_SOLAR` | `true` | Allow negative solar readings through unmodified |
| `PW_SITE_ZERO_THRESHOLD` | `0` | Zero out site power within this `±W` band |
| `PROXY_BASE_URL` | `/` | Base path prefix for reverse-proxy deployments |
| `PW_SUPPRESS_NETWORK_ERRORS` | `false` | Suppress network error logging |
| `PW_NETWORK_ERROR_RATE_LIMIT` | `5` | Rate limit for network error logs |
| `PW_STREAM_INTERVAL` | `1s` (min `250ms`) | `/stream` poll interval (`30s` floor in cloud/FleetAPI mode) |
| `PW_FAIL_FAST` | `false` | Serve cached data immediately once degraded |
| `PW_GRACEFUL_DEGRADATION` | `true` | Serve last-known-good cached data on live failure |
| `PW_HEALTH_CHECK` | `true` | Include connection health in `/health` and `/stats` |
| `PW_CACHE_TTL` | `30` | Max age (seconds) of degraded-mode cached data |
| `PW_TEDAPI_RECOVERY` | `true` | Enable automatic TEDAPI recovery probing |
| `PW_TEDAPI_PROBE_INTERVAL` | `30` (min `5`) | TEDAPI health probe interval (seconds) |
| `PW_FIRMWARE_CHECK_INTERVAL` | `300` (min `30`) | Firmware version poll interval (seconds) |
