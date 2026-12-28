# gopowerwall

[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](https://opensource.org/licenses/MIT)

Idiomatic Go port of [pypowerwall](https://github.com/jasonacox/pypowerwall) for Tesla Energy Gateways (Powerwall 2, Powerwall+, and Powerwall 3). Ships a typed Go client, CLI, and drop-in HTTP proxy compatible with existing Home Assistant, Telegraf, and Grafana setups.

> [!NOTE]
> Community Go implementation, not affiliated with or endorsed by Tesla, Inc. or the pypowerwall project. Tracks upstream `pypowerwall` `v0.27.0` (Proxy `t117`).

## Connection Modes

| Mode | Flag | Transport | Credentials |
| --- | --- | --- | --- |
| Local | `--local` | Gateway HTTPS REST API | `--host`, `--password` (last 5 chars of gateway password) |
| TEDAPI WiFi | `--tedapi` | Protobuf over `192.168.91.1` | `--gw_pwd` (gateway WiFi password) |
| TEDAPI `v1r` LAN | `--v1r` | RSA-signed LAN TEDAPI (PW3) | `--host`, `--gw_pwd`, `--rsa_key_path` |
| Cloud | `--cloud` | Tesla Owner API | `.pypowerwall.auth` or `TESLA_REFRESH_TOKEN` |
| Fleet API | `--fleetapi` | Official Tesla Fleet API | `.pypowerwall.fleetapi` |

If no mode flag is passed, `gopowerwall` auto-selects `local` when `--host` is set, otherwise looks for FleetAPI config or Cloud auth in `--authpath` (`$PW_AUTH_PATH`).

## Install

### Go

```bash
go install github.com/blackbirdworks/gopowerwall/cmd/gopowerwall@latest
go install github.com/blackbirdworks/gopowerwall/cmd/proxy@latest
```

### Docker

```bash
docker pull ghcr.io/blackbirdworks/gopowerwall:latest
```

### Binary Releases & Source

Download prebuilt archives from [Releases](https://github.com/BlackbirdWorks/gopowerwall/releases), or build locally with `make build`.

## CLI Quick Start

```bash
# Read status/power levels from a gateway on the LAN (text, json, or csv)
gopowerwall get --local --host 192.168.91.1 --password abcde --format json

# Read over TEDAPI (gateway WiFi AP)
gopowerwall get --tedapi --gw_pwd <gateway_wifi_password>

# Set operating mode and backup reserve
gopowerwall set --local --host 192.168.91.1 --password abcde --mode self_consumption --reserve 20

# Discover gateways on the local network
gopowerwall scan 192.168.1.0/24 --json

# Start the HTTP proxy (default: 0.0.0.0:8675)
gopowerwall proxy --local --host 192.168.91.1 --password abcde --port 8675
```

### Tesla Cloud Mode Setup

Obtain a refresh token using [tesla_auth](https://github.com/adriankumpf/tesla_auth), then place `PW_EMAIL` and `TESLA_REFRESH_TOKEN` in environment variables or a `.env` file next to the binary (real environment variables take precedence). On first connect, `gopowerwall` bootstraps `.pypowerwall.auth` and automatically refreshes access tokens in place.

See [examples/metrics-stack](examples/metrics-stack) for a ready-to-run Telegraf/InfluxDB/Grafana stack.

## HTTP Proxy

Key routes on `http://localhost:8675`:

- Telemetry: `/aggregates`, `/soe`, `/vitals`, `/strings`, `/csv`, `/csv/v2`, `/pod`, `/freq`, `/temps/pw`, `/alerts/pw`
- Events & live SSE: `/event` (storm watch & backup status), `/stream`, `/stream/meta`
- Health & control: `/health`, `/stats`, `/version`, `/help`, `/control/*` (requires `PW_CONTROL_SECRET`)
- Web UI at `/`

Common environment variables: `PW_HOST`, `PW_PASSWORD`, `PW_EMAIL`, `TESLA_REFRESH_TOKEN`, `PW_GW_PWD`, `PW_RSA_KEY_PATH`, `PW_PORT`, `PW_AUTH_PATH`, and `PW_CONTROL_SECRET`. See [ARCHITECTURE.md](ARCHITECTURE.md) for the complete `PW_*` table, `/event` inference rules, and `/stream` SSE protocol.

## Go Library Usage

```go
package main

import (
	"context"
	"fmt"

	"github.com/blackbirdworks/gopowerwall/powerwall"
)

func main() {
	ctx := context.Background()

	pw, err := powerwall.New(ctx,
		powerwall.WithHost("192.168.91.1"),
		powerwall.WithPassword("abcde"),
		powerwall.WithCloudMode(false),
	)
	if err != nil {
		panic(err)
	}
	defer pw.Close(ctx)

	if !pw.IsConnected() {
		fmt.Println("could not connect")
		return
	}

	fmt.Println("mode:", pw.Mode())
	if level, err := pw.LevelScaled(ctx); err == nil {
		fmt.Println("battery level:", level)
	}
	if gridStatus, err := pw.GridStatusString(ctx); err == nil {
		fmt.Println("grid status:", gridStatus)
	}
	fmt.Printf("power: %+v\n", pw.Power(ctx))
}
```

## Deep Dive & Reference

See [ARCHITECTURE.md](ARCHITECTURE.md) for failover behavior, `GET /event` storm-watch/backup inference, `/stream` SSE details, the complete `PW_*` variable reference, and upstream parity notes.

## Development

```bash
make build             # build bin/gopowerwall and bin/proxy
make test              # unit tests (short, race, shuffled)
make integration-test  # integration tests against fake gateway
make lint              # golangci-lint + govulncheck
make total-coverage    # merged unit + integration coverage report
```

Contributor guidelines live in [AGENTS.md](AGENTS.md).

## License & Attribution

MIT — see [LICENSE](LICENSE). Independent Go port of [jasonacox/pypowerwall](https://github.com/jasonacox/pypowerwall) (MIT).
