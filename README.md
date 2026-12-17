# portus-cli

Zero-dependency Go CLI and read-only stdio MCP server for **Puertos del Estado (Portus / SIMO)** — Spain's official coastal sea state, tides, 72-hour wave forecasts, and oceanographic buoy observations across 48 ports, 241 coastal towns, and 627 beaches.

No API key, no account, no cookies, no browser automation, and zero external Go dependencies (`CGO_ENABLED=0` static binaries with embedded `time/tzdata`).

## Quick start

```bash
go install github.com/AbrahamCete/portus-cli/cmd/portus@latest

# Search Spanish ports, towns, and beaches (accent-insensitive)
portus places --type playa --search concha --human

# Current sea state (waves, wind, water/air temp, sea level, alerts)
portus status barcelona --type puerto --human

# 3-day coastal forecast and high/low tide schedule
portus forecast 17120 --human

# Hourly wave & wind forecast from the nearest Portus numerical grid point
portus hourly 17120 --hours 12 --human

# Active oceanographic buoys measuring waves, and live readings for one station
portus stations --var WAVE --active --human
portus station 1103 --human
```

All commands output structured **JSON** to `stdout` by default; pass `--human` for terminal-safe, ANSI-sanitized summaries.

## Commands

| Command | Purpose | Key flags |
| --- | --- | --- |
| `portus places [query]` | Search ports, towns, and beaches | `--search`, `--type puerto\|localidad\|playa`, `--limit`, `--human` |
| `portus status <place>` | Current sea state (SIMO `extended`) | `--type`, `--human`, `--timeout` |
| `portus forecast <place>` | Multi-day forecast & tides (SIMO `daily_extended`) | `--type`, `--days 1..10`, `--human`, `--timeout` |
| `portus hourly <place>` | Hourly wave & wind model forecast (Portus `predData`) | `--type`, `--hours 1..168`, `--human`, `--timeout` |
| `portus stations` | List buoys, tide gauges, weather stations, radars | `--var`, `--active`, `--search`, `--limit`, `--human` |
| `portus station <id>` | Latest scaled sensor readings for one station ID | `--var WAVE,WIND,...`, `--human`, `--timeout` |
| `portus mcp` | Start the read-only stdio MCP server | — |
| `portus version` | Print CLI version | `--human` |

`<place>` accepts either an accent-insensitive place name (e.g. `"A Coruña"`, `barcelona`) or a numeric Portus place ID (e.g. `17120`). When a name matches multiple coastal places (such as Barcelona harbor `17120` vs town `27112`), `portus` returns exit code `3` with the exact candidates rather than guessing.

## Exit codes

| Code | Meaning |
| --- | --- |
| `0` | Success |
| `1` | Upstream, network, rate-limit (`403`/`429`), or malformed response error |
| `2` | Invalid arguments, flags, or `--timeout <= 0` |
| `3` | Place, station, or dataset not found — or ambiguous place name |

Errors are emitted on `stderr` as structured JSON by default (or sanitized plain text with `--human`).

## MCP server (`portus mcp`)

`portus mcp` runs a strictly read-only JSON-RPC 2.0 MCP server over stdio (`2025-06-18` and `2024-11-05`), with concurrent worker dispatch so `ping` and `notifications/cancelled` stay non-blocking.

Configure it in any MCP client:

```json
{
  "mcpServers": {
    "portus": {
      "command": "portus",
      "args": ["mcp"]
    }
  }
}
```

Exposed read-only tools (`readOnlyHint: true`, `destructiveHint: false`):

- `portus_search_places` — Search the 916-location coastal catalog (`Puerto`, `Localidad`, `Playa`)
- `portus_sea_state` — Current sea state (waves, wind, water/air temperature, level, currents, alerts)
- `portus_daily_forecast` — Multi-day forecast and high/low tides
- `portus_hourly_waves` — Hourly wave height, period, direction, and wind forecast (up to 72h+)
- `portus_list_stations` — List oceanographic stations by variable (`WAVE`, `WIND`, `SEA_LEVEL`, `WATER_TEMP`, `CURRENTS`, `SALINITY`)
- `portus_station_observation` — Latest scaled readings for one station ID

## Data sources and honest limits

- **Upstream endpoints**: Public keyless JSON endpoints at `https://portus.puertos.es/portussvr/api` and `https://movil.puertos.es/simo` (Puertos del Estado, Ministerio de Transportes y Movilidad Sostenible). These are public portal endpoints rather than a formally versioned SLA API and may change without notice.
- **No fabricated zeros**: Upstream `"None"`, `null`, and empty sensor readings are omitted (`null`/absent in JSON, `n/a` in `--human`) instead of being coerced to `0.0`.
- **Tides & sensor quality**: Missing second Mediterranean tides (`date: "0"`, `level: "None"`) are omitted; faulty station parameters (`averia: true`) are dropped; raw station readings are divided by their upstream `factor` (`valor / factor`).
- **Safety guards**: Blocks cross-origin and HTTPS→HTTP downgrade redirects; classifies `403`/`429` at response headers and stops without retrying; retries transient `5xx`/network errors at most once within the request context deadline; caps response reads at 16 MiB.
- **Environment overrides (for testing/mirrors)**: `PORTUS_BASE_URL` and `PORTUS_SIMO_BASE_URL`.

## Development and verification

```bash
gofmt -l .
go vet ./...
go test -race -cover -count=1 ./...

# Opt-in live verification against portus.puertos.es and movil.puertos.es
PORTUS_LIVE=1 go test -v -count=1 ./internal/portus -run TestClientLive
```

## License

MIT — see [LICENSE](LICENSE).
