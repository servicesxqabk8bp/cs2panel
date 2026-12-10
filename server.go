package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Settings struct {
	CS2Dir       string `json:"cs2_dir"`
	Port         int    `json:"port"`
	RCONPassword string `json:"rcon_password"`
	StartMap     string `json:"start_map"`
	MaxPlayers   int    `json:"max_players"`
	ExtraArgs    string `json:"extra_args"`
	CatalogURL   string `json:"catalog_url"`
	HTTPAddr     string `json:"http_addr"`
}

func settingsPath() string { return filepath.Join(exeDir(), "settings.json") }

func LoadSettings() *Settings {
	s := &Settings{Port: 27015, StartMap: "de_dust2", MaxPlayers: 20, HTTPAddr: "127.0.0.1:8080"}
	if b, err := os.ReadFile(settingsPath()); err == nil {
		b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")) // Notepad/PowerShell BOM
		if err := json.Unmarshal(b, s); err != nil {
			logf("settings.json is not valid (%v); kept a copy as settings.json.bad", err)
			os.WriteFile(settingsPath()+".bad", b, 0o644)
		}
	}
	if s.RCONPassword == "" {
		buf := make([]byte, 8)
		rand.Read(buf)
		s.RCONPassword = hex.EncodeToString(buf)
	}
	if s.Port == 0 {
		s.Port = 27015
	}
	if s.MaxPlayers == 0 {
		s.MaxPlayers = 20
	}
	if s.HTTPAddr == "" {
		s.HTTPAddr = "127.0.0.1:8080"
	}
	return s
}

func (s *Settings) Save() error {
	b, _ := json.MarshalIndent(s, "", "  ")
	return os.WriteFile(settingsPath(), b, 0o644)
}

// ---------- CS2 install detection ----------

func cs2Exe(dir string) string {
	return filepath.Join(dir, "game", "bin", "win64", "cs2.exe")
}

func isCS2Dir(dir string) bool {
	if dir == "" {
		return false
	}
	_, err := os.Stat(cs2Exe(dir))
	return err == nil
}

var vdfPath = regexp.MustCompile(`"path"\s+"([^"]+)"`)

// FindCS2 looks in the usual Steam locations and every Steam library listed
// in libraryfolders.vdf.
func FindCS2() string {
	var steamRoots []string
	if out, err := exec.Command("reg", "query", `HKCU\Software\Valve\Steam`, "/v", "SteamPath").Output(); err == nil {
		if m := regexp.MustCompile(`SteamPath\s+REG_SZ\s+(.+)`).FindSubmatch(out); m != nil {
			steamRoots = append(steamRoots, filepath.FromSlash(strings.TrimSpace(string(m[1]))))
		}
	}
	for _, d := range "CDEFGH" {
		for _, p := range []string{`Program Files (x86)\Steam`, `Program Files\Steam`, `Steam`, `SteamLibrary`, `Games\Steam`, `Games\SteamLibrary`} {
			steamRoots = append(steamRoots, fmt.Sprintf(`%c:\%s`, d, p))
		}
	}
	seen := map[string]bool{}
	var libs []string
	for _, root := range steamRoots {
		if seen[strings.ToLower(root)] {
			continue
		}
		seen[strings.ToLower(root)] = true
		libs = append(libs, root)
		if b, err := os.ReadFile(filepath.Join(root, "steamapps", "libraryfolders.vdf")); err == nil {
			for _, m := range vdfPath.FindAllSubmatch(b, -1) {
				libs = append(libs, strings.ReplaceAll(string(m[1]), `\\`, `\`))
			}
		}
	}
	for _, lib := range libs {
		dir := filepath.Join(lib, "steamapps", "common", "Counter-Strike Global Offensive")
		if isCS2Dir(dir) {
			return dir
		}
	}
	return ""
}

// ---------- server process ----------

type Status struct {
	Online   bool   `json:"online"`
	Map      string `json:"map"`
	Humans   int    `json:"humans"`
	Bots     int    `json:"bots"`
	Max      int    `json:"max"`
	Hostname string `json:"hostname"`
	Raw      string `json:"raw"`
	Error    string `json:"error,omitempty"`
}

var (
	reSpawn   = regexp.MustCompile(`\[1:\s*([^\s|\]]+)`)
	reMapLine = regexp.MustCompile(`(?m)^\s*map\s*:\s*(\S+)`)
	rePlayers = regexp.MustCompile(`players\s*:\s*(\d+)\s+humans?,\s*(\d+)\s+bots?\s*\((\d+)\s+max`)
	reHost    = regexp.MustCompile(`(?m)^\s*hostname\s*:\s*(.+)$`)
)

func ParseStatus(raw string) Status {
	st := Status{Online: true, Raw: raw}
	if m := reSpawn.FindStringSubmatch(raw); m != nil {
		st.Map = m[1]
	} else if m := reMapLine.FindStringSubmatch(raw); m != nil {
		st.Map = m[1]
	}
	if m := rePlayers.FindStringSubmatch(raw); m != nil {
		st.Humans, _ = strconv.Atoi(m[1])
		st.Bots, _ = strconv.Atoi(m[2])
		st.Max, _ = strconv.Atoi(m[3])
	}
	if m := reHost.FindStringSubmatch(raw); m != nil {
		st.Hostname = strings.TrimSpace(m[1])
	}
	return st
}

type Job struct {
	Running bool     `json:"running"`
	Title   string   `json:"title"`
	Steps   []string `json:"steps"`
	// Progress is a live line (download size) that is replaced, not appended.
	Progress string `json:"progress,omitempty"`
	Error    string `json:"error,omitempty"`
}

type Server struct {
	mu       sync.Mutex
	settings *Settings
	catalog  *Catalog
	rcon     *RCON
	launched time.Time // when we last started cs2.exe

	collectionHosted bool
	onWorkshopMap    bool // a single map loaded with host_workshop_map
	job              Job
	lastStatus       Status
}

func NewServer(s *Settings, c *Catalog) *Server {
	return &Server{
		settings: s,
		catalog:  c,
		rcon:     NewRCON(fmt.Sprintf("127.0.0.1:%d", s.Port), s.RCONPassword),
	}
}

// ProcRunning reports "starting": we launched the server recently and it may
// not answer RCON yet. Once it is up, the RCON status is the source of truth.
func (s *Server) ProcRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.launched.IsZero() && time.Since(s.launched) < 4*time.Minute
}

func (s *Server) LaunchArgs() []string {
	st := s.settings
	args := []string{
		"-dedicated", "-console", "-usercon", "-dev", "-norestart", "-insecure", "-condebug",
		"-ip", "0.0.0.0",
		"-port", strconv.Itoa(st.Port),
		"-maxplayers", strconv.Itoa(st.MaxPlayers),
		"+sv_lan", "1",
		"+rcon_password", st.RCONPassword,
		"+game_type", "0", "+game_mode", "1",
		"+map", st.StartMap,
	}
	// The Workshop collection is hosted on first use of a collection map:
	// hosting it at launch would override the start map.
	if st.ExtraArgs != "" {
		extra := strings.Fields(st.ExtraArgs)
		for _, e := range extra {
			if e == "-ip" { // user picked their own address: drop ours
				for i, a := range args {
					if a == "-ip" {
						args = append(args[:i:i], args[i+2:]...)
						break
					}
				}
				break
			}
		}
		args = append(args, extra...)
	}
	return args
}

// installGamemodes writes gamemodes_server.txt (raises maxplayers to 20).
// An existing different file is kept as .bak once.
func (s *Server) installGamemodes() error {
	want, err := readData("gamemodes_server.txt")
	if err != nil {
		return err
	}
	target := filepath.Join(s.settings.CS2Dir, "game", "csgo", "gamemodes_server.txt")
	if have, err := os.ReadFile(target); err == nil {
		if bytes.Equal(have, want) {
			return nil
		}
		if _, err := os.Stat(target + ".bak"); os.IsNotExist(err) {
			os.WriteFile(target+".bak", have, 0o644)
		}
	}
	return os.WriteFile(target, want, 0o644)
}

func (s *Server) Start() error {
	if s.ProcRunning() {
		return errors.New("server is already starting")
	}
	if st := s.LastStatus(); st.Online {
		return errors.New("a server is already running; stop it first")
	}
	if !isCS2Dir(s.settings.CS2Dir) {
		return errors.New("CS2 folder not set or cs2.exe not found")
	}
	if err := s.installGamemodes(); err != nil {
		logf("could not write gamemodes_server.txt: %v (player limit may stay at 10)", err)
	}
	exe := cs2Exe(s.settings.CS2Dir)
	if err := launchServer(exe, filepath.Dir(exe), s.LaunchArgs()); err != nil {
		return err
	}
	s.mu.Lock()
	s.launched = time.Now()
	s.collectionHosted = false
	s.mu.Unlock()
	s.rcon.SetPassword(s.settings.RCONPassword)
	logf("started %s %s", exe, strings.ReplaceAll(strings.Join(s.LaunchArgs(), " "), s.settings.RCONPassword, "********"))
	go s.afterStart()
	return nil
}

// afterStart waits for RCON to come up and applies base.cfg (hostname, team rules).
func (s *Server) afterStart() {
	for i := 0; i < 90; i++ {
		time.Sleep(2 * time.Second)
		if _, err := s.rcon.Exec("echo ping"); err == nil {
			s.rcon.ExecLines(BaseLines())
			logf("server is up, base.cfg applied")
			return
		}
	}
	logf("server did not answer RCON within 3 minutes")
}

func (s *Server) Stop() error {
	s.mu.Lock()
	s.launched = time.Time{}
	s.mu.Unlock()
	_, err := s.rcon.Exec("quit")
	s.rcon.Close()
	if err != nil {
		return fmt.Errorf("server did not take the quit command (%v); close its window by hand", err)
	}
	return nil
}

func (s *Server) Status() Status {
	out, err := s.rcon.Exec("status")
	if err != nil {
		st := Status{Online: false, Error: err.Error()}
		s.mu.Lock()
		s.lastStatus = st
		s.mu.Unlock()
		return st
	}
	st := ParseStatus(out)
	if st.Max == 0 {
		st.Max = s.settings.MaxPlayers // CS2 often reports "(0 max)"
	}
	s.mu.Lock()
	s.lastStatus = st
	s.mu.Unlock()
	return st
}

func (s *Server) LastStatus() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastStatus
}

func (s *Server) JobState() Job {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.job
	j.Steps = append([]string(nil), s.job.Steps...)
	return j
}

func (s *Server) step(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	logf("%s", msg)
	s.mu.Lock()
	s.job.Steps = append(s.job.Steps, msg)
	s.mu.Unlock()
}

// Play switches mode + map, waits for the map to load, then applies base.cfg and the preset.
func (s *Server) Play(m MapEntry, modeID, presetID string) error {
	mode, ok := s.catalog.Mode(modeID)
	if !ok {
		return fmt.Errorf("unknown mode %q", modeID)
	}
	var preset Preset
	if presetID != "" && presetID != "none" {
		if preset, ok = s.catalog.Preset(presetID); !ok {
			return fmt.Errorf("unknown preset %q", presetID)
		}
	}
	s.mu.Lock()
	if s.job.Running {
		s.mu.Unlock()
		return errors.New("a map change is already in progress")
	}
	s.job = Job{Running: true, Title: fmt.Sprintf("%s · %s · %s", m.Name, mode.Name, nz(preset.Name, "mode defaults"))}
	s.mu.Unlock()
	go func() {
		err := s.play(m, mode, preset)
		s.mu.Lock()
		s.job.Running = false
		s.job.Progress = ""
		if err != nil {
			s.job.Error = err.Error()
		}
		s.mu.Unlock()
		if err != nil {
			logf("map change failed: %v", err)
		}
	}()
	return nil
}

func (s *Server) play(m MapEntry, mode Mode, preset Preset) error {
	prev := s.Status()
	if !prev.Online {
		return errors.New("server is not answering RCON. Is it running?")
	}
	if _, err := s.rcon.Exec(fmt.Sprintf("game_type %d; game_mode %d", mode.GameType, mode.GameMode)); err != nil {
		return err
	}
	s.step("Mode set: %s (game_type %d, game_mode %d)", mode.Name, mode.GameType, mode.GameMode)

	var cmd, expect string
	switch m.Source {
	case "workshop":
		cmd = "host_workshop_map " + m.ID
		s.mu.Lock()
		s.collectionHosted = false
		s.onWorkshopMap = true
		s.mu.Unlock()
	case "collection":
		s.mu.Lock()
		hosted := s.collectionHosted
		s.mu.Unlock()
		if !hosted {
			s.mu.Lock()
			onWS := s.onWorkshopMap
			s.mu.Unlock()
			if onWS {
				// Hosting the collection on top of a single Workshop map
				// crashes CS2, so go through an official map first.
				s.step("Leaving the Workshop map via %s first", s.settings.StartMap)
				s.rcon.Exec("changelevel " + s.settings.StartMap)
				s.waitForMap(s.settings.StartMap, prev.Map, 90*time.Second, nil)
				time.Sleep(3 * time.Second)
				prev.Map = s.settings.StartMap
			}
			s.step("Hosting Workshop collection %s (first time downloads its maps)", s.catalog.Collection)
			s.rcon.Exec("host_workshop_collection " + s.catalog.Collection)
			s.waitForMap("", prev.Map, 20*time.Minute, s.downloadWatch("the collection"))
			s.setProgress("")
			// Let the collection finish loading before switching again:
			// switching right away crashed the server once on first use.
			time.Sleep(8 * time.Second)
			s.mu.Lock()
			s.collectionHosted = true
			s.onWorkshopMap = false
			s.mu.Unlock()
		}
		cmd, expect = "ds_workshop_changelevel "+m.Map, m.Map
	default:
		cmd, expect = "changelevel "+m.Map, m.Map
		s.mu.Lock()
		s.onWorkshopMap = false
		s.mu.Unlock()
	}
	if _, err := s.rcon.Exec(cmd); err != nil {
		return err
	}
	s.step("Sent: %s", cmd)
	timeout := 90 * time.Second
	var tick func()
	if m.Source == "workshop" {
		if s.WorkshopCached(m.ID) {
			timeout = 3 * time.Minute
		} else {
			// The server downloads the map first; the current map keeps running.
			s.step("%s is not downloaded yet: the server downloads it first, the current map keeps running", m.Name)
			timeout = 20 * time.Minute
			tick = s.downloadWatch(m.Name)
		}
	}
	loaded, ok := s.waitForMap(expect, prev.Map, timeout, tick)
	s.setProgress("")
	if ok {
		s.step("Map loaded: %s", loaded)
	} else {
		s.step("Map did not report as loaded in time; applying rules anyway")
	}
	time.Sleep(2 * time.Second)
	lines := BaseLines()
	if preset.ID != "" {
		pl, err := PresetLines(preset)
		if err != nil {
			return fmt.Errorf("preset %s: %w", preset.Name, err)
		}
		lines = append(lines, pl...)
	}
	if len(lines) > 0 {
		if err := s.rcon.ExecLines(lines); err != nil {
			return fmt.Errorf("applying rules: %w", err)
		}
	}
	s.step("Rules applied: %s (%d settings)", nz(preset.Name, "base only"), len(lines))
	return nil
}

// waitForMap polls status until the expected map (or, if unknown, any
// different map) is loaded.
func (s *Server) waitForMap(expect, prev string, timeout time.Duration, tick func()) (string, bool) {
	deadline := time.Now().Add(timeout)
	time.Sleep(3 * time.Second)
	for time.Now().Before(deadline) {
		if tick != nil {
			tick()
		}
		st := s.Status()
		if st.Online && st.Map != "" {
			if expect != "" && strings.EqualFold(st.Map, expect) {
				return st.Map, true
			}
			if expect == "" && !strings.EqualFold(st.Map, prev) {
				return st.Map, true
			}
		}
		time.Sleep(2 * time.Second)
	}
	return "", false
}

// ClearWorkshopCache deletes downloaded Workshop maps (fixes "map mismatch").
func (s *Server) ClearWorkshopCache() (string, error) {
	if _, err := s.rcon.Exec("echo ping"); err == nil {
		return "", errors.New("stop the server first")
	}
	dir := filepath.Join(s.settings.CS2Dir, "game", "bin", "win64", "steamapps", "workshop")
	if _, err := os.Stat(dir); err != nil {
		return dir, fmt.Errorf("nothing to clear (%s not found)", dir)
	}
	return dir, os.RemoveAll(dir)
}

func (s *Server) ConsoleLog(maxLines int) string {
	p := filepath.Join(s.settings.CS2Dir, "game", "csgo", "console.log")
	f, err := os.Open(p)
	if err != nil {
		return ""
	}
	defer f.Close()
	fi, _ := f.Stat()
	const tail = 64 * 1024
	off := int64(0)
	if fi.Size() > tail {
		off = fi.Size() - tail
	}
	buf := make([]byte, fi.Size()-off)
	f.ReadAt(buf, off)
	lines := strings.Split(strings.ReplaceAll(string(buf), "\r", ""), "\n")
	if len(lines) > maxLines {
		lines = lines[len(lines)-maxLines:]
	}
	return strings.Join(lines, "\n")
}

func nz(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func isWindows() bool { return runtime.GOOS == "windows" }

// InstalledMaps lists the playable maps shipped with this CS2 install
// (game/csgo/maps/*.vpk), so new official maps show up without a catalog edit.
func (s *Server) InstalledMaps() []string {
	dir := filepath.Join(s.settings.CS2Dir, "game", "csgo", "maps")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []string{}
	}
	seen := map[string]bool{}
	out := []string{}
	for _, e := range entries {
		n := strings.ToLower(e.Name())
		if e.IsDir() || !strings.HasSuffix(n, ".vpk") {
			continue
		}
		n = strings.TrimSuffix(n, ".vpk")
		if !(strings.HasPrefix(n, "de_") || strings.HasPrefix(n, "cs_") || strings.HasPrefix(n, "ar_")) {
			continue
		}
		if strings.HasSuffix(n, "_dir") || strings.Contains(n, "_vanity") || reVpkPart.MatchString(n) {
			continue
		}
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

var reVpkPart = regexp.MustCompile(`_\d{3}$`)
