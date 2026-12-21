package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/hibiken/asynq"

	"github.com/flixermedia/flixer-indexer/internal/books"
	"github.com/flixermedia/flixer-indexer/internal/config"
	"github.com/flixermedia/flixer-indexer/internal/flixerclient"
	"github.com/flixermedia/flixer-indexer/internal/images"
	"github.com/flixermedia/flixer-indexer/internal/models"
	"github.com/flixermedia/flixer-indexer/internal/naming"
	"github.com/flixermedia/flixer-indexer/internal/nfo"
	"github.com/flixermedia/flixer-indexer/internal/providers"
	"github.com/flixermedia/flixer-indexer/internal/providers/registry"
	"github.com/flixermedia/flixer-indexer/internal/scanner"
	"github.com/flixermedia/flixer-indexer/internal/tasklog"
	"github.com/flixermedia/flixer-indexer/internal/trickplay"
)

// handleScan walks a library and queues an identify task per item.
func (p *Pipeline) handleScan(ctx context.Context, t *asynq.Task) error {
	var req models.ScanRequest
	if err := json.Unmarshal(t.Payload(), &req); err != nil {
		return fmt.Errorf("bad payload: %w", asynq.SkipRetry)
	}
	lib, err := p.Library(ctx, req.LibraryID)
	if err != nil {
		return err
	}
	if err := validateScanJobs(req.Jobs); err != nil {
		return fmt.Errorf("%w: %w", err, asynq.SkipRetry)
	}
	if req.TrickplayOnly && (len(req.Jobs) > 0 || len(req.Paths) > 0) {
		return fmt.Errorf("trickplay-only cannot be combined with scan jobs or paths: %w", asynq.SkipRetry)
	}
	fullLibraryScan := len(req.Paths) == 0
	tracked := req.TrackProgress || (fullLibraryScan && len(req.Jobs) == 0 && !req.TrickplayOnly)
	scanID := ""
	if tracked {
		scanID, err = newTaskLockToken()
		if err != nil {
			return err
		}
		if err := p.Progress.Start(ctx, lib.ID, scanID, fullLibraryScan && len(req.Jobs) == 0 && !req.TrickplayOnly); err != nil {
			return fmt.Errorf("start scan progress: %w", err)
		}
	}
	if req.TrickplayOnly {
		return p.handleTrickplayScan(ctx, lib, scanID)
	}
	p.logger(ctx).Info("scan started", "library", lib.ID, "name", lib.Name, "type", lib.Type)
	useScanState := fullLibraryScan && !req.Force && len(req.Jobs) == 0
	indexed := map[string]models.ScanState{}
	if useScanState {
		indexed, err = p.indexedScanState(ctx, lib.ID)
		if err != nil {
			if tracked {
				_ = p.Progress.WalkFailed(context.WithoutCancel(ctx), lib.ID, scanID, err)
			}
			return fmt.Errorf("load indexed scan state: %w", err)
		}
	}
	unchangedIDs := make([]string, 0)
	unchangedProgressIDs := make([]string, 0)

	emit := func(w models.Work) error {
		if len(req.Jobs) == 1 && req.Jobs[0] == "hashes" && !hashableItemType(w.Item.Type) {
			return nil
		}
		if state, ok := indexed[w.Item.Path]; useScanState && ok && sameScanState(state, w.Item) {
			unchangedIDs = append(unchangedIDs, state.ID)
			unchangedProgressIDs = append(unchangedProgressIDs, progressItemID("skip", w.Item.Path))
			return nil
		}
		w.Force = req.Force
		w.Jobs = req.Jobs
		w.DisableProviderLookups = req.DisableProviderLookups
		w.RequireCompleteMatch = req.RequireCompleteMatch
		w.Untracked = (len(req.Jobs) > 0 || !fullLibraryScan) && !req.TrackProgress
		w.ScanID = scanID
		queued, err := p.Enqueue(ctx, config.QueueIdentify, TypeIdentify, w, maxRetry)
		if err != nil {
			return err
		}
		if queued && tracked {
			return p.Progress.Discovered(ctx, lib.ID, scanID)
		}
		return nil
	}
	if fullLibraryScan {
		err = scanner.Scan(ctx, lib, emit)
	} else {
		for _, path := range req.Paths {
			if err = scanner.ScanFolderBranch(ctx, lib, path, emit); err != nil {
				break
			}
		}
	}
	if err == nil && len(unchangedIDs) > 0 {
		for start := 0; start < len(unchangedIDs); start += 500 {
			end := min(start+500, len(unchangedIDs))
			if err = p.Client.MarkScanItemsSeen(ctx, lib.ID, unchangedIDs[start:end]); err != nil {
				break
			}
		}
		for start := 0; err == nil && start < len(unchangedProgressIDs); start += 500 {
			end := min(start+500, len(unchangedProgressIDs))
			err = p.Progress.Skipped(ctx, lib.ID, scanID, unchangedProgressIDs[start:end])
		}
	}
	if err != nil {
		if tracked {
			if progressErr := p.Progress.WalkFailed(context.WithoutCancel(ctx), lib.ID, scanID, err); progressErr != nil {
				p.Log.Error("could not record scan failure", "library", lib.ID, "error", progressErr)
			}
		}
		return fmt.Errorf("scan %s: %w: %w", lib.ID, err, asynq.SkipRetry)
	}
	p.logger(ctx).Info("scan walk finished", "library", lib.ID)
	if len(req.Jobs) > 0 {
		if req.TrackProgress {
			return p.Progress.WalkDone(ctx, lib.ID, scanID)
		}
		return nil
	}
	if !tracked {
		return nil
	}
	if err := p.Progress.WalkDone(ctx, lib.ID, scanID); err != nil {
		return err
	}
	// Targeted scans must not prune items outside the paths they visited.
	if fullLibraryScan {
		status, err := p.Progress.Get(ctx, lib.ID)
		if err != nil {
			return fmt.Errorf("read scan progress: %w", err)
		}
		if status != nil && status.Discovered == 0 {
			p.logger(ctx).Warn("skipping cleanup for an empty scan", "library", lib.ID)
		}
		p.pruneIfComplete(ctx, lib.ID, scanID)
	}
	return nil
}

func (p *Pipeline) indexedScanState(ctx context.Context, libraryID string) (map[string]models.ScanState, error) {
	state := make(map[string]models.ScanState)
	afterID := ""
	for {
		page, err := p.Client.ScanState(ctx, libraryID, afterID, 500)
		if err != nil {
			return nil, err
		}
		for _, item := range page {
			state[item.Path] = item
		}
		if len(page) < 500 {
			return state, nil
		}
		next := page[len(page)-1].ID
		if next == "" || next == afterID {
			return nil, errors.New("scan state pagination did not advance")
		}
		afterID = next
	}
}

func sameScanState(state models.ScanState, item models.Item) bool {
	if state.ID == "" || state.SizeBytes == nil || *state.SizeBytes != item.SizeBytes || state.ModifiedAt == "" || item.ModifiedAt == "" ||
		state.NFOPresent || item.NFOPresent || state.LocalImagesUsed || item.LocalImagesUsed ||
		state.MatchConfidence == "" || state.MatchConfidence == models.MatchConfidenceUnknown {
		return false
	}
	previous, err := time.Parse(time.RFC3339Nano, state.ModifiedAt)
	if err != nil {
		return false
	}
	current, err := time.Parse(time.RFC3339Nano, item.ModifiedAt)
	return err == nil && previous.UTC().Truncate(time.Millisecond).Equal(current.UTC().Truncate(time.Millisecond))
}

func (p *Pipeline) handleChange(ctx context.Context, t *asynq.Task) error {
	var req models.PathChangeRequest
	if err := json.Unmarshal(t.Payload(), &req); err != nil || req.LibraryID == "" || (len(req.Paths) == 0 && len(req.Removed) == 0) {
		return fmt.Errorf("bad path change payload: %w", asynq.SkipRetry)
	}
	for _, target := range req.Removed {
		if target.Path == "" {
			return fmt.Errorf("bad removal path: %w", asynq.SkipRetry)
		}
	}
	for _, path := range req.Paths {
		if path == "" {
			return fmt.Errorf("bad scan path: %w", asynq.SkipRetry)
		}
	}
	lib, err := p.Library(ctx, req.LibraryID)
	if err != nil {
		return err
	}
	if len(req.Removed) > 0 {
		removed, err := p.Client.DeleteItemsAtPaths(ctx, req.LibraryID, req.Removed)
		if err != nil {
			return err
		}
		p.logger(ctx).Info("removed indexed items at changed paths", "library", req.LibraryID, "targets", len(req.Removed), "removed", removed)
	}
	for _, path := range req.Paths {
		if err := scanner.ScanBranch(ctx, lib, path, func(w models.Work) error {
			w.Untracked = true
			_, err := p.Enqueue(ctx, config.QueueIdentify, TypeIdentify, w, maxRetry)
			return err
		}); err != nil {
			return fmt.Errorf("scan changed path %s: %w: %w", path, err, asynq.SkipRetry)
		}
	}
	return nil
}

var supportedScanJobs = map[string]bool{
	"images": true, "descriptions": true, "fileData": true, "lyrics": true, "hashes": true,
}

func hashableItemType(itemType string) bool {
	return itemType == models.ItemMovie || itemType == models.ItemEpisode || itemType == models.ItemVideo || itemType == models.ItemTrack
}

func validateScanJobs(jobs []string) error {
	seen := make(map[string]bool, len(jobs))
	for _, job := range jobs {
		if !supportedScanJobs[job] {
			return fmt.Errorf("unsupported scan job %q", job)
		}
		if seen[job] {
			return fmt.Errorf("duplicate scan job %q", job)
		}
		seen[job] = true
	}
	return nil
}

func hasJob(w models.Work, jobs ...string) bool {
	for _, selected := range w.Jobs {
		for _, job := range jobs {
			if selected == job {
				return true
			}
		}
	}
	return false
}

// handleRefresh re-describes a single path and runs it through the pipeline.
func (p *Pipeline) handleTrickplayScan(ctx context.Context, lib models.Library, scanID string) error {
	p.logger(ctx).Info("trickplay backfill started", "library", lib.ID, "name", lib.Name)
	err := scanner.Scan(ctx, lib, func(w models.Work) error {
		item := w.Item
		if (item.Type != models.ItemMovie && item.Type != models.ItemEpisode && item.Type != models.ItemVideo) || item.RootID == "" || item.RelativePath == "" {
			return nil
		}
		task := trickplay.Task{
			LibraryID: item.LibraryID, Path: item.Path, RootID: item.RootID,
			RelativePath: item.RelativePath, TrackProgress: scanID != "", ScanID: scanID,
		}
		if p.Trickplay == nil {
			return errors.New("trickplay generator is unavailable")
		}
		needsGeneration, err := p.Trickplay.NeedsGeneration(task)
		if err != nil {
			return fmt.Errorf("check trickplay for %s: %w", item.Path, err)
		}
		if !needsGeneration {
			return nil
		}
		queued, err := p.Enqueue(ctx, config.QueueTrickplay, TypeTrickplay, task, 1)
		if err != nil {
			p.logger(ctx).Warn("could not queue trickplay during backfill", "library", lib.ID, "error", err)
			if scanID != "" {
				return err
			}
			return nil
		}
		if queued && scanID != "" {
			return p.Progress.Discovered(ctx, lib.ID, scanID)
		}
		return nil
	})
	if err != nil {
		if scanID != "" {
			if progressErr := p.Progress.WalkFailed(context.WithoutCancel(ctx), lib.ID, scanID, err); progressErr != nil {
				p.Log.Error("could not record scan failure", "library", lib.ID, "error", progressErr)
			}
		}
		return err
	}
	if scanID != "" {
		return p.Progress.WalkDone(ctx, lib.ID, scanID)
	}
	return nil
}

func (p *Pipeline) handleTrickplay(ctx context.Context, t *asynq.Task) error {
	if !p.IsTrickplayEnabled() {
		return nil
	}
	if p.Trickplay == nil {
		return fmt.Errorf("trickplay generator is unavailable: %w", asynq.SkipRetry)
	}
	var task trickplay.Task
	if err := json.Unmarshal(t.Payload(), &task); err != nil || task.Path == "" || task.RootID == "" || task.RelativePath == "" {
		return fmt.Errorf("bad trickplay payload: %w", asynq.SkipRetry)
	}
	if p.TaskLogs != nil && tasklog.InTask(ctx) {
		log := p.logger(ctx)
		ctx = trickplay.WithOutput(ctx, func(line string) { log.Info("ffmpeg: " + line) })
	}
	if err := p.Trickplay.Generate(ctx, task); err != nil {
		p.logger(ctx).Warn("trickplay generation failed", "library", task.LibraryID, "error", err)
		return err
	}
	if task.TrackProgress {
		return p.Progress.Done(ctx, task.LibraryID, task.ScanID, progressItemID("trickplay", task.Path))
	}
	return nil
}

func (p *Pipeline) handleRefresh(ctx context.Context, t *asynq.Task) error {
	var req models.RefreshRequest
	if err := json.Unmarshal(t.Payload(), &req); err != nil {
		return fmt.Errorf("bad payload: %w", asynq.SkipRetry)
	}
	lib, err := p.Library(ctx, req.LibraryID)
	if err != nil {
		return err
	}
	switch req.ItemType {
	case models.ItemSeries, models.ItemSeason, models.ItemAlbum, models.ItemAudiobook:
		// A container refresh re-indexes every item beneath it.
		err := scanner.ScanBranch(ctx, lib, req.Path, func(w models.Work) error {
			w.Force, w.Untracked, w.Priority = true, true, req.Priority
			if req.EpisodeOrder != "" {
				w.Hints.EpisodeOrder = req.EpisodeOrder
			}
			if w.Item.Type == req.ItemType && filepath.Clean(w.Item.Path) == filepath.Clean(req.Path) {
				w.Item.ProviderIDs = providers.MergeIDs(req.ProviderIDs, w.Item.ProviderIDs)
			}
			if req.ItemType == models.ItemSeries {
				w.Hints.SeriesIDs = providers.MergeIDs(req.ProviderIDs, w.Hints.SeriesIDs)
			} else {
				w.Hints.SeriesIDs = providers.MergeIDs(req.SeriesProviderIDs, w.Hints.SeriesIDs)
			}
			_, err := p.Enqueue(ctx, config.QueueIdentify, TypeIdentify, w, maxRetry)
			return err
		})
		if err != nil {
			return fmt.Errorf("%w: %w", err, asynq.SkipRetry)
		}
		return nil
	}
	w, err := scanner.Describe(ctx, lib, req.Path, req.ItemType)
	if err != nil {
		return fmt.Errorf("%w: %w", err, asynq.SkipRetry)
	}
	w.Force, w.Untracked, w.Priority = true, true, req.Priority
	w.Item.ProviderIDs = providers.MergeIDs(req.ProviderIDs, w.Item.ProviderIDs)
	w.Hints.SeriesIDs = providers.MergeIDs(req.SeriesProviderIDs, w.Hints.SeriesIDs)
	_, err = p.Enqueue(ctx, config.QueueIdentify, TypeIdentify, w, maxRetry)
	return err
}

func (p *Pipeline) folderRoot(lib models.Library, path string) string {
	for _, f := range lib.Folders {
		if f.AbsolutePath != "" && isWithin(path, f.AbsolutePath) {
			return f.AbsolutePath
		}
	}
	return ""
}

func isWithin(child, parent string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// nfoPath returns the first NFO file that exists for the item.
func nfoCandidates(item models.Item, root string) []string {
	dir := filepath.Dir(item.Path)
	var candidates []string
	switch item.Type {
	case models.ItemSeries:
		candidates = []string{filepath.Join(item.Path, "tvshow.nfo")}
	case models.ItemSeason:
		candidates = []string{filepath.Join(item.Path, "season.nfo")}
	case models.ItemAlbum:
		candidates = []string{filepath.Join(item.Path, "album.nfo")}
	case models.ItemTrack:
		return nil
	default:
		candidates = []string{filepath.Join(dir, naming.Base(item.Path)+".nfo")}
		if item.Type == models.ItemMovie && !strings.EqualFold(filepath.Clean(dir), filepath.Clean(root)) {
			candidates = append(candidates, filepath.Join(dir, "movie.nfo"))
		}
	}
	return candidates
}

func nfoPath(item models.Item, root string) string {
	for _, c := range nfoCandidates(item, root) {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}

// handleIdentify reads local information: NFO, artwork and, for music, tags.
func (p *Pipeline) handleIdentify(ctx context.Context, t *asynq.Task) error {
	w, err := decodeWork(t)
	if err != nil {
		return err
	}
	lib, err := p.Library(ctx, w.Item.LibraryID)
	if err != nil {
		return err
	}
	root := p.folderRoot(lib, w.Item.Path)
	item := &w.Item

	if len(w.Jobs) == 0 || hasJob(w, "images", "descriptions", "lyrics") {
		manualIDs, err := p.Client.ManualMatch(ctx, item.LibraryID, item.Type, item.Path)
		if err != nil {
			return fmt.Errorf("load manual match: %w", err)
		}
		if len(manualIDs) > 0 {
			item.ProviderIDs = manualIDs
			w.Force = true
			w.ManualMatch = true
		}
		var seriesManualIDs map[string]string
		if (item.Type == models.ItemSeason || item.Type == models.ItemEpisode) && w.Hints.SeriesPath != "" {
			seriesManualIDs, err = p.Client.ManualMatch(ctx, item.LibraryID, models.ItemSeries, w.Hints.SeriesPath)
			if err != nil {
				return fmt.Errorf("load series manual match: %w", err)
			}
			if len(seriesManualIDs) > 0 {
				w.Hints.SeriesIDs = seriesManualIDs
				w.Force = true
				w.ManualMatch = true
				if len(manualIDs) == 0 {
					item.ProviderIDs = nil
				}
			}
		}
		seriesNfoValid := true
		if item.Type == models.ItemSeason || item.Type == models.ItemEpisode {
			if w.Hints.SeriesPath != "" {
				path := filepath.Join(w.Hints.SeriesPath, "tvshow.nfo")
				if data, err := nfo.Read(path); err == nil && len(seriesManualIDs) == 0 {
					if p.providers(lib) != nil && !tvshowNfoMatchesSeries(w.Hints.SeriesTitle, data) {
						seriesNfoValid = false
						p.logger(ctx).Warn("ignoring conflicting tvshow.nfo", "path", path, "expectedSeries", w.Hints.SeriesTitle, "nfoTitle", data.Metadata.Title)
					} else {
						w.Hints.SeriesIDs = providers.MergeIDs(w.Hints.SeriesIDs, data.IDs)
					}
				}
			}
		}
		if path := nfoPath(*item, root); path != "" {
			data, err := nfo.Read(path)
			if err != nil {
				p.logger(ctx).Warn("unreadable nfo", "path", path, "error", err)
			} else {
				item.NFOPresent = true
				if len(manualIDs) == 0 && len(seriesManualIDs) == 0 {
					if p.providers(lib) != nil && (!seriesNfoValid || !nfoMatchesWork(w, data)) {
						p.logger(ctx).Warn("ignoring conflicting nfo", "path", path, "expectedTitle", firstNonEmpty(w.Hints.Title, w.Hints.SeriesTitle), "nfoTitle", data.Metadata.Title)
					} else {
						item.Metadata = data.Metadata
						item.ProviderIDs = providers.MergeIDs(item.ProviderIDs, data.IDs)
						w.NFOComplete = data.Complete()
					}
				}
			}
		}

		if !lib.IgnoreLocalImages && (hasJob(w, "images") || len(w.Jobs) == 0) {
			if local := images.FindLocal(*item, root); len(local) > 0 {
				item.Images = local
				item.LocalImagesUsed = true
			}
		}
	}

	if item.Type == models.ItemBook && strings.EqualFold(filepath.Ext(item.Path), ".epub") {
		if meta, err := books.ExtractEPUB(item.Path); err == nil {
			if meta.Title != "" {
				item.Metadata.Title = meta.Title
			}
			if meta.Author != "" {
				item.Metadata.Author = meta.Author
			}
			if meta.Description != "" && item.Metadata.Overview == "" {
				item.Metadata.Overview = meta.Description
			}
			if meta.ISBN != "" {
				item.Metadata.ISBN = meta.ISBN
			}
		}
	}

	if (item.Type == models.ItemTrack || (item.Type == models.ItemAudiobook && item.RootID != "" && item.RelativePath != "")) && (len(w.Jobs) == 0 || hasJob(w, "descriptions", "lyrics", "fileData")) {
		res, err := p.Probe.Probe(ctx, item.Path)
		if err != nil {
			p.logger(ctx).Warn("track probe failed", "path", item.Path, "error", err)
		} else {
			item.Technical = &res.Technical
			applyTags(item, res.Tags)
		}
	}

	if len(w.Jobs) > 0 && !hasJob(w, "images", "descriptions") {
		_, err = p.Enqueue(ctx, config.QueueProbe, TypeProbe, w, maxRetry)
		return err
	}
	_, err = p.Enqueue(ctx, config.QueueMetadata, TypeMetadata, w, maxRetry)
	return err
}

// applyTags lets embedded audio tags override names derived from the path.
func applyTags(item *models.Item, tags map[string]string) {
	m := &item.Metadata
	set := func(dst *string, keys ...string) {
		for _, k := range keys {
			if v := strings.TrimSpace(tags[k]); v != "" {
				*dst = v
				return
			}
		}
	}
	set(&m.Title, "title")
	set(&m.Artist, "artist")
	set(&m.AlbumArtist, "album_artist", "albumartist")
	set(&m.Album, "album")
	set(&m.Label, "label", "publisher")
	if g := strings.TrimSpace(tags["genre"]); g != "" && len(m.Genres) == 0 {
		m.Genres = splitList(g)
	}
	if n, total := splitPair(tags["track"]); n > 0 {
		m.TrackNumber = n
		if total > 0 {
			m.TotalTracks = total
		}
	}
	if n, _ := splitPair(tags["disc"]); n > 0 {
		m.DiscNumber = n
	}
	for _, k := range []string{"date", "year", "originaldate"} {
		if v := tags[k]; len(v) >= 4 {
			if y, err := strconv.Atoi(v[:4]); err == nil {
				m.Year = y
				if len(v) >= 10 {
					m.PremiereDate = v[:10]
				}
				break
			}
		}
	}
	if id := strings.TrimSpace(tags["musicbrainz_trackid"]); id != "" {
		item.ProviderIDs["musicbrainz"] = id
	}
}

func splitPair(s string) (int, int) {
	a, b, _ := strings.Cut(strings.TrimSpace(s), "/")
	n, _ := strconv.Atoi(strings.TrimSpace(a))
	total, _ := strconv.Atoi(strings.TrimSpace(b))
	return n, total
}

func splitList(s string) []string {
	var out []string
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == ';' || r == '/' || r == ',' }) {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// handleMetadata asks remote providers to fill in what local files lacked.
func (p *Pipeline) handleMetadata(ctx context.Context, t *asynq.Task) error {
	w, err := decodeWork(t)
	if err != nil {
		return err
	}
	// A complete NFO skips metadata lookups, but episodes still need a provider-supplied still when no local thumb exists.
	if !w.DisableProviderLookups && (len(w.Jobs) == 0 || hasJob(w, "images", "descriptions")) {
		if !(w.NFOComplete && !w.Force) || len(w.Item.ProviderIDs) == 0 || hasProviderLookupNeed(w) || (w.NFOComplete && needsPersonPhotoLookup(w.Item)) {
			lib, err := p.Library(ctx, w.Item.LibraryID)
			if err != nil {
				return err
			}
			if reg := p.providers(lib); reg != nil {
				if err := p.lookup(ctx, reg, &w); err != nil {
					return err
				}
			} else if w.ManualMatch {
				return fmt.Errorf("cannot resolve a manual match: no metadata provider is configured")
			}
			if w.Item.Type == models.ItemBook || w.Item.Type == models.ItemAudiobook {
				p.enrichBookFromOpenLibrary(ctx, &w)
			}
		} else if w.Item.MatchConfidence == "" && len(w.Item.ProviderIDs) > 0 {
			w.Item.MatchConfidence = models.MatchConfidenceHigh
			w.Item.MatchEvidence = "nfo_provider_id"
		}
	}
	if len(w.Jobs) > 0 && !hasJob(w, "images") {
		_, err = p.Enqueue(ctx, config.QueueProbe, TypeProbe, w, maxRetry)
		return err
	}
	_, err = p.Enqueue(ctx, config.QueueImages, TypeImages, w, maxRetry)
	return err
}

func hasProviderLookupNeed(w models.Work) bool {
	return hasJob(w, "images", "descriptions")
}

func needsPersonPhotoLookup(item models.Item) bool {
	if item.Type != models.ItemMovie && item.Type != models.ItemSeries {
		return false
	}
	for _, people := range [][]models.Person{item.Metadata.Cast, item.Metadata.Crew} {
		for _, person := range people {
			if strings.TrimSpace(person.Name) != "" && !providers.AllowedPersonImage(person.FallbackImage) {
				return true
			}
		}
	}
	return false
}

func needsProviderArtwork(item models.Item) bool {
	if item.Type != models.ItemEpisode {
		return false
	}
	for _, img := range item.Images {
		if img.Type == models.ImageThumb && img.Path != "" {
			return false
		}
	}
	return true
}

func (p *Pipeline) lookup(ctx context.Context, reg *registry.Registry, w *models.Work) error {
	item, h := &w.Item, w.Hints
	query := providers.Query{Title: firstNonEmpty(item.Metadata.Title, h.Title), Year: firstNonZero(item.Metadata.Year, h.Year), IDs: item.ProviderIDs, RequireIDMatch: w.ManualMatch}
	explicitIDs := providers.MergeIDs(nil, query.IDs)

	var res *providers.Result
	var err error
	switch item.Type {
	case models.ItemMovie:
		res, err = reg.Movie(ctx, query)
	case models.ItemSeries:
		res, err = reg.Series(ctx, query)
	case models.ItemAlbum:
		query.Title = firstNonEmpty(h.Album, query.Title)
		query.Artist = h.Artist
		res, err = reg.Album(ctx, query)
	case models.ItemSeason, models.ItemEpisode:
		ids, serr := p.seriesIDs(ctx, reg, h, w.ManualMatch)
		if serr != nil {
			return serr
		}
		w.Hints.SeriesIDs = ids
		explicitIDs = providers.MergeIDs(nil, ids)
		if item.SeasonNumber == nil || len(ids) == 0 {
			return nil
		}
		if item.Type == models.ItemSeason {
			res, err = reg.Season(ctx, ids, *item.SeasonNumber)
		} else if item.EpisodeNumber != nil {
			res, err = reg.EpisodeByOrder(ctx, ids, w.Hints.EpisodeOrder, *item.SeasonNumber, *item.EpisodeNumber)
		}
	default:
		return nil
	}
	if err != nil {
		return err
	}
	item.MatchConfidence, item.MatchEvidence = assessMatch(*w, explicitIDs, res)
	if res == nil {
		if w.ManualMatch && (item.Type == models.ItemMovie || item.Type == models.ItemSeries || item.Type == models.ItemAlbum) {
			return fmt.Errorf("no metadata found for manual match of %s", item.Path)
		}
		return nil
	}
	item.ProviderIDs = providers.MergeIDs(item.ProviderIDs, res.IDs)
	providers.MergeMetadata(&item.Metadata, res.Meta)
	for _, img := range res.Images {
		if img.URL != "" {
			item.Images = append(item.Images, img)
		}
	}
	return nil
}

func (p *Pipeline) enrichBookFromOpenLibrary(ctx context.Context, w *models.Work) {
	item := &w.Item
	if item.Metadata.Overview != "" && item.Metadata.Author != "" && item.Metadata.Year > 0 && item.Metadata.ISBN != "" && len(item.Images) > 0 {
		return
	}
	title := firstNonEmpty(item.Metadata.Title, w.Hints.Title)
	author := firstNonEmpty(item.Metadata.Author, w.Hints.Artist)
	isbn := firstNonEmpty(item.Metadata.ISBN, item.ProviderIDs["isbn"])
	ol, err := books.LookupOpenLibrary(ctx, title, author, isbn)
	if err != nil {
		p.logger(ctx).Warn("openlibrary lookup failed", "title", title, "error", err)
		return
	}
	if ol == nil {
		return
	}
	if item.ProviderIDs == nil {
		item.ProviderIDs = map[string]string{}
	}
	if ol.OpenLibraryID != "" && item.ProviderIDs["openlibrary"] == "" {
		item.ProviderIDs["openlibrary"] = ol.OpenLibraryID
	}
	if ol.ISBN != "" && item.ProviderIDs["isbn"] == "" {
		item.ProviderIDs["isbn"] = ol.ISBN
	}
	if item.Metadata.Author == "" && ol.Author != "" {
		item.Metadata.Author = ol.Author
	}
	if item.Metadata.Overview == "" && ol.Description != "" {
		item.Metadata.Overview = ol.Description
	}
	if item.Metadata.ISBN == "" && ol.ISBN != "" {
		item.Metadata.ISBN = ol.ISBN
	}
	if item.Metadata.Year == 0 && ol.Year > 0 {
		item.Metadata.Year = ol.Year
	}
	if len(item.Metadata.Genres) == 0 && len(ol.Genres) > 0 {
		item.Metadata.Genres = ol.Genres
	}
	if ol.CoverURL != "" {
		hasPoster := false
		for _, img := range item.Images {
			if img.Type == models.ImagePoster {
				hasPoster = true
				break
			}
		}
		if !hasPoster {
			item.Images = append(item.Images, models.Image{
				Type:     models.ImagePoster,
				URL:      ol.CoverURL,
				Provider: "openlibrary",
			})
		}
	}
}

// seriesIDs resolves a series' provider ids for its seasons and episodes.
// Lookups are cached by the registry, so repeating this per episode is cheap.
func (p *Pipeline) seriesIDs(ctx context.Context, reg *registry.Registry, h models.Hints, requireIDMatch bool) (map[string]string, error) {
	ids := providers.MergeIDs(nil, h.SeriesIDs)
	if h.SeriesTitle == "" && len(ids) == 0 {
		if requireIDMatch {
			return nil, fmt.Errorf("no provider IDs found for manual series match of %s", h.SeriesPath)
		}
		return ids, nil
	}
	res, err := reg.Series(ctx, providers.Query{Title: h.SeriesTitle, Year: h.SeriesYear, IDs: ids, RequireIDMatch: requireIDMatch})
	if err != nil {
		return nil, err
	}
	if res == nil && requireIDMatch {
		return nil, fmt.Errorf("no metadata found for manual series match of %s", h.SeriesPath)
	}
	if res != nil {
		ids = providers.MergeIDs(ids, res.IDs)
	}
	return ids, nil
}

var imageQuota = map[string]int{
	models.ImagePoster: 1, models.ImageBackdrop: 3, models.ImageLogo: 1,
	models.ImageBanner: 1, models.ImageThumb: 1, models.ImageDisc: 1, models.ImageBack: 1,
}

// handleImages downloads remote artwork for the types local files lack.
func (p *Pipeline) handleImages(ctx context.Context, t *asynq.Task) error {
	w, err := decodeWork(t)
	if err != nil {
		return err
	}
	if len(w.Jobs) > 0 && !hasJob(w, "images") {
		_, err = p.Enqueue(ctx, config.QueueProbe, TypeProbe, w, maxRetry)
		return err
	}
	lib, err := p.Library(ctx, w.Item.LibraryID)
	if err != nil {
		return err
	}
	item := &w.Item
	place := images.Placement{Library: lib, Item: *item, FolderRoot: p.folderRoot(lib, item.Path)}

	var local, candidates []models.Image
	have := map[string]bool{}
	for _, img := range item.Images {
		if img.Path != "" {
			local = append(local, img)
			have[img.Type] = true
		} else if img.URL != "" {
			candidates = append(candidates, img)
		}
	}

	if !w.DisableProviderLookups {
		if reg := p.providers(lib); reg != nil {
			ids, season := item.ProviderIDs, (*int)(nil)
			switch item.Type {
			case models.ItemSeason:
				ids, season = w.Hints.SeriesIDs, item.SeasonNumber
				fallthrough
			case models.ItemMovie, models.ItemSeries, models.ItemAlbum:
				candidates = append(candidates, reg.Images(ctx, item.Type, ids, season)...)
			}
		}
	}

	if item.Type == models.ItemBook && !have[models.ImagePoster] {
		var coverData []byte
		switch strings.ToLower(filepath.Ext(item.Path)) {
		case ".epub":
			if meta, err := books.ExtractEPUB(item.Path); err == nil {
				coverData = meta.Cover
			}
		case ".cbz":
			if data, err := books.ExtractCBZCover(item.Path); err == nil {
				coverData = data
			}
		}
		if len(coverData) > 0 {
			if img, err := p.Images.SaveBytes(place, models.Image{Type: models.ImagePoster, Provider: "embedded"}, 0, coverData); err == nil {
				local = append(local, img)
				have[models.ImagePoster] = true
			}
		}
	}
	if item.Type == models.ItemAudiobook && !have[models.ImagePoster] {
		if img, ok := p.embeddedCover(ctx, place); ok {
			local = append(local, img)
			have[models.ImagePoster] = true
		}
	}

	saved := map[string]int{}
	seen := map[string]bool{}
	for _, c := range candidates {
		seenKey := c.Type + "\x00" + c.URL
		if have[c.Type] || seen[seenKey] || saved[c.Type] >= imageQuota[c.Type] {
			continue
		}
		if item.Type == models.ItemSeason && c.Season != nil && item.SeasonNumber != nil && *c.Season != *item.SeasonNumber {
			continue
		}
		seen[seenKey] = true
		img, err := p.Images.Save(ctx, place, c, saved[c.Type])
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			p.logger(ctx).Warn("image skipped", "path", item.Path, "provider", c.Provider, "error", err)
			continue
		}
		saved[c.Type]++
		local = append(local, img)
	}

	if item.Type == models.ItemAlbum && !have[models.ImagePoster] && saved[models.ImagePoster] == 0 {
		if img, ok := p.embeddedCover(ctx, place); ok {
			local = append(local, img)
		}
	}

	item.Images = local
	if len(local) > 0 && item.Metadata.Title != "" {
		if reg := p.providers(lib); reg != nil && reg.FlixerDB() != nil {
			reg.FlixerDB().ContributeLocalItemAndImagesAsync(item.Type, item.Metadata, item.ProviderIDs, local)
		}
	}
	_, err = p.Enqueue(ctx, config.QueueProbe, TypeProbe, w, maxRetry)
	return err
}

func (p *Pipeline) embeddedCover(ctx context.Context, place images.Placement) (models.Image, bool) {
	var first string
	_ = filepath.WalkDir(place.Item.Path, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && (naming.IsAudio(d.Name()) || naming.IsAudiobook(d.Name())) {
			first = path
			return filepath.SkipAll
		}
		return nil
	})
	if first == "" {
		return models.Image{}, false
	}
	data, err := p.Images.ExtractEmbedded(ctx, first)
	if err != nil {
		return models.Image{}, false
	}
	img, err := p.Images.SaveBytes(place, models.Image{Type: models.ImagePoster, Provider: "embedded"}, 0, data)
	return img, err == nil
}

// isPermanentProbeError reports ffprobe failures caused by unreadable or corrupt files so scans don't stall on retries.
func isPermanentProbeError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "Invalid argument") ||
		strings.Contains(msg, "Invalid data found when processing input") ||
		strings.Contains(msg, "No such file or directory") ||
		strings.Contains(msg, "Permission denied") ||
		strings.Contains(msg, "moov atom not found") ||
		strings.Contains(msg, "End of file")
}

// handleProbe adds technical details and persists the finished item.
func (p *Pipeline) handleProbe(ctx context.Context, t *asynq.Task) error {
	w, err := decodeWork(t)
	if err != nil {
		return err
	}
	item := &w.Item
	if item.MatchConfidence == "" || item.MatchConfidence == models.MatchConfidenceUnknown {
		item.MatchConfidence, item.MatchEvidence = assessMatch(w, nil, nil)
	}
	if hasJob(w, "hashes") && hashableItemType(item.Type) {
		item.ContentHash, err = hashFile(ctx, item.Path)
		if err != nil {
			return fmt.Errorf("hash media file %s: %w", item.Path, err)
		}
	}

	if len(w.Jobs) == 0 || hasJob(w, "fileData", "lyrics") {
		switch item.Type {
		case models.ItemMovie, models.ItemEpisode, models.ItemVideo, models.ItemTrack, models.ItemAudiobook:
			if item.Technical == nil && item.RelativePath != "" {
				res, err := p.Probe.Probe(ctx, item.Path)
				switch {
				case err == nil:
					item.Technical = &res.Technical
				case ctx.Err() != nil:
					return ctx.Err()
				default:
					retried, _ := asynq.GetRetryCount(ctx)
					if retried < maxRetry && !isPermanentProbeError(err) {
						return err
					}
					p.logger(ctx).Warn("probe failed; indexing without technical details", "path", item.Path, "error", err)
				}
			}
		}
	}

	if len(w.Jobs) == 0 {
		switch item.Type {
		case models.ItemMovie, models.ItemEpisode, models.ItemVideo:
			p.ensureSubtitles(ctx, item, w.Hints)
		}
	}

	lib, err := p.Library(ctx, item.LibraryID)
	if err != nil {
		return err
	}
	finalize(&w, p.folderRoot(lib, item.Path))
	if w.RequireCompleteMatch && !isWorkCompleteForLibrary(w) {
		p.logger(ctx).Info("skipping incomplete item (requireCompleteMatch)", "path", item.Path, "type", item.Type)
		if !w.Untracked {
			return p.Progress.Done(ctx, item.LibraryID, w.ScanID, progressItemID(item.Type, item.Path))
		}
		return nil
	}
	item.UpdateFields = w.Jobs
	id, err := p.Client.UpsertItem(ctx, *item)
	if err != nil {
		if errors.Is(err, flixerclient.ErrPermanent) {
			return fmt.Errorf("%w: %w", err, asynq.SkipRetry)
		}
		return err
	}
	if hasJob(w, "lyrics") && item.Type == models.ItemTrack && id != "" && !w.DisableProviderLookups {
		p.queueLyrics(ctx, item, w.Hints, id)
	}
	if item.Type == models.ItemTrack && !w.DisableProviderLookups {
		p.contributeTrack(ctx, item, w.Hints)
	}
	if len(w.Jobs) > 0 {
		if !w.Untracked {
			return p.Progress.Done(ctx, item.LibraryID, w.ScanID, progressItemID(item.Type, item.Path))
		}
		return nil
	}
	if item.Type == models.ItemTrack && !w.DisableProviderLookups {
		p.queueLyrics(ctx, item, w.Hints, id)
		p.contributeTrack(ctx, item, w.Hints)
	}
	if p.IsTrickplayEnabled() && (item.Type == models.ItemMovie || item.Type == models.ItemEpisode || item.Type == models.ItemVideo) && item.RootID != "" && item.RelativePath != "" {
		task := trickplay.Task{LibraryID: item.LibraryID, Path: item.Path, RootID: item.RootID, RelativePath: item.RelativePath}
		shouldQueue := true
		if p.Trickplay != nil {
			if needs, checkErr := p.Trickplay.NeedsGeneration(task); checkErr == nil && !needs {
				shouldQueue = false
			}
		}
		if shouldQueue {
			if _, enqueueErr := p.Enqueue(ctx, config.QueueTrickplay, TypeTrickplay, task, 1); enqueueErr != nil {
				p.logger(ctx).Warn("could not queue trickplay", "library", item.LibraryID, "error", enqueueErr)
			}
		}
	}
	p.queueTheme(ctx, *item)
	p.queueIntroSync(ctx, *item, id)
	if !w.Untracked {
		if err := p.Progress.Done(ctx, item.LibraryID, w.ScanID, progressItemID(item.Type, item.Path)); err != nil {
			return err
		}
		p.pruneIfComplete(ctx, item.LibraryID, w.ScanID)
	}
	return nil
}

// pruneIfComplete removes items a finished scan did not find, so content that
// moved (another library folder) or disappeared does not linger. It only runs
// once per scan, and never for a scan with failures, since an item that failed
// to index would look missing.
func (p *Pipeline) pruneIfComplete(ctx context.Context, libraryID, scanID string) {
	startedAt, ok, err := p.Progress.ClaimPrune(ctx, libraryID, scanID)
	if err != nil || !ok {
		if err != nil {
			p.logger(ctx).Warn("prune check failed", "library", libraryID, "error", err)
		}
		return
	}
	removed, err := p.Client.PruneLibrary(context.WithoutCancel(ctx), libraryID, startedAt)
	if err != nil {
		p.logger(ctx).Warn("prune failed", "library", libraryID, "error", err)
	} else {
		p.logger(ctx).Info("scan pruned", "library", libraryID, "removed", removed)
	}
	if err := p.Progress.FinishPrune(context.WithoutCancel(ctx), libraryID, scanID); err != nil {
		p.logger(ctx).Error("could not release scan cleanup", "library", libraryID, "error", err)
	}
}

// finalize fills anything still empty from what the filesystem told us.
func finalize(w *models.Work, root string) {
	m, h := &w.Item.Metadata, w.Hints
	if strings.TrimSpace(m.Title) == "" {
		m.Title = h.Title
	}
	if m.Title == "" {
		m.Title = naming.Base(w.Item.Path)
	}
	if m.Year == 0 {
		m.Year = h.Year
	}
	if w.Item.ProviderIDs == nil {
		w.Item.ProviderIDs = map[string]string{}
	}
	if w.Item.Images == nil {
		w.Item.Images = []models.Image{}
	}
	models.AssignKeys(&w.Item, h.SeriesIDs, root)
	if w.Item.Type == models.ItemSeason || w.Item.Type == models.ItemEpisode {
		w.Item.SeriesPath = h.SeriesPath
	}
	if m.Artist == "" {
		m.Artist = h.Artist
	}
	if m.Album == "" {
		m.Album = h.Album
	}
	if w.Item.Technical != nil && m.Runtime == 0 && w.Item.Technical.Duration > 0 {
		m.Runtime = int(w.Item.Technical.Duration/60 + 0.5)
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func firstNonZero(values ...int) int {
	for _, v := range values {
		if v != 0 {
			return v
		}
	}
	return 0
}

func isWorkCompleteForLibrary(w models.Work) bool {
	item := w.Item
	m := item.Metadata
	if strings.TrimSpace(m.Title) == "" {
		return false
	}
	switch item.Type {
	case models.ItemMovie, models.ItemSeries:
		if m.Year > 0 && strings.TrimSpace(m.Overview) != "" && len(m.Genres) > 0 {
			return true
		}
		return (item.MatchConfidence == models.MatchConfidenceHigh || item.MatchConfidence == models.MatchConfidenceMedium) && len(item.ProviderIDs) > 0
	case models.ItemEpisode:
		return item.SeasonNumber != nil && item.EpisodeNumber != nil
	case models.ItemSeason:
		return item.SeasonNumber != nil
	case models.ItemAlbum:
		hasArtist := strings.TrimSpace(m.Artist) != "" || strings.TrimSpace(m.AlbumArtist) != ""
		return m.Year > 0 && len(m.Genres) > 0 && hasArtist
	case models.ItemTrack:
		hasArtist := strings.TrimSpace(m.Artist) != "" || strings.TrimSpace(m.AlbumArtist) != ""
		return hasArtist || strings.TrimSpace(w.Hints.Album) != ""
	default:
		return true
	}
}

func (p *Pipeline) contributeTrack(ctx context.Context, item *models.Item, h models.Hints) {
	lib, err := p.Library(ctx, item.LibraryID)
	if err != nil {
		return
	}
	reg := p.providers(lib)
	if reg == nil || reg.FlixerDB() == nil || !reg.FlixerDB().CanContribute() {
		return
	}
	m := item.Metadata
	title := firstNonEmpty(m.Title, h.Title)
	artist := firstNonEmpty(m.AlbumArtist, m.Artist, h.Artist)
	album := firstNonEmpty(m.Album, h.Album)
	if title == "" || album == "" {
		return
	}
	albumRes, err := reg.Album(ctx, providers.Query{Title: album, Artist: artist, Year: m.Year})
	if err != nil || albumRes == nil || len(albumRes.IDs) == 0 {
		return
	}
	durationMs := 0
	if item.Technical != nil && item.Technical.Duration > 0 {
		durationMs = int(item.Technical.Duration * 1000)
	}
	reg.FlixerDB().ContributeTrackAsync(title, artist, album, albumRes.IDs, m.TrackNumber, m.DiscNumber, durationMs)
}
