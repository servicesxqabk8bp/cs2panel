package main

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The dedicated server keeps its own Workshop cache inside the CS2 folder:
//
//	game/bin/win64/steamapps/workshop/content/730/<id>/*.vpk   (finished)
//	game/bin/win64/steamapps/workshop/downloads/730/<id>/       (in progress)
func (s *Server) workshopRoot() string {
	return filepath.Join(s.settings.CS2Dir, "game", "bin", "win64", "steamapps", "workshop")
}

// WorkshopCached reports whether the server already has the map's .vpk.
func (s *Server) WorkshopCached(id string) bool {
	if _, err := strconv.ParseUint(id, 10, 64); err != nil {
		return false
	}
	found := false
	filepath.WalkDir(filepath.Join(s.workshopRoot(), "content", "730", id), func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(strings.ToLower(d.Name()), ".vpk") {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

func dirSize(dir string) int64 {
	var n int64
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// workshopBytes is how much of the Workshop cache is on disk right now
// (finished + in-progress downloads), used to show download progress.
func (s *Server) workshopBytes() int64 {
	root := s.workshopRoot()
	return dirSize(filepath.Join(root, "content", "730")) + dirSize(filepath.Join(root, "downloads"))
}

func mb(n int64) string { return fmt.Sprintf("%.0f MB", float64(n)/1e6) }

// WorkshopIDs lists every Workshop map the panel knows: single maps from the
// catalog plus the maps inside the collection.
func (s *Server) WorkshopIDs() (single, collection []string) {
	seen := map[string]bool{}
	for _, g := range s.catalog.Groups {
		for _, m := range g.Maps {
			if m.Source == "workshop" && m.ID != "" && !seen[m.ID] {
				seen[m.ID] = true
				single = append(single, m.ID)
			}
		}
	}
	if s.catalog.Collection != "" {
		for _, id := range collectionChildren(s.catalog.Collection) {
			if !seen[id] {
				seen[id] = true
				collection = append(collection, id)
			}
		}
	}
	return
}

type WSStatus struct {
	Cached            map[string]bool `json:"cached"`
	Missing           int             `json:"missing"`
	CollectionKnown   bool            `json:"collection_known"`
	CollectionMissing int             `json:"collection_missing"`
}

func (s *Server) WorkshopStatus() WSStatus {
	single, coll := s.WorkshopIDs()
	st := WSStatus{Cached: map[string]bool{}, CollectionKnown: len(coll) > 0}
	for _, id := range single {
		c := s.WorkshopCached(id)
		st.Cached[id] = c
		if !c {
			st.Missing++
		}
	}
	for _, id := range coll {
		c := s.WorkshopCached(id)
		st.Cached[id] = c
		if !c {
			st.Missing++
			st.CollectionMissing++
		}
	}
	return st
}

// setProgress shows a live line (e.g. download size) under the job steps.
func (s *Server) setProgress(msg string) {
	s.mu.Lock()
	s.job.Progress = msg
	s.mu.Unlock()
}

// downloadWatch returns a function to call while waiting for a Workshop map:
// it reports how much has been downloaded so far.
func (s *Server) downloadWatch(what string) func() {
	start, t0 := s.workshopBytes(), time.Now()
	return func() {
		got := s.workshopBytes() - start
		el := time.Since(t0).Round(time.Second)
		if got > 0 {
			s.setProgress(fmt.Sprintf("Downloading %s: %s so far (%s). The current map keeps running.", what, mb(got), el))
		} else {
			s.setProgress(fmt.Sprintf("Waiting for %s (%s)…", what, el))
		}
	}
}

// Predownload loads every Workshop map that isn't on disk yet, one after the
// other, so later map changes are instant. It ends on the start map.
func (s *Server) Predownload() error {
	s.mu.Lock()
	if s.job.Running {
		s.mu.Unlock()
		return errors.New("a map change is already in progress")
	}
	s.job = Job{Running: true, Title: "Downloading Workshop maps"}
	s.mu.Unlock()
	go func() {
		err := s.predownload()
		s.mu.Lock()
		s.job.Running = false
		s.job.Progress = ""
		if err != nil {
			s.job.Error = err.Error()
		}
		s.mu.Unlock()
		if err != nil {
			logf("pre-download failed: %v", err)
		}
	}()
	return nil
}

func (s *Server) predownload() error {
	st := s.Status()
	if !st.Online {
		return errors.New("server is not answering RCON. Is it running?")
	}
	single, coll := s.WorkshopIDs()
	var todo []string
	for _, id := range single {
		if !s.WorkshopCached(id) {
			todo = append(todo, id)
		}
	}
	collNeeded := s.catalog.Collection != "" && len(coll) == 0 // Steam unreachable: can't tell, so host it
	for _, id := range coll {
		collNeeded = collNeeded || !s.WorkshopCached(id)
	}
	if !collNeeded && len(todo) == 0 {
		s.step("All Workshop maps are already downloaded")
		return nil
	}
	timeout := 20 * time.Minute
	prev := st.Map
	if collNeeded {
		s.mu.Lock()
		onWS := s.onWorkshopMap
		s.mu.Unlock()
		if onWS {
			s.step("Leaving the Workshop map via %s first", s.settings.StartMap)
			s.rcon.Exec("changelevel " + s.settings.StartMap)
			s.waitForMap(s.settings.StartMap, prev, 90*time.Second, nil)
			time.Sleep(3 * time.Second)
			prev = s.settings.StartMap
		}
		s.step("Downloading the %s collection (%d maps)", s.catalog.Collection, len(coll))
		if _, err := s.rcon.Exec("host_workshop_collection " + s.catalog.Collection); err != nil {
			return err
		}
		m, ok := s.waitForMap("", prev, timeout, s.downloadWatch("the collection"))
		if !ok {
			return errors.New("the collection did not finish loading in 20 minutes")
		}
		s.mu.Lock()
		s.collectionHosted, s.onWorkshopMap = true, false
		s.mu.Unlock()
		s.step("Collection ready (now on %s)", m)
		time.Sleep(8 * time.Second)
		prev = m
	}
	for i, id := range todo {
		s.step("Downloading Workshop map %d of %d (%s)", i+1, len(todo), id)
		if _, err := s.rcon.Exec("host_workshop_map " + id); err != nil {
			return err
		}
		s.mu.Lock()
		s.collectionHosted, s.onWorkshopMap = false, true
		s.mu.Unlock()
		m, ok := s.waitForMap("", prev, timeout, s.downloadWatch("map "+id))
		if !ok {
			s.step("Map %s did not load in time, skipping it", id)
			continue
		}
		s.step("Downloaded: %s", m)
		time.Sleep(3 * time.Second)
		prev = m
	}
	s.setProgress("")
	s.step("Back to %s", s.settings.StartMap)
	if _, err := s.rcon.Exec("changelevel " + s.settings.StartMap); err != nil {
		return err
	}
	s.mu.Lock()
	s.onWorkshopMap = false
	s.mu.Unlock()
	if _, ok := s.waitForMap(s.settings.StartMap, prev, 90*time.Second, nil); ok {
		time.Sleep(2 * time.Second)
		s.rcon.ExecLines(BaseLines())
	}
	s.step("Done. Workshop maps will now load without waiting")
	return nil
}
