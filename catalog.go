package main

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

//go:embed defaults
var defaultsFS embed.FS

type Mode struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	GameType   int    `json:"game_type"`
	GameMode   int    `json:"game_mode"`
	MaxPlayers int    `json:"max_players,omitempty"`
	// Preset is the rules preset picked when this mode is chosen
	// ("none" = the game's own rules for the mode).
	Preset string `json:"preset,omitempty"`
}

type Preset struct {
	ID    string   `json:"id"`
	Name  string   `json:"name"`
	File  string   `json:"file,omitempty"`
	Lines []string `json:"lines,omitempty"` // inline alternative to File (handy for an online catalog)
}

type MapEntry struct {
	Name   string `json:"name"`
	Map    string `json:"map,omitempty"`    // map file name (official or collection maps)
	Source string `json:"source,omitempty"` // "" / "official", "collection", "workshop"
	ID     string `json:"id,omitempty"`     // Workshop ID for source=workshop
	Mode   string `json:"mode,omitempty"`
	Preset string `json:"preset,omitempty"`
	Note   string `json:"note,omitempty"`
	Image  string `json:"image,omitempty"` // optional picture URL; overrides the automatic one
}

type Group struct {
	Name string     `json:"name"`
	Maps []MapEntry `json:"maps"`
}

type Catalog struct {
	Collection string `json:"collection"`
	// ImageURL is a pattern for official map pictures; {map} is replaced by the map file name.
	ImageURL string `json:"image_url"`
	// IconURL is a pattern for official map emblems (shown on the card like in game).
	IconURL string   `json:"icon_url"`
	Modes   []Mode   `json:"modes"`
	Presets []Preset `json:"presets"`
	Groups  []Group  `json:"groups"`
	Origin  string   `json:"origin"` // where it was loaded from (shown in the UI)
}

func (c *Catalog) Mode(id string) (Mode, bool) {
	for _, m := range c.Modes {
		if m.ID == id {
			return m, true
		}
	}
	return Mode{}, false
}

func (c *Catalog) Preset(id string) (Preset, bool) {
	for _, p := range c.Presets {
		if p.ID == id {
			return p, true
		}
	}
	return Preset{}, false
}

// dataDir is the editable folder next to the exe. It is created from the
// built-in defaults on first run, so presets can be edited without a rebuild.
func dataDir() string { return filepath.Join(exeDir(), "data") }

// ensureDataDir copies the built-in defaults into data/. A file is updated
// with a newer built-in version only if nobody edited it (tracked by hash in
// data/.defaults.json), so local edits are never overwritten.
func ensureDataDir() error {
	dd := dataDir()
	recPath := filepath.Join(dd, ".defaults.json")
	rec := map[string]string{}
	if b, err := os.ReadFile(recPath); err == nil {
		json.Unmarshal(b, &rec)
	}
	err := fs.WalkDir(defaultsFS, "defaults", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(p, "defaults"), "/")
		target := filepath.Join(dd, filepath.FromSlash(rel))
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		want, err := defaultsFS.ReadFile(p)
		if err != nil {
			return err
		}
		wantHash := hashOf(want)
		if have, err := os.ReadFile(target); err == nil {
			haveHash := hashOf(have)
			if haveHash == wantHash {
				rec[rel] = wantHash
				return nil
			}
			if rec[rel] != haveHash && !oldDefaultHashes[haveHash] {
				return nil // edited by the user: keep it
			}
			logf("updating %s to the new built-in version", rel)
		}
		if err := os.WriteFile(target, want, 0o644); err != nil {
			return err
		}
		rec[rel] = wantHash
		return nil
	})
	b, _ := json.MarshalIndent(rec, "", "  ")
	os.WriteFile(recPath, b, 0o644)
	return err
}

func hashOf(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// readData reads a file from data/, falling back to the built-in copy.
func readData(name string) ([]byte, error) {
	if b, err := os.ReadFile(filepath.Join(dataDir(), filepath.FromSlash(name))); err == nil {
		return b, nil
	}
	return defaultsFS.ReadFile("defaults/" + name)
}

// LoadCatalog tries the online catalog URL first (so settings survive cafe PC
// wipes), then data/catalog.json, then the built-in default.
func LoadCatalog(url string) (*Catalog, error) {
	if url != "" {
		cl := &http.Client{Timeout: 8 * time.Second}
		resp, err := cl.Get(url)
		if err == nil {
			defer resp.Body.Close()
			var c Catalog
			if resp.StatusCode == 200 && json.NewDecoder(resp.Body).Decode(&c) == nil && len(c.Groups) > 0 {
				c.Origin = url
				return &c, nil
			}
		}
		logf("online catalog unavailable (%v), using local copy", err)
	}
	b, err := readData("catalog.json")
	if err != nil {
		return nil, err
	}
	var c Catalog
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("catalog.json: %w", err)
	}
	c.Origin = "data/catalog.json"
	if c.ImageURL == "" {
		c.ImageURL = defaultImageURL // older data/catalog.json without the field
	}
	if c.IconURL == "" {
		c.IconURL = defaultIconURL
	}
	return &c, nil
}

const defaultIconURL = "https://raw.githubusercontent.com/MurkyYT/cs2-map-icons/main/images/{map}.png"
const defaultImageURL = "https://raw.githubusercontent.com/MurkyYT/cs2-map-icons/main/images/thumbs/{map}_png.png"

// PresetLines returns the console lines of a preset.
func PresetLines(p Preset) ([]string, error) {
	if len(p.Lines) > 0 {
		return cleanCfg(strings.Join(p.Lines, "\n")), nil
	}
	if p.File == "" {
		return nil, nil
	}
	b, err := readData("presets/" + p.File)
	if err != nil {
		return nil, err
	}
	return cleanCfg(string(b)), nil
}

func BaseLines() []string {
	b, err := readData("base.cfg")
	if err != nil {
		return nil
	}
	return cleanCfg(string(b))
}

// cleanCfg turns a .cfg file into one command per line: comments stripped,
// tab-aligned columns collapsed to single spaces.
func cleanCfg(s string) []string {
	var out []string
	for _, line := range strings.Split(strings.ReplaceAll(s, "\r", ""), "\n") {
		line = stripComment(line)
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		out = append(out, strings.Join(f, " "))
	}
	return out
}

func stripComment(line string) string {
	inQuote := false
	for i := 0; i < len(line)-1; i++ {
		switch {
		case line[i] == '"':
			inQuote = !inQuote
		case !inQuote && line[i] == '/' && line[i+1] == '/':
			return line[:i]
		}
	}
	return line
}
