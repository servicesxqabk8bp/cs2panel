# cs2panel

Portable control panel for a CS2 LAN server. One Windows exe, no install, no admin rights.
It starts `cs2.exe -dedicated` from the CS2 install already on the PC and controls it over RCON
from a browser page on `http://127.0.0.1:8080` (host PC only).

## Using it

Download `cs2panel-windows.zip` (always the latest at `releases/latest/download/cs2panel-windows.zip`) from [Releases](../../releases), extract, run `cs2panel.exe`.
See [README.txt](README.txt) for the step-by-step guide that ships in the zip.

## What's inside

| File | What it does |
|---|---|
| `main.go` | HTTP API, quick actions, startup |
| `server.go` | Finds CS2, launches the server, map change flow, status parsing |
| `rcon.go` | Source RCON client (batches long cfgs) |
| `catalog.go` | Maps / modes / presets catalog: online URL → `data/` → built-in defaults |
| `workshop.go` | Workshop titles and thumbnails from Steam's public API |
| `wscache.go` | Which Workshop maps the server has downloaded, download progress, pre-download job |
| `web/index.html` | The panel UI (embedded into the exe) |
| `defaults/` | Built-in catalog, presets (`competitive.cfg`, `armsrace.cfg`), `base.cfg`, `gamemodes_server.txt` |

On first run the defaults are copied to `data/` next to the exe so they can be edited without a rebuild.

## Map change flow

1. `game_type X; game_mode Y`
2. `changelevel <map>` (official), `ds_workshop_changelevel <map>` (hosted collection, re-hosted if needed),
   or `host_workshop_map <id>` (single Workshop map)
3. Poll `status` until the map is loaded
4. Send `base.cfg` + the chosen preset over RCON

## Build

```
go test ./...
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(cat VERSION)" -o dist/cs2panel.exe .
```

No dependencies beyond the Go standard library.

## Releasing

Bump `VERSION` and push to `main`. The workflow regenerates `oldhashes.go` (hashes of every earlier `defaults/` file, so unedited data files on users' PCs get updated). The workflow tests, builds the exe and publishes release `v<VERSION>`.
