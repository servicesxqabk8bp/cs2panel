package main

import (
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeCS2 is a tiny Source RCON server that behaves like CS2 for our commands.
type fakeCS2 struct {
	ln   net.Listener
	mu   sync.Mutex
	cmds []string
	mapN string
}

func startFake(t *testing.T, pw string) *fakeCS2 {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeCS2{ln: ln, mapN: "de_dust2"}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c, pw)
		}
	}()
	return f
}

func (f *fakeCS2) serve(c net.Conn, pw string) {
	defer c.Close()
	for {
		id, typ, body, err := readPacket(c)
		if err != nil {
			return
		}
		if typ == rconAuth {
			writePacket(c, id, rconResponseValue, "")
			if body == pw {
				writePacket(c, id, rconAuthResponse, "")
			} else {
				writePacket(c, -1, rconAuthResponse, "")
			}
			continue
		}
		f.mu.Lock()
		f.cmds = append(f.cmds, body)
		var out string
		for _, part := range strings.Split(body, ";") {
			fs := strings.Fields(part)
			if len(fs) == 0 {
				continue
			}
			switch fs[0] {
			case "status":
				out += fmt.Sprintf("hostname : test\nplayers  : 3 humans, 1 bots (20 max) (not hibernating)\nloaded spawngroup(s):\n  SV:  [1: %s | main lump | mapload]\n", f.mapN)
			case "changelevel", "ds_workshop_changelevel":
				f.mapN = fs[1]
			case "host_workshop_collection":
				f.mapN = "cs_mansion2"
			case "host_workshop_map":
				f.mapN = "workshop_" + fs[1]
			}
		}
		f.mu.Unlock()
		// Split long replies over two packets like a real server can.
		if len(out) > 20 {
			writePacket(c, id, rconResponseValue, out[:20])
			writePacket(c, id, rconResponseValue, out[20:])
		} else {
			writePacket(c, id, rconResponseValue, out)
		}
	}
}

func (f *fakeCS2) all() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.cmds, "\n")
}

func setup(t *testing.T) (*Server, *fakeCS2) {
	os.Setenv("CS2PANEL_DIR", t.TempDir())
	if err := ensureDataDir(); err != nil {
		t.Fatal(err)
	}
	f := startFake(t, "secret")
	port := f.ln.Addr().(*net.TCPAddr).Port
	s := LoadSettings()
	s.Port, s.RCONPassword = port, "secret"
	c, err := LoadCatalog("")
	if err != nil {
		t.Fatal(err)
	}
	return NewServer(s, c), f
}

func waitJob(t *testing.T, s *Server) Job {
	for i := 0; i < 600; i++ {
		j := s.JobState()
		if !j.Running {
			return j
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("job did not finish")
	return Job{}
}

func TestStatusParse(t *testing.T) {
	s, _ := setup(t)
	st := s.Status()
	if !st.Online || st.Map != "de_dust2" || st.Humans != 3 || st.Bots != 1 || st.Max != 20 || st.Hostname != "test" {
		t.Fatalf("bad status %+v", st)
	}
}

func TestWrongPassword(t *testing.T) {
	s, _ := setup(t)
	s.rcon.SetPassword("nope")
	if _, err := s.rcon.Exec("status"); err == nil || !strings.Contains(err.Error(), "wrong password") {
		t.Fatalf("expected wrong password, got %v", err)
	}
}

func TestPlayOfficialWithPreset(t *testing.T) {
	s, f := setup(t)
	var m MapEntry
	for _, x := range s.catalog.Groups[0].Maps {
		if x.Map == "de_inferno" {
			m = x
		}
	}
	if err := s.Play(m, "competitive", "competitive"); err != nil {
		t.Fatal(err)
	}
	j := waitJob(t, s)
	if j.Error != "" {
		t.Fatalf("job error: %s %v", j.Error, j.Steps)
	}
	all := f.all()
	for _, want := range []string{"game_type 0; game_mode 1", "changelevel de_inferno", "mp_maxrounds 24", "mp_limitteams 0", "hostname"} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in commands:\n%s", want, all)
		}
	}
	if strings.Contains(all, "//") {
		t.Errorf("comments leaked into commands")
	}
	t.Logf("steps: %v", j.Steps)
}

func TestPlayCollectionAndWorkshop(t *testing.T) {
	s, f := setup(t)
	var classic, xmas MapEntry
	for _, g := range s.catalog.Groups {
		if g.Name == "CS 1.6 classic" {
			classic = g.Maps[2]
		}
		for _, m := range g.Maps {
			if m.ID == "3812137116" {
				xmas = m
			}
		}
	}
	s.Play(xmas, "casual", "none")
	if j := waitJob(t, s); j.Error != "" {
		t.Fatal(j.Error)
	}
	if !strings.Contains(f.all(), "host_workshop_map 3812137116") || !strings.Contains(f.all(), "game_type 0; game_mode 0") {
		t.Fatalf("workshop flow wrong:\n%s", f.all())
	}
	// After a single Workshop map, a collection map must re-host the collection first.
	s.Play(classic, "competitive", "competitive")
	if j := waitJob(t, s); j.Error != "" {
		t.Fatal(j.Error)
	}
	all := f.all()
	iLeave, iHost := strings.Index(all, "changelevel de_dust2"), strings.Index(all, "host_workshop_collection 3627349160")
	if iLeave < 0 || iHost < iLeave {
		t.Fatalf("should leave the Workshop map before hosting the collection:\n%s", all)
	}
	if !strings.Contains(all, "ds_workshop_changelevel cs_assault") {
		t.Fatalf("collection flow wrong:\n%s", all)
	}
}

func TestPresetBatching(t *testing.T) {
	lines, err := PresetLines(Preset{File: "armsrace.cfg"})
	if err != nil || len(lines) < 50 {
		t.Fatalf("armsrace preset: %v %d", err, len(lines))
	}
	s, f := setup(t)
	if err := s.rcon.ExecLines(lines); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.cmds {
		if len(c) > rconMaxBody {
			t.Fatalf("batch too long: %d", len(c))
		}
	}
	if !strings.Contains(f.all(), `mp_ct_default_primary ""`) {
		t.Fatalf("quoted empty value lost")
	}
}

func TestDefaultsRefresh(t *testing.T) {
	os.Setenv("CS2PANEL_DIR", t.TempDir())
	if err := ensureDataDir(); err != nil {
		t.Fatal(err)
	}
	cat := dataDir() + "/catalog.json"
	preset := dataDir() + "/presets/armsrace.cfg"
	// Simulate an old unedited default and a user-edited preset.
	os.WriteFile(cat, []byte("{}"), 0o644)
	os.WriteFile(dataDir()+"/.defaults.json", []byte(`{"catalog.json":"`+hashOf([]byte("{}"))+`"}`), 0o644)
	os.WriteFile(preset, []byte("mp_maxrounds 99"), 0o644)
	if err := ensureDataDir(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(cat); string(b) == "{}" {
		t.Error("unedited catalog was not updated")
	}
	if b, _ := os.ReadFile(preset); string(b) != "mp_maxrounds 99" {
		t.Error("user-edited preset was overwritten")
	}
}

func TestLaunchArgs(t *testing.T) {
	s, _ := setup(t)
	a := strings.Join(s.LaunchArgs(), " ")
	if !strings.Contains(a, "-ip 0.0.0.0") || strings.Contains(a, "host_workshop_collection") || !strings.Contains(a, "+map de_dust2") {
		t.Fatalf("bad args: %s", a)
	}
	s.settings.ExtraArgs = "-ip 192.168.0.5"
	a = strings.Join(s.LaunchArgs(), " ")
	if strings.Contains(a, "0.0.0.0") || !strings.Contains(a, "-ip 192.168.0.5") || !strings.HasPrefix(a, "-dedicated -console") {
		t.Fatalf("bad override: %s", a)
	}
}

func TestInstalledMaps(t *testing.T) {
	s, _ := setup(t)
	dir := t.TempDir()
	os.MkdirAll(dir+"/game/csgo/maps", 0o755)
	for _, n := range []string{"de_cbble.vpk", "cs_office.vpk", "ar_baggage.vpk", "lobby_mapveto.vpk", "graphics_settings.vpk", "de_dust2_vanity.vpk", "readme.txt"} {
		os.WriteFile(dir+"/game/csgo/maps/"+n, nil, 0o644)
	}
	s.settings.CS2Dir = dir
	got := strings.Join(s.InstalledMaps(), ",")
	if got != "ar_baggage,cs_office,de_cbble" {
		t.Fatalf("installed maps: %s", got)
	}
}

func TestDeathmatchPreset(t *testing.T) {
	s, _ := setup(t)
	m, ok := s.catalog.Mode("deathmatch")
	if !ok || m.Preset != "deathmatch" {
		t.Fatalf("deathmatch mode preset: %+v", m)
	}
	p, ok := s.catalog.Preset("deathmatch")
	if !ok {
		t.Fatal("no deathmatch preset")
	}
	lines, err := PresetLines(p)
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(lines, "\n")
	for _, want := range []string{"mp_respawn_on_death_t 1", "mp_respawn_on_death_ct 1", "mp_maxrounds 0"} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q", want)
		}
	}
	if lines[len(lines)-1] != "mp_restartgame 1" {
		t.Errorf("restart should come last, got %q", lines[len(lines)-1])
	}
}
