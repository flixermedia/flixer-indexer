package api

import (
	"net/http"
	"os"
	"time"

	"github.com/flixermedia/flixer-indexer/internal/models"
	"github.com/flixermedia/flixer-indexer/internal/themes"
)

const maxThemeQueue = 500

func (s *Server) locateTheme(w http.ResponseWriter, r *http.Request) (string, bool) {
	var task themes.Task
	if !decode(w, r, &task) {
		return "", false
	}
	if s.Pipeline.Themes == nil || task.LibraryID == "" || task.Path == "" {
		return "", true
	}
	lib, err := s.Pipeline.Library(r.Context(), task.LibraryID)
	if err != nil {
		return "", true
	}
	return s.Pipeline.Themes.Locate(lib, task, s.Pipeline.FolderRoot(lib, task.Path)), true
}

// theme serves an item's theme song if one has been downloaded. The path comes
// from the signed body but is only used to look up files this service wrote.
func (s *Server) theme(w http.ResponseWriter, r *http.Request) {
	path, ok := s.locateTheme(w, r)
	if !ok {
		return
	}
	if path == "" {
		writeError(w, http.StatusNotFound, "no theme")
		return
	}
	f, err := os.Open(path)
	if err != nil {
		writeError(w, http.StatusNotFound, "no theme")
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		writeError(w, http.StatusNotFound, "no theme")
		return
	}
	w.Header().Set("Content-Type", "audio/mpeg")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, themes.FileName, info.ModTime(), f)
}

// themeExists reports whether a downloaded theme song is present on disk.
func (s *Server) themeExists(w http.ResponseWriter, r *http.Request) {
	path, ok := s.locateTheme(w, r)
	if !ok {
		return
	}
	exists := false
	if path != "" {
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			exists = true
		}
	}
	writeJSON(w, http.StatusOK, map[string]bool{"exists": exists})
}

type queueThemesRequest struct {
	Items []themes.Task `json:"items"`
}

// queueThemes enqueues downloads for existing items; flixer calls it from the admin sync button.
func (s *Server) queueThemes(w http.ResponseWriter, r *http.Request) {
	var req queueThemesRequest
	if !decode(w, r, &req) {
		return
	}
	if len(req.Items) > maxThemeQueue {
		writeError(w, http.StatusBadRequest, "too many items")
		return
	}
	if !s.Pipeline.ThemesEnabled() {
		writeError(w, http.StatusConflict, "theme downloads are disabled")
		return
	}
	queued := 0
	for _, task := range req.Items {
		if task.LibraryID == "" || task.Path == "" || task.TMDBID == "" {
			continue
		}
		if s.Pipeline.QueueTheme(r.Context(), task) {
			queued++
		}
	}
	writeJSON(w, http.StatusOK, map[string]int{"queued": queued})
}

type checkThemeEntry struct {
	ID   string      `json:"id"`
	Task themes.Task `json:"task"`
}

type checkThemesRequest struct {
	Items []checkThemeEntry `json:"items"`
}

type foundThemeEntry struct {
	ID        string `json:"id"`
	Location  string `json:"location"`
	Path      string `json:"path"`
	SizeBytes int64  `json:"sizeBytes"`
	UpdatedAt string `json:"updatedAt"`
}

// checkThemes reports which of the requested media items currently have a downloaded theme song on disk.
func (s *Server) checkThemes(w http.ResponseWriter, r *http.Request) {
	var req checkThemesRequest
	if !decode(w, r, &req) {
		return
	}
	if len(req.Items) > maxThemeQueue {
		writeError(w, http.StatusBadRequest, "too many items")
		return
	}
	found := []foundThemeEntry{}
	if s.Pipeline.Themes == nil {
		writeJSON(w, http.StatusOK, map[string]any{"found": found})
		return
	}
	libs := map[string]models.Library{}
	for _, entry := range req.Items {
		if entry.ID == "" || entry.Task.LibraryID == "" || entry.Task.Path == "" {
			continue
		}
		lib, ok := libs[entry.Task.LibraryID]
		if !ok {
			loaded, err := s.Pipeline.Library(r.Context(), entry.Task.LibraryID)
			if err != nil {
				continue
			}
			lib = loaded
			libs[entry.Task.LibraryID] = lib
		}
		alongside, cached := s.Pipeline.Themes.Paths(lib, entry.Task, s.Pipeline.FolderRoot(lib, entry.Task.Path))
		var matchedPath, location string
		var matchedInfo os.FileInfo
		if alongside != "" {
			if info, err := os.Stat(alongside); err == nil && !info.IsDir() {
				matchedPath, location, matchedInfo = alongside, "alongside", info
			}
		}
		if matchedInfo == nil && cached != "" {
			if info, err := os.Stat(cached); err == nil && !info.IsDir() {
				matchedPath, location, matchedInfo = cached, "cache", info
			}
		}
		if matchedInfo != nil {
			found = append(found, foundThemeEntry{
				ID:        entry.ID,
				Location:  location,
				Path:      matchedPath,
				SizeBytes: matchedInfo.Size(),
				UpdatedAt: matchedInfo.ModTime().UTC().Format(time.RFC3339),
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"found": found})
}
