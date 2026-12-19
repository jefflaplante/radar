# radar

A NOAA/NWS weather radar plugin for [Conduit](https://github.com/jefflaplante/conduit),
built on the `aegis-plugin-sdk`. It shows the animated radar loop of a NEXRAD
site (default **KATX** — the Seattle radar, which happens to stand on Camano
Island) and live surface observations from nearby ASOS stations, as tiles on
the home screen.

- **Radar loop tile** — the animated GIF straight from NWS RIDGE2, one frame
  per volume scan (~4–6 min). The tile's image URL is tagged with the loop's
  own `Last-Modified`, so the gateway refetches only when NOAA says the
  picture actually changed.
- **Surface obs tile** — the latest observations of nearby ASOS stations
  (default: Arlington KAWO, Burlington KBVS, Whidbey KNUW), one row per
  station with temperature, wind, humidity, pressure and conditions, plus a
  temperature spark line. A station that stopped reporting shows *why* as a
  row — never a fabricated zero.
- **Stations sheet** — switch the radar site (KATX / KLGX / KOTX presets) or
  the observed station list from the tile.

## Tools

| Tool | Effect | Description |
|---|---|---|
| `radar_status` | read | The site, the stations, when NOAA was last asked. Read this first. |
| `radar_fetch` | write | Refresh the loop time and every station's latest observation. Safe and cheap. |
| `radar_set_station` | write | Change the radar site (`station: KATX`) or the ASOS list (`asos: "KAWO,KBVS"`). One or both; local state only, fetches right away. |
| `radar_tick` | timer | Timer round: refreshes state when the loop is stale. The gateway calls this, not you. |

Everything here is ungated — reads, fetches and station changes are all safe.
All NOAA `unitCodes` are converted (`degF`, `wph` → mph, `inHg`, `mi`).

## Prerequisites

- **Go 1.22+**
- A Conduit gateway with the plugin loader enabled
- Outbound HTTPS to `openpath.nws.noaa.gov` (radar imagery) and
  `api.weather.gov` (observations) — no API key, both are free public
  services

## Build and install

```bash
git clone https://github.com/jefflaplante/radar.git
cd radar
make install        # builds with baked version info, installs to ~/.local/bin
```

Targets: `make help` lists them — `build`, `install` (`BINDIR=...` to
override, default `~/.local/bin`), `uninstall`, `test`, `vet`, `fmt`,
`tidy`, `clean`. Plain `go build -o ~/.local/bin/radar ./cmd/radar`
also works; `radar version` then shows `0.1.0` instead of a git tag.

State (one JSON file) lives in `~/.local/share/radar/` by default; override
with `--dir` or `$RADAR_DIR`. Nothing else is written.

### CLI

```bash
radar --dir /tmp/radar-test conduit manifest   # the plugin protocol, by hand
```

The `conduit` subcommand serves the plugin protocol over stdin/stdout
(`manifest`, `call <tool>`, `view <name>`). You don't run it by hand —
that's the gateway's job.

## Conduit setup

Add one entry to `plugins.entries` in the gateway's `config.json`:

```json
{
  "name": "radar",
  "path": "~/.local/bin/radar",
  "args": ["conduit"],
  "timeout_seconds": 30,
  "page": "Weather",
  "tiles": ["loop", "now"],
  "tick": { "tool": "tick", "every_seconds": 300 }
}
```

What each field does:

- `page` — creates (or joins) a home page named **Weather**.
- `tiles` — the views placed on that page: the loop in column 1, surface obs
  in column 2. (The stations sheet is attached automatically; it's not a tile.)
- `tick` — runs `radar_tick` every 300 s, matched to the NEXRAD volume-scan
  cadence; each round asks NOAA for one loop-info request plus one request
  per station.

Then restart the gateway. On the first draw the plugin fetches NOAA once so
the tiles aren't empty until the timer's first round.

## Changing sites

`radar_set_station` takes any NEXRAD ID; presets offered in the sheet:

| ID | Site |
|---|---|
| `KATX` | Seattle / Camano Island (default) |
| `KLGX` | Langley Hill (coastal — useful when KATX's high beam under-reads marine moisture) |
| `KOTX` | Spokane |

ASOS station IDs are the four-letter ICAO codes (`KAWO`, `KBVS`, `KNUW`, …).

## Data sources

- Radar imagery: NWS RIDGE2 (`openpath.nws.noaa.gov`), `<site>_loop.gif`
- Observations: `api.weather.gov` stations endpoint (latest observation per
  station, name resolved from the station metadata and cached across fetches)
