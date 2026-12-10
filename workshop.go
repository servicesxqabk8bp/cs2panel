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
	writeJSON(w, fetchWorkshop(strings.Split(r.URL.Query().Get("ids"), ",")))
}

func fetchWorkshop(ids []string) map[string]wsInfo {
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
	return res
}

var (
	collMu    sync.Mutex
	collCache = map[string][]string{}
	collFail  = map[string]time.Time{} // don't hammer Steam when it's unreachable
)

type collItem struct {
	ID string `json:"id"`
	wsInfo
}

// workshopCollection lists the maps in a Workshop collection with titles and
// preview images, so collection cards get pictures and newly added maps show up.
func workshopCollection(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if _, err := strconv.ParseUint(id, 10, 64); err != nil {
		writeJSON(w, []collItem{})
		return
	}
	children := collectionChildren(id)
	info := fetchWorkshop(children)
	items := []collItem{}
	for _, c := range children {
		items = append(items, collItem{ID: c, wsInfo: info[c]})
	}
	writeJSON(w, items)
}

// collectionChildren returns the Workshop IDs of the maps in a collection
// (cached; empty if Steam can't be reached).
func collectionChildren(id string) []string {
	if _, err := strconv.ParseUint(id, 10, 64); err != nil {
		return nil
	}
	collMu.Lock()
	children, ok := collCache[id]
	collMu.Unlock()
	collMu.Lock()
	failed := time.Since(collFail[id]) < time.Minute
	collMu.Unlock()
	if !ok && !failed {
		collMu.Lock()
		collFail[id] = time.Now()
		collMu.Unlock()
		form := url.Values{"collectioncount": {"1"}, "publishedfileids[0]": {id}}
		cl := &http.Client{Timeout: 8 * time.Second}
		if resp, err := cl.PostForm("https://api.steampowered.com/ISteamRemoteStorage/GetCollectionDetails/v1/", form); err == nil {
			var out struct {
				Response struct {
					Details []struct {
						Children []struct {
							ID       string `json:"publishedfileid"`
							FileType int    `json:"filetype"`
						} `json:"children"`
					} `json:"collectiondetails"`
				} `json:"response"`
			}
			if json.NewDecoder(resp.Body).Decode(&out) == nil && len(out.Response.Details) > 0 {
				for _, c := range out.Response.Details[0].Children {
					if c.FileType == 0 {
						children = append(children, c.ID)
					}
				}
				collMu.Lock()
				collCache[id] = children
				collMu.Unlock()
			}
			resp.Body.Close()
		}
	}
	return children
}
