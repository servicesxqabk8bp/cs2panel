package main

import (
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web
var webFS embed.FS

var version = "dev"

// ---------- logging (kept in memory for the UI, and in cs2panel.log) ----------

var (
	logMu    sync.Mutex
	logLines []string
	logFile  *os.File
)

func logf(format string, a ...any) {
	line := time.Now().Format("15:04:05 ") + fmt.Sprintf(format, a...)
	logMu.Lock()
	logLines = append(logLines, line)
	if len(logLines) > 300 {
		logLines = logLines[len(logLines)-300:]
	}
	if logFile != nil {
		fmt.Fprintln(logFile, line)
	}
	logMu.Unlock()
	log.Println(line)
}

// runningFromZip detects Explorer's "run from inside the zip" temp folder.
func runningFromZip() bool {
	d := strings.ToLower(exeDir())
	return strings.Contains(d, `\temp\`) && strings.Contains(d, ".zip")
}

func exeDir() string {
	if d := os.Getenv("CS2PANEL_DIR"); d != "" {
		return d
	}
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	return filepath.Dir(exe)
}

// ---------- quick actions ----------

type Action struct {
	ID, Label, Cmd string
}

var actions = []Action{
	{"restart", "Restart match", "mp_restartgame 1"},
	{"endround", "End round", "endround"},
	{"warmup_end", "End warmup", "mp_warmup_end"},
	{"warmup_start", "Start warmup", "mp_warmup_start"},
	{"pause", "Pause", "mp_pause_match"},
	{"unpause", "Unpause", "mp_unpause_match"},
	{"swap", "Swap teams", "mp_swapteams"},
	{"scramble", "Scramble teams", "mp_scrambleteams"},
	{"freeze_off", "Freeze time off", "mp_freezetime 0"},
	{"freeze_on", "Freeze time 15s", "mp_freezetime 15"},
	{"alltalk_on", "All-talk on", "sv_alltalk 1; sv_talk_enemy_living 1; sv_talk_enemy_dead 1"},
	{"alltalk_off", "All-talk off", "sv_alltalk 0; sv_talk_enemy_living 0; sv_talk_enemy_dead 0"},
}

// ---------- HTTP ----------

type App struct {
	srv      *Server
	settings *Settings
	addr     string
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(400)
	json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func readJSON(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v)
}

// guard blocks requests from other websites (the panel listens on localhost only,
// but a web page could still try to POST to it).
func (a *App) guard(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			if o := r.Header.Get("Origin"); o != "" {
				u, err := url.Parse(o)
				if err != nil || (u.Host != r.Host) {
					http.Error(w, "forbidden", 403)
					return
				}
			}
			if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				http.Error(w, "json required", 415)
				return
			}
		}
		h(w, r)
	}
}

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	sub, _ := fs.Sub(webFS, "web")
	mux.Handle("/", http.FileServer(http.FS(sub)))

	mux.HandleFunc("/api/state", a.guard(func(w http.ResponseWriter, r *http.Request) {
		st := a.srv.Status()
		logMu.Lock()
		logs := append([]string(nil), logLines...)
		logMu.Unlock()
		writeJSON(w, map[string]any{
			"version":     version,
			"cs2_dir":     a.settings.CS2Dir,
			"cs2_found":   isCS2Dir(a.settings.CS2Dir),
			"proc":        a.srv.ProcRunning(),
			"status":      st,
			"job":         a.srv.JobState(),
			"log":         logs,
			"start_map":   a.settings.StartMap,
			"catalog_url": a.settings.CatalogURL,
			"max_players": a.settings.MaxPlayers,
			"in_temp":     runningFromZip(),
		})
	}))
	mux.HandleFunc("/api/catalog", a.guard(func(w http.ResponseWriter, r *http.Request) {
		acts := make([]map[string]string, 0, len(actions))
		for _, ac := range actions {
			acts = append(acts, map[string]string{"id": ac.ID, "label": ac.Label, "cmd": ac.Cmd})
		}
		writeJSON(w, map[string]any{"catalog": a.srv.catalog, "actions": acts})
	}))
	mux.HandleFunc("/api/server/start", a.guard(func(w http.ResponseWriter, r *http.Request) {
		if err := a.srv.Start(); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/api/server/stop", a.guard(func(w http.ResponseWriter, r *http.Request) {
		if err := a.srv.Stop(); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/api/settings", a.guard(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			CS2Dir     *string `json:"cs2_dir"`
			StartMap   *string `json:"start_map"`
			CatalogURL *string `json:"catalog_url"`
		}
		if err := readJSON(r, &in); err != nil {
			writeErr(w, err)
			return
		}
		if in.CS2Dir != nil {
			d := strings.Trim(strings.TrimSpace(*in.CS2Dir), `"`)
			// Accept the cs2.exe path or any folder inside the install.
			for i := 0; i < 5 && d != "" && !isCS2Dir(d); i++ {
				d = filepath.Dir(d)
			}
			if !isCS2Dir(d) {
				writeErr(w, errors.New(`cs2.exe not found there. Pick the "Counter-Strike Global Offensive" folder`))
				return
			}
			a.settings.CS2Dir = d
		}
		if in.StartMap != nil && *in.StartMap != "" {
			a.settings.StartMap = *in.StartMap
		}
		if in.CatalogURL != nil {
			a.settings.CatalogURL = strings.TrimSpace(*in.CatalogURL)
		}
		a.settings.Save()
		writeJSON(w, map[string]any{"ok": true, "cs2_dir": a.settings.CS2Dir})
	}))
	mux.HandleFunc("/api/catalog/reload", a.guard(func(w http.ResponseWriter, r *http.Request) {
		c, err := LoadCatalog(a.settings.CatalogURL)
		if err != nil {
			writeErr(w, err)
			return
		}
		a.srv.catalog = c
		logf("catalog reloaded from %s", c.Origin)
		writeJSON(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/api/play", a.guard(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Group, Index int
			Mode, Preset string
			Workshop     string // play any Workshop map by ID (e.g. new maps found in the collection)
			Official     string // play an installed map the catalog doesn't list
			Name         string
		}
		if err := readJSON(r, &in); err != nil {
			writeErr(w, err)
			return
		}
		c := a.srv.catalog
		if in.Official != "" {
			ok := false
			for _, m := range a.srv.InstalledMaps() {
				ok = ok || m == in.Official
			}
			if !ok {
				writeErr(w, errors.New("that map is not installed"))
				return
			}
			if err := a.srv.Play(MapEntry{Name: nz(in.Name, in.Official), Map: in.Official}, in.Mode, in.Preset); err != nil {
				writeErr(w, err)
				return
			}
			writeJSON(w, map[string]bool{"ok": true})
			return
		}
		if in.Workshop != "" {
			if _, err := strconv.ParseUint(in.Workshop, 10, 64); err != nil {
				writeErr(w, errors.New("bad Workshop ID"))
				return
			}
			if err := a.srv.Play(MapEntry{Name: nz(in.Name, "Workshop "+in.Workshop), Source: "workshop", ID: in.Workshop}, in.Mode, in.Preset); err != nil {
				writeErr(w, err)
				return
			}
			writeJSON(w, map[string]bool{"ok": true})
			return
		}
		if in.Group < 0 || in.Group >= len(c.Groups) || in.Index < 0 || in.Index >= len(c.Groups[in.Group].Maps) {
			writeErr(w, errors.New("unknown map"))
			return
		}
		if err := a.srv.Play(c.Groups[in.Group].Maps[in.Index], in.Mode, in.Preset); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/api/preset", a.guard(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Preset string }
		if err := readJSON(r, &in); err != nil {
			writeErr(w, err)
			return
		}
		p, ok := a.srv.catalog.Preset(in.Preset)
		if !ok {
			writeErr(w, errors.New("unknown preset"))
			return
		}
		lines, err := PresetLines(p)
		if err == nil {
			err = a.srv.rcon.ExecLines(append(BaseLines(), lines...))
		}
		if err != nil {
			writeErr(w, err)
			return
		}
		logf("preset applied: %s", p.Name)
		writeJSON(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/api/action", a.guard(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ ID string }
		if err := readJSON(r, &in); err != nil {
			writeErr(w, err)
			return
		}
		for _, ac := range actions {
			if ac.ID == in.ID {
				out, err := a.srv.rcon.Exec(ac.Cmd)
				if err != nil {
					writeErr(w, err)
					return
				}
				logf("%s (%s)", ac.Label, ac.Cmd)
				writeJSON(w, map[string]string{"output": out})
				return
			}
		}
		writeErr(w, errors.New("unknown action"))
	}))
	mux.HandleFunc("/api/cmd", a.guard(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Cmd string }
		if err := readJSON(r, &in); err != nil || strings.TrimSpace(in.Cmd) == "" {
			writeErr(w, errors.New("empty command"))
			return
		}
		out, err := a.srv.rcon.Exec(in.Cmd)
		if err != nil {
			writeErr(w, err)
			return
		}
		logf("> %s", in.Cmd)
		writeJSON(w, map[string]string{"output": out})
	}))
	mux.HandleFunc("/api/workshop/clear", a.guard(func(w http.ResponseWriter, r *http.Request) {
		dir, err := a.srv.ClearWorkshopCache()
		if err != nil {
			writeErr(w, err)
			return
		}
		logf("cleared Workshop cache %s", dir)
		writeJSON(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/api/console", a.guard(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]string{"log": a.srv.ConsoleLog(200)})
	}))
	mux.HandleFunc("/api/maps/installed", a.guard(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, a.srv.InstalledMaps())
	}))
	mux.HandleFunc("/api/workshop/info", a.guard(workshopInfo))
	mux.HandleFunc("/api/workshop/collection", a.guard(workshopCollection))
	mux.HandleFunc("/api/workshop/status", a.guard(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, a.srv.WorkshopStatus())
	}))
	mux.HandleFunc("/api/workshop/predownload", a.guard(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, errors.New("POST only"))
			return
		}
		if err := a.srv.Predownload(); err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	}))
	return mux
}

func main() {
	noBrowser := flag.Bool("no-browser", false, "don't open the browser")
	flag.Parse()

	if f, err := os.OpenFile(filepath.Join(exeDir(), "cs2panel.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		logFile = f
	}
	if err := ensureDataDir(); err != nil {
		logf("could not create data folder: %v (using built-in defaults)", err)
	}
	settings := LoadSettings()
	if !isCS2Dir(settings.CS2Dir) {
		if d := FindCS2(); d != "" {
			settings.CS2Dir = d
			logf("found CS2 at %s", d)
		} else {
			logf("CS2 not found automatically; set the folder in the Server tab")
		}
	}
	settings.Save()

	catalog, err := LoadCatalog(settings.CatalogURL)
	if err != nil {
		log.Fatalf("catalog: %v", err)
	}
	srv := NewServer(settings, catalog)
	app := &App{srv: srv, settings: settings}

	ln, err := net.Listen("tcp", settings.HTTPAddr)
	if err != nil {
		// Probably already running: just open the existing panel.
		openBrowser("http://" + settings.HTTPAddr)
		log.Fatalf("cannot listen on %s: %v", settings.HTTPAddr, err)
	}
	url := "http://" + ln.Addr().String()
	logf("cs2panel %s ready at %s", version, url)
	if !*noBrowser {
		openBrowser(url)
	}
	log.Fatal(http.Serve(ln, app.routes()))
}
