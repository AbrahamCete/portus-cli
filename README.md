# portus-cli

Zero-dependency Go CLI and read-only stdio MCP server for **Puertos del Estado (Portus / SIMO)** — Spain's official coastal sea state, tides, hourly wave forecasts, and oceanographic buoy observations across 48 ports, 241 coastal towns, and 627 beaches.

No API key, no account, no cookies, no browser automation, and zero external Go dependencies. Release archives ship `CGO_ENABLED=0` static binaries with embedded `time/tzdata`; local `go install` builds work out of the box and report their module version automatically.

## Quick start

```bash
go install github.com/AbrahamCete/portus-cli/cmd/portus@latest

# Search Spanish ports, towns, and beaches (accent-insensitive, NFC/NFD safe)
portus places --type playa --search concha --human

# Current sea state (waves, wind, water/air temp, sea level, alerts)
portus status barcelona --type puerto --human

# 3-day coastal forecast and high/low tide schedule (UTC)
portus forecast 17120 --human

# Next 12 forward hours of wave & wind forecast (pass --all to include past/analysis run hours)
portus hourly 17120 --hours 12 --human

# Catalog of oceanographic buoys measuring waves, and live readings for one station
portus stations --var WAVE --active --human
portus station 1103 --human
```

All commands output structured **JSON** to `stdout` by default; pass `--human` for terminal-safe output sanitized against ANSI escapes, control characters, and Unicode BiDi/line controls.

## Commands

| Command | Purpose | Key flags |
| --- | --- | --- |
| `portus places [query]` | Search ports, towns, and beaches | `--search`, `--type puerto\|localidad\|playa`, `--limit`, `--human` |
| `portus status <place>` | Current sea state (SIMO `extended`) | `--type`, `--human`, `--timeout` |
| `portus forecast <place>` | Multi-day UTC forecast & tides (SIMO `daily_extended`) | `--type`, `--days 1..10`, `--human`, `--timeout` |
| `portus hourly <place>` | Forward hourly UTC wave & wind forecast (Portus `predData`) | `--type`, `--hours 1..168`, `--all`, `--human`, `--timeout` |
| `portus stations` | List buoys, tide gauges, weather stations, radars (historical catalog) | `--var`, `--active`, `--search`, `--limit`, `--human` |
| `portus station <id>` | Latest scaled sensor readings for one station ID | `--var WAVE,WIND,...`, `--human`, `--timeout` |
| `portus mcp` | Start the read-only stdio MCP server | — |
| `portus version` | Print CLI version | `--human` |

`<place>` accepts either an accent-insensitive place name (e.g. `"A Coruña"`, `barcelona`) or a numeric Portus place ID (e.g. `17120`). When a name matches multiple coastal places (such as Barcelona harbor `17120` vs town `27112`), `portus` returns exit code `3` with the exact candidates and total match count rather than guessing.

## Exit codes

| Code | Meaning |
| --- | --- |
| `0` | Success |
| `1` | Upstream, network, rate-limit (`403`/`429`), malformed response (including SIMO `GENERAL_ERROR`, missing/invalid wave grid `modelo`, empty catalogs, unparseable tide/observation timestamps, or unexpected HTTP `404`/`500`), or stdout write error |
| `2` | Invalid arguments, flags, `--timeout <= 0`, or invalid loopback mirror URL |
| `3` | Strictly affirmative absence (place not found in catalog, zero future forecast hours in current run, inactive station with empty `datos`, or zero usable station readings) — or ambiguous place name |

Errors are emitted on `stderr` as structured JSON by default (or sanitized plain text with `--human`).

## MCP server (`portus mcp`)

`portus mcp` runs a strictly read-only JSON-RPC 2.0 MCP server over stdio (`2025-06-18` and `2024-11-05`), enforcing strict lifecycle initialization, exact case-sensitive argument keys, UTF-8 validation, a 10 MiB per-line frame cap (draining oversized frames cleanly without killing the stream), bounded concurrency (4 running / 16 in-flight), non-blocking `ping` and `notifications/cancelled`, and prompt shutdown on `SIGTERM`.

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

- `portus_search_places` — Search the coastal places catalog (`puerto`, `localidad`, `playa`)
- `portus_sea_state` — Current SIMO sea state with per-component timestamps, wind convention, and sea-level reference metadata
- `portus_daily_forecast` — Multi-day UTC forecast and high/low tides
- `portus_hourly_waves` — Forward hourly UTC wave & wind forecast (optional `include_past: true`)
- `portus_list_stations` — List oceanographic stations from the historical catalog (`WAVE`, `WIND`, `SEA_LEVEL`, `WATER_TEMP`, `CURRENTS`, `SALINITY`)
- `portus_station_observation` — Latest scaled sensor readings for one station ID

## Data sources and honest limits

- **Upstream endpoints**: Public keyless JSON endpoints at `https://portus.puertos.es/portussvr/api` and `https://movil.puertos.es/simo` (Puertos del Estado, Ministerio de Transportes y Movilidad Sostenible). These are public portal endpoints rather than a versioned SLA API and may change without notice.
- **Wind bearings & sea-level vertical references**: SIMO wind directions (`wind_dir_convention: "simo_raw_unverified_not_comparable_to_station_from"`) have been observed opposite (180°) to meteorological "direction from" station readings; `portus` labels each source explicitly rather than silently rotating angles. Likewise, SIMO `sea_level_m` and station `SEA_LEVEL` gauge readings use different vertical references and are explicitly marked as not directly comparable.
- **UTC forecast buckets & forward filtering**: Daily forecasts, tides, and hourly model points are emitted in explicit **UTC** (matching Puertos del Estado's UTC day buckets and avoiding DST ambiguity or mainland/Canary calendar shifts). `portus hourly` returns forward forecast hours by default; pass `--all` (or MCP `include_past: true`) to include past run hours and the initial analysis point.
- **Station catalog vs live observations**: `portus stations` reads Puertos del Estado's historical catalog (`estaciones/hist/{var}`); `--active` filters upstream `estado==0 && disponible` (missing or `null` `estado` omits `state_code` and is treated as `active: false`, never fabricated as `0`), and `catalog_max_analysis_at` / `catalog_incident` reflect catalog metadata rather than live polling freshness. `portus station <id>` separates station coordinates (`latitude`/`longitude`) from measured readings, drops faulty (`averia: true`), null, or invalidly scaled rows (`factor <= 0`), and returns exit `3` when Portus affirmatively reports no usable sensor reading (`{"fecha":null,"datos":[]}` or coordinates-only). Note that Portus returns HTTP `500` (not `404`) for nonexistent station IDs, which remains exit `1`.
- **No fabricated values & strict contracts**: Upstream `"None"`, `null`, and empty values are omitted instead of becoming `0.0`. Missing/invalid wave grid `modelo`, empty upstream catalogs (`[]`), unparseable tide or observation timestamps, SIMO `GENERAL_ERROR`, and structurally empty responses fail explicitly with exit `1` rather than emitting plausible fallback data or exit `3`.
- **Safety guards**: Blocks cross-origin, HTTPS→HTTP downgrade, redirect-loop, credentialed, and method-changing POST redirects; classifies `403`/`429` at response headers without retrying; honors `503 Retry-After` within deadline bounds; caps response reads at 16 MiB.
- **Loopback-only test overrides**: `PORTUS_BASE_URL` and `PORTUS_SIMO_BASE_URL` accept only ASCII loopback hosts (`localhost`, `127.0.0.1`, `::1`) without credentials, queries, or fragments, canonicalized to lowercase and dialed directly (`Proxy: nil`) solely for local mock testing.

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
