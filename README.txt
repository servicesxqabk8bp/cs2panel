CS2 LAN panel
=============

1. Extract this zip anywhere (Desktop or Downloads is fine).
2. Double-click cs2panel.exe.
   - If Windows says "Windows protected your PC": click "More info", then "Run anyway".
   - A black window opens (keep it open, closing it closes the panel) and the
     panel opens in your browser at http://127.0.0.1:8080
3. If the panel says CS2 was not found: in Steam, right-click Counter-Strike 2 >
   Manage > Browse local files, copy the folder path and paste it into the panel.
4. Click "Start server". The CS2 server opens in its own window (like the old .bat).
   It takes about a minute until the panel shows "Server online".
5. Pick a map, check Mode and Rules, press Go. Friends join through the
   Community Server Browser > LAN tab, as before.

Files next to the exe (all config lives here, nothing elsewhere on the PC):
  data\catalog.json          maps, modes, preset list
  data\presets\*.cfg         rule presets (competitive.cfg, armsrace.cfg)
  data\base.cfg              applied after every map change (hostname, team rules)
  data\gamemodes_server.txt  player limits, copied into CS2 when the server starts
  settings.json              created on first run: CS2 folder, RCON password, start map
  cs2panel.log               activity log

Edit data\catalog.json or data\presets\*.cfg and press "Reload maps and presets".

What it changes in the CS2 folder:
  game\csgo\gamemodes_server.txt  (raises the player limit to 20; an older file is kept as .bak)
  game\csgo\console.log           (server log, shown in the panel)

Fixes:
  Workshop maps the server hasn't downloaded yet show a DOWNLOAD badge, and the
  first switch to them can take minutes. Press "Download them now" right after
  starting the server (before everyone joins) to fetch them all in one go.
  "Map mismatch" on a Workshop map: stop the server, press "Clear Workshop cache", start again.
  Panel won't open: another copy may already be running, check the taskbar.
