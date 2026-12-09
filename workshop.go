package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

type wsInfo struct {
	Title   string `json:"title"`
	Preview string `json:"preview"`
}

var (
	wsMu    sync.Mutex
	wsCache = map[string]wsInfo{}
)

// workshopInfo returns titles and preview images for Workshop IDs, fetched
// from Steam's public API (no key needed). Failures are silent: the UI just
// shows plain cards.
func workshopInfo(w http.ResponseWriter, r *http.Request) {
	ids := strings.Split(r.URL.Query().Get("ids"), ",")
	var missing []string
	wsMu.Lock()
	for _, id := range ids {
		if _, ok := wsCache[id]; !ok && id != "" {
			if _, err := strconv.ParseUint(id, 10, 64); err == nil {
				missing = append(missing, id)
			}
		}
	}
	wsMu.Unlock()
	if len(missing) > 0 {
		form := url.Values{"itemcount": {strconv.Itoa(len(missing))}}
		for i, id := range missing {
			form.Set("publishedfileids["+strconv.Itoa(i)+"]", id)
		}
		cl := &http.Client{Timeout: 8 * time.Second}
		if resp, err := cl.PostForm("https://api.steampowered.com/ISteamRemoteStorage/GetPublishedFileDetails/v1/", form); err == nil {
			var out struct {
				Response struct {
					Details []struct {
						ID      string `json:"publishedfileid"`
						Title   string `json:"title"`
						Preview string `json:"preview_url"`
					} `json:"publishedfiledetails"`
				} `json:"response"`
			}
			if json.NewDecoder(resp.Body).Decode(&out) == nil {
				wsMu.Lock()
				for _, d := range out.Response.Details {
					wsCache[d.ID] = wsInfo{Title: d.Title, Preview: d.Preview}
				}
				wsMu.Unlock()
			}
			resp.Body.Close()
		}
	}
	res := map[string]wsInfo{}
	wsMu.Lock()
	for _, id := range ids {
		if v, ok := wsCache[id]; ok {
			res[id] = v
		}
	}
	wsMu.Unlock()
	writeJSON(w, res)
}
