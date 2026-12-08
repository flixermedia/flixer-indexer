package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"

	"github.com/flixermedia/flixer-indexer/internal/config"
	"github.com/flixermedia/flixer-indexer/internal/flixerclient"
	"github.com/flixermedia/flixer-indexer/internal/images"
	"github.com/flixermedia/flixer-indexer/internal/models"
	"github.com/flixermedia/flixer-indexer/internal/probe"
	"github.com/flixermedia/flixer-indexer/internal/progress"
	"github.com/flixermedia/flixer-indexer/internal/providers"
	"github.com/flixermedia/flixer-indexer/internal/providers/registry"
	"github.com/flixermedia/flixer-indexer/internal/trickplay"
)

type fakeAPI struct {
	libs                  []models.Library
	mu                    sync.Mutex
	got                   []models.Item
	pruned                []string
	introUpdates          []models.IntroSegmentUpdate
	lyricsUpdates         map[string]string
	existingIntroSegments models.ExistingIntroSegments
	removedTargets        []models.PathRemoval
	manualMatches         map[string]map[string]string
	scanStates            []models.ScanState
	scanStateCalls        int
	seen                  []string
}

func TestNeedsPersonPhotoLookup(t *testing.T) {
	item := models.Item{Type: models.ItemSeries, Metadata: models.Metadata{Cast: []models.Person{{Name: "Actor", Image: "/old/actor.jpg"}}}}
	if !needsPersonPhotoLookup(item) {
		t.Fatal("an NFO photo without a fallback should trigger provider lookup")
	}
	item.Metadata.Cast[0].Image = "https://image.tmdb.org/t/p/original/actor.jpg"
	if !needsPersonPhotoLookup(item) {
		t.Fatal("a remote photo without a fallback should trigger provider lookup")
	}
	item.Metadata.Cast[0].FallbackImage = "https://artworks.thetvdb.com/actor.jpg"
	if needsPersonPhotoLookup(item) {
		t.Fatal("an existing fallback should not trigger another lookup")
	}
}

func (f *fakeAPI) PruneLibrary(_ context.Context, libraryID, _ string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pruned = append(f.pruned, libraryID)
	return 0, nil
}
func (f *fakeAPI) DeleteItemsAtPaths(_ context.Context, _ string, targets []models.PathRemoval) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removedTargets = append(f.removedTargets, targets...)
	return len(targets), nil
}
func (f *fakeAPI) ReportPermissionError(context.Context, flixerclient.PermissionErrorReport) error {
	return nil
}

func (f *fakeAPI) Libraries(context.Context) ([]models.Library, error) { return f.libs, nil }
func (f *fakeAPI) Settings(context.Context) (models.Settings, error)   { return models.Settings{}, nil }
func (f *fakeAPI) ManualMatch(_ context.Context, _, _ string, path string) (map[string]string, error) {
	return f.manualMatches[path], nil
}
func (f *fakeAPI) IntroSyncCandidates(context.Context, string, string, string, int) ([]models.IntroSyncCandidate, string, error) {
	return nil, "", nil
}
func (f *fakeAPI) ExistingIntroSegments(context.Context, string) (models.ExistingIntroSegments, error) {
	return f.existingIntroSegments, nil
}
func (f *fakeAPI) UpsertIntroSegments(_ context.Context, update models.IntroSegmentUpdate) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.introUpdates = append(f.introUpdates, update)
	return nil
}
func (f *fakeAPI) UpsertItemLyrics(_ context.Context, itemID, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lyricsUpdates == nil {
		f.lyricsUpdates = make(map[string]string)
	}
	f.lyricsUpdates[itemID] = text
	return nil
}
func (f *fakeAPI) UpsertItem(_ context.Context, item models.Item) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.got = append(f.got, item)
	return "id", nil
}
func (f *fakeAPI) ScanState(context.Context, string, string, int) ([]models.ScanState, error) {
	f.scanStateCalls++
	return f.scanStates, nil
}
func (f *fakeAPI) MarkScanItemsSeen(_ context.Context, _ string, itemIDs []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, itemIDs...)
	return nil
}

func TestIdentifyUsesManualSeriesMatchInsteadOfNFO(t *testing.T) {
	root := t.TempDir()
	show := filepath.Join(root, "Show")
	if err := os.MkdirAll(filepath.Join(show, "Season 1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(show, "tvshow.nfo"), []byte(`<tvshow><title>Wrong show</title><uniqueid type="tmdb">100</uniqueid></tvshow>`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(show, "Season 1", "episode.nfo"), []byte(`<episodedetails><title>Wrong episode</title><uniqueid type="tmdb">101</uniqueid></episodedetails>`), 0o644); err != nil {
		t.Fatal(err)
	}
	lib := models.Library{ID: "lib", Type: models.LibraryTVShows, Folders: []models.Folder{{RootID: "root", AbsolutePath: root}}}
	api := &fakeAPI{libs: []models.Library{lib}, manualMatches: map[string]map[string]string{show: {"tmdb": "200"}}}
	mr := miniredis.RunT(t)
	opt := asynq.RedisClientOpt{Addr: mr.Addr()}
	queue := asynq.NewClient(opt)
	defer queue.Close()
	inspector := asynq.NewInspector(opt)
	defer inspector.Close()
	p := New(api, images.NewStore(t.TempDir(), "ffmpeg", "test"), fakeProbe{}, nil, queue, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	one := 1
	for _, work := range []models.Work{
		{Item: models.Item{LibraryID: "lib", Type: models.ItemSeries, Path: show}},
		{Item: models.Item{LibraryID: "lib", Type: models.ItemEpisode, Path: filepath.Join(show, "Season 1", "episode.mkv"), SeasonNumber: &one, EpisodeNumber: &one, ProviderIDs: map[string]string{"tmdb": "101"}}, Hints: models.Hints{SeriesPath: show}},
	} {
		payload, err := json.Marshal(work)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.handleIdentify(context.Background(), asynq.NewTask(TypeIdentify, payload)); err != nil {
			t.Fatal(err)
		}
	}
	tasks, err := inspector.ListPendingTasks(config.QueueMetadata)
	if err != nil || len(tasks) != 2 {
		t.Fatalf("metadata tasks = %d, %v", len(tasks), err)
	}
	for _, task := range tasks {
		work, err := decodeWork(asynq.NewTask(TypeMetadata, task.Payload))
		if err != nil || !work.Force {
			t.Fatalf("manual match work = %+v, %v", work, err)
		}
		if work.Item.Type == models.ItemSeries && (work.Item.ProviderIDs["tmdb"] != "200" || work.Item.Metadata.Title == "Wrong show") {
			t.Fatalf("series match overwritten by NFO: %+v", work.Item)
		}
		if work.Item.Type == models.ItemEpisode && work.Hints.SeriesIDs["tmdb"] != "200" {
			t.Fatalf("episode series match overwritten by NFO: %+v", work.Hints)
		}
		if work.Item.Type == models.ItemEpisode && (work.Item.Metadata.Title == "Wrong episode" || len(work.Item.ProviderIDs) != 0) {
			t.Fatalf("episode kept metadata from the old match: %+v", work.Item)
		}
	}
}

func TestManualMatchRequiresProviderResult(t *testing.T) {
	reg := registry.Build(models.Settings{Providers: map[string]models.ProviderSetting{
		"anilist": {Enabled: false},
	}}, nil, "test", "en")
	p := &Pipeline{}
	work := models.Work{
		Item:        models.Item{Type: models.ItemSeries, Path: "/tv/Show", ProviderIDs: map[string]string{"tmdb": "123"}},
		ManualMatch: true,
	}
	if err := p.lookup(context.Background(), reg, &work); err == nil {
		t.Fatal("expected an error when the manual match cannot be resolved")
	}
	one := 1
	episode := models.Work{
		Item:        models.Item{Type: models.ItemEpisode, SeasonNumber: &one, EpisodeNumber: &one},
		Hints:       models.Hints{SeriesPath: "/tv/Show", SeriesIDs: map[string]string{"tmdb": "123"}},
		ManualMatch: true,
	}
	if err := p.lookup(context.Background(), reg, &episode); err == nil {
		t.Fatal("expected an error when an episode's manual series match cannot be resolved")
	}
}

type manualMatchProvider struct {
	name  string
	ids   map[string]string
	title string
}

func (p manualMatchProvider) Name() string { return p.name }
func (p manualMatchProvider) Supports(capability string) bool {
	return capability == "indexer.provider.series" || capability == "indexer.provider.episode"
}
func (p manualMatchProvider) Series(context.Context, providers.Query) (*providers.Result, error) {
	return &providers.Result{IDs: p.ids, Meta: models.Metadata{Title: p.title}}, nil
}
func (p manualMatchProvider) Episode(_ context.Context, ids map[string]string, _, _ int, _ string) (*providers.Result, error) {
	if ids["tmdb"] != "200" {
		return nil, nil
	}
	return &providers.Result{Meta: models.Metadata{Title: "Correct episode"}}, nil
}

func TestManualMatchUsesVerifiedSeriesMetadataForShowsAndEpisodes(t *testing.T) {
	wrong := manualMatchProvider{name: "wrong", ids: map[string]string{"tvdb": "100"}, title: "Wrong show"}
	right := manualMatchProvider{name: "right", ids: map[string]string{"tmdb": "200"}, title: "Correct show"}
	reg := registry.Build(models.Settings{}, nil, "test", "en", wrong, right)
	p := &Pipeline{}
	series := models.Work{
		Item:        models.Item{Type: models.ItemSeries, ProviderIDs: map[string]string{"tmdb": "200"}},
		Hints:       models.Hints{Title: "Wrong show"},
		ManualMatch: true,
	}
	if err := p.lookup(context.Background(), reg, &series); err != nil || series.Item.Metadata.Title != "Correct show" {
		t.Fatalf("series = %+v, error = %v", series.Item, err)
	}
	one := 1
	episode := models.Work{
		Item:        models.Item{Type: models.ItemEpisode, SeasonNumber: &one, EpisodeNumber: &one},
		Hints:       models.Hints{SeriesTitle: "Wrong show", SeriesIDs: map[string]string{"tmdb": "200"}},
		ManualMatch: true,
	}
	if err := p.lookup(context.Background(), reg, &episode); err != nil || episode.Item.Metadata.Title != "Correct episode" || episode.Hints.SeriesIDs["tvdb"] != "" {
		t.Fatalf("episode = %+v, hints = %+v, error = %v", episode.Item, episode.Hints, err)
	}
}

func TestHandleLyricsSyncsExistingSidecar(t *testing.T) {
	root := t.TempDir()
	audio := filepath.Join(root, "song.flac")
	if err := os.WriteFile(audio, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "song.lrc"), []byte("[00:01.00]hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	api := &fakeAPI{}
	pipeline := &Pipeline{
		Client:    api,
		LyricsDir: filepath.Join(root, "cache"),
		Log:       slog.New(slog.NewTextHandler(os.Stderr, nil)),
	}
	payload, err := json.Marshal(lyricsTask{Path: audio, TrackID: "track-1"})
	if err != nil {
		t.Fatal(err)
	}

	if err := pipeline.handleLyrics(context.Background(), asynq.NewTask(TypeLyrics, payload)); err != nil {
		t.Fatal(err)
	}
	if got := api.lyricsUpdates["track-1"]; got != "[00:01.00]hello" {
		t.Fatalf("lyrics update = %q", got)
	}
}

type fakeProbe struct{}

func (fakeProbe) Probe(context.Context, string) (*probe.Result, error) {
	return &probe.Result{Technical: models.Technical{VideoCodec: "h264", Duration: 5400}, Tags: map[string]string{}}, nil
}

func TestEndToEnd(t *testing.T) {
	root := t.TempDir()
	movie := filepath.Join(root, "Movie (2000)")
	_ = os.MkdirAll(movie, 0o755)
	_ = os.WriteFile(filepath.Join(movie, "Movie (2000).mkv"), []byte("x"), 0o644)
	_ = os.WriteFile(filepath.Join(movie, "movie.nfo"), []byte(`<movie><title>The Movie</title><plot>Plot</plot><year>2000</year><genre>Drama</genre></movie>`), 0o644)
	_ = os.WriteFile(filepath.Join(movie, "poster.jpg"), []byte("x"), 0o644)
	show := filepath.Join(root, "Show", "Season 1")
	_ = os.MkdirAll(show, 0o755)
	_ = os.WriteFile(filepath.Join(show, "Show S01E01.mkv"), []byte("x"), 0o644)

	lib := models.Library{ID: "lib", Type: models.LibraryMixed, ImageStorage: models.StorageCache,
		Folders: []models.Folder{{RootID: "r", Path: "Lib", AbsolutePath: root}}}
	api := &fakeAPI{libs: []models.Library{lib}}

	mr := miniredis.RunT(t)
	opt := asynq.RedisClientOpt{Addr: mr.Addr()}
	client := asynq.NewClient(opt)
	defer client.Close()
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	tracker := progress.New(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	p := New(api, images.NewStore(t.TempDir(), "ffmpeg", "test"), fakeProbe{}, tracker, client, log)

	pool := NewPool(opt, p, log)
	conc := map[string]int{}
	for _, q := range config.WorkerQueues {
		conc[q] = 2
	}
	if err := pool.Start(conc); err != nil {
		t.Fatal(err)
	}
	defer pool.Shutdown(context.Background())

	if ok, err := p.StartScan(context.Background(), models.ScanRequest{LibraryID: "lib"}); err != nil || !ok {
		t.Fatalf("start scan: %v %v", ok, err)
	}

	deadline := time.Now().Add(20 * time.Second)
	var s *progress.Scan
	for time.Now().Before(deadline) {
		s, _ = tracker.Get(context.Background(), "lib")
		if s != nil && s.State == progress.StateComplete {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if s == nil || s.State != progress.StateComplete || s.Failed != 0 {
		t.Fatalf("scan did not complete: %+v", s)
	}

	api.mu.Lock()
	defer api.mu.Unlock()
	types := map[string]models.Item{}
	for _, it := range api.got {
		types[it.Type] = it
	}
	if len(api.got) != 4 {
		t.Fatalf("persisted %d items: %+v", len(api.got), types)
	}
	m := types[models.ItemMovie]
	if m.Metadata.Title != "The Movie" || !m.NFOPresent || !m.LocalImagesUsed || m.Technical == nil || m.Technical.VideoCodec != "h264" || m.Metadata.Runtime != 90 {
		t.Errorf("movie = %+v", m)
	}
	if ep := types[models.ItemEpisode]; ep.EpisodeNumber == nil || *ep.EpisodeNumber != 1 || ep.Metadata.Title == "" {
		t.Errorf("episode = %+v", ep)
	}
}

func TestFailedLibraryWalkCannotPrune(t *testing.T) {
	root := t.TempDir()
	lib := models.Library{ID: "lib", Type: models.LibraryMovies, Folders: []models.Folder{{AbsolutePath: filepath.Join(root, "missing")}}}
	api := &fakeAPI{libs: []models.Library{lib}}
	mr := miniredis.RunT(t)
	opt := asynq.RedisClientOpt{Addr: mr.Addr()}
	queue := asynq.NewClient(opt)
	defer queue.Close()
	tracker := progress.New(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	p := New(api, images.NewStore(t.TempDir(), "ffmpeg", "test"), fakeProbe{}, tracker, queue, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	payload, err := json.Marshal(models.ScanRequest{LibraryID: "lib"})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.handleScan(context.Background(), asynq.NewTask(TypeScan, payload)); err == nil {
		t.Fatal("expected unavailable folder to fail the scan")
	}
	scan, err := tracker.Get(context.Background(), "lib")
	if err != nil || scan == nil || scan.State != progress.StateFailed || scan.Error == "" {
		t.Fatalf("scan = %+v, %v", scan, err)
	}
	if len(api.pruned) != 0 {
		t.Fatalf("failed scan pruned libraries: %v", api.pruned)
	}
}

func TestFullScanSkipsUnchangedItemsAndKeepsThemSeen(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "Movie.mkv")
	if err := os.WriteFile(path, []byte("movie"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	size := info.Size()
	api := &fakeAPI{
		libs:       []models.Library{{ID: "lib", Type: models.LibraryMovies, Folders: []models.Folder{{AbsolutePath: root}}}},
		scanStates: []models.ScanState{{ID: "item-id", Path: path, SizeBytes: &size, ModifiedAt: info.ModTime().UTC().Format(time.RFC3339Nano), MatchConfidence: models.MatchConfidenceHigh}},
	}
	mr := miniredis.RunT(t)
	queue := asynq.NewClient(asynq.RedisClientOpt{Addr: mr.Addr()})
	defer queue.Close()
	tracker := progress.New(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	p := New(api, images.NewStore(t.TempDir(), "ffmpeg", "test"), fakeProbe{}, tracker, queue, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	payload, err := json.Marshal(models.ScanRequest{LibraryID: "lib"})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.handleScan(context.Background(), asynq.NewTask(TypeScan, payload)); err != nil {
		t.Fatal(err)
	}
	scan, err := tracker.Get(context.Background(), "lib")
	if err != nil || scan == nil || scan.State != progress.StateComplete || scan.Discovered != 1 || scan.Done != 1 {
		t.Fatalf("unchanged scan progress = %+v, %v", scan, err)
	}
	if len(api.seen) != 1 || api.seen[0] != "item-id" {
		t.Fatalf("unchanged item was not marked seen: %v", api.seen)
	}
	if len(api.pruned) != 1 {
		t.Fatalf("full scan did not retain its normal prune step: %v", api.pruned)
	}
}

func TestForcedFullScanDoesNotLoadOrSkipPersistedState(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "Movie.mkv")
	if err := os.WriteFile(path, []byte("movie"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	size := info.Size()
	api := &fakeAPI{
		libs:       []models.Library{{ID: "lib", Type: models.LibraryMovies, Folders: []models.Folder{{AbsolutePath: root}}}},
		scanStates: []models.ScanState{{ID: "item-id", Path: path, SizeBytes: &size, ModifiedAt: info.ModTime().UTC().Format(time.RFC3339Nano), MatchConfidence: models.MatchConfidenceHigh}},
	}
	mr := miniredis.RunT(t)
	queue := asynq.NewClient(asynq.RedisClientOpt{Addr: mr.Addr()})
	defer queue.Close()
	tracker := progress.New(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	p := New(api, images.NewStore(t.TempDir(), "ffmpeg", "test"), fakeProbe{}, tracker, queue, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	payload, err := json.Marshal(models.ScanRequest{LibraryID: "lib", Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.handleScan(context.Background(), asynq.NewTask(TypeScan, payload)); err != nil {
		t.Fatal(err)
	}
	scan, err := tracker.Get(context.Background(), "lib")
	if err != nil || scan == nil || scan.Discovered != 1 || scan.Done != 0 {
		t.Fatalf("forced scan progress = %+v, %v", scan, err)
	}
	if api.scanStateCalls != 0 || len(api.seen) != 0 {
		t.Fatalf("forced scan used incremental state: calls=%d seen=%v", api.scanStateCalls, api.seen)
	}
}

func TestSameScanStateRequiresExactStatsAndNoSidecars(t *testing.T) {
	size := int64(10)
	state := models.ScanState{ID: "item", SizeBytes: &size, ModifiedAt: "2026-01-01T00:00:00.123Z", MatchConfidence: models.MatchConfidenceHigh}
	item := models.Item{SizeBytes: 10, ModifiedAt: "2026-01-01T00:00:00.123456Z"}
	if !sameScanState(state, item) {
		t.Fatal("equal persisted millisecond stats should be unchanged")
	}
	item.SizeBytes++
	if sameScanState(state, item) {
		t.Fatal("size changes must trigger reprocessing")
	}
	item.SizeBytes = size
	item.ModifiedAt = "2026-01-01T00:00:01.123Z"
	if sameScanState(state, item) {
		t.Fatal("modification time changes must trigger reprocessing")
	}
	item.ModifiedAt = "2026-01-01T00:00:00.123Z"
	item.NFOPresent = true
	if sameScanState(state, item) {
		t.Fatal("NFO sidecars must trigger reprocessing")
	}
	item.NFOPresent = false
	item.LocalImagesUsed = true
	if sameScanState(state, item) {
		t.Fatal("local artwork sidecars must trigger reprocessing")
	}
}

func TestAssessMatchUsesEvidenceAcrossMediaTypes(t *testing.T) {
	year := 2001
	season, episode := 1, 2
	tests := []struct {
		name        string
		work        models.Work
		explicitIDs map[string]string
		result      *providers.Result
		confidence  string
		evidence    string
	}{
		{
			name:        "confirmed explicit ID",
			work:        models.Work{Item: models.Item{Type: models.ItemMovie, ProviderIDs: map[string]string{"tmdb": "42"}}},
			explicitIDs: map[string]string{"tmdb": "42"},
			result:      &providers.Result{IDs: map[string]string{"tmdb": "42"}},
			confidence:  models.MatchConfidenceHigh, evidence: "provider_id_confirmed",
		},
		{
			name:       "exact title and year",
			work:       models.Work{Item: models.Item{Type: models.ItemMovie}, Hints: models.Hints{Title: "The Matrix", Year: year}},
			result:     &providers.Result{IDs: map[string]string{"tmdb": "42"}, Meta: models.Metadata{Title: "The Matrix", Year: year}},
			confidence: models.MatchConfidenceHigh, evidence: "title_year_match",
		},
		{
			name:       "title without year evidence",
			work:       models.Work{Item: models.Item{Type: models.ItemSeries}, Hints: models.Hints{Title: "The Matrix"}},
			result:     &providers.Result{IDs: map[string]string{"tmdb": "42"}, Meta: models.Metadata{Title: "The Matrix"}},
			confidence: models.MatchConfidenceMedium, evidence: "title_match_year_unknown",
		},
		{
			name:       "conflicting year",
			work:       models.Work{Item: models.Item{Type: models.ItemMovie}, Hints: models.Hints{Title: "The Matrix", Year: year}},
			result:     &providers.Result{IDs: map[string]string{"tmdb": "42"}, Meta: models.Metadata{Title: "The Matrix", Year: year + 1}},
			confidence: models.MatchConfidenceLow, evidence: "year_conflict",
		},
		{
			name:       "conflicting title",
			work:       models.Work{Item: models.Item{Type: models.ItemMovie}, Hints: models.Hints{Title: "The Matrix", Year: year}},
			result:     &providers.Result{IDs: map[string]string{"tmdb": "42"}, Meta: models.Metadata{Title: "Another Movie", Year: year}},
			confidence: models.MatchConfidenceLow, evidence: "title_conflict",
		},
		{
			name:       "episode resolved from series coordinates",
			work:       models.Work{Item: models.Item{Type: models.ItemEpisode, SeasonNumber: &season, EpisodeNumber: &episode}, Hints: models.Hints{SeriesIDs: map[string]string{"tvdb": "99"}}},
			result:     &providers.Result{IDs: map[string]string{"tvdb": "99", "tmdb": "42"}},
			confidence: models.MatchConfidenceHigh, evidence: "series_episode_coordinates",
		},
		{
			name:       "season resolved from series coordinates without season id",
			work:       models.Work{Item: models.Item{Type: models.ItemSeason, SeasonNumber: &season, ProviderIDs: map[string]string{"tmdb": "77814", "tvdb": "697615"}}, Hints: models.Hints{SeriesIDs: map[string]string{"tmdb": "66788"}}},
			result:     &providers.Result{IDs: map[string]string{}, Meta: models.Metadata{Title: "Season 1"}},
			confidence: models.MatchConfidenceHigh, evidence: "series_episode_coordinates",
		},
		{
			name:       "album and artist match",
			work:       models.Work{Item: models.Item{Type: models.ItemAlbum}, Hints: models.Hints{Album: "Discovery", Artist: "Daft Punk"}},
			result:     &providers.Result{IDs: map[string]string{"musicbrainz": "release"}, Meta: models.Metadata{Album: "Discovery", Artist: "Daft Punk"}},
			confidence: models.MatchConfidenceHigh, evidence: "album_artist_match",
		},
		{
			name:       "track tags match artist album and title",
			work:       models.Work{Item: models.Item{Type: models.ItemTrack, Metadata: models.Metadata{Artist: "Daft Punk", Album: "Discovery", Title: "One More Time"}}, Hints: models.Hints{Artist: "Daft Punk", Album: "Discovery", Title: "One More Time"}},
			confidence: models.MatchConfidenceHigh, evidence: "track_tags_match",
		},
		{
			name:       "track title conflict",
			work:       models.Work{Item: models.Item{Type: models.ItemTrack, Metadata: models.Metadata{Artist: "Daft Punk", Album: "Discovery", Title: "Wrong Track"}}, Hints: models.Hints{Artist: "Daft Punk", Album: "Discovery", Title: "One More Time"}},
			confidence: models.MatchConfidenceLow, evidence: "title_conflict",
		},
		{
			name:       "unidentified item",
			work:       models.Work{Item: models.Item{Type: models.ItemMovie}},
			confidence: models.MatchConfidenceUnidentified, evidence: "no_provider_match",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			confidence, evidence := assessMatch(test.work, test.explicitIDs, test.result)
			if confidence != test.confidence || evidence != test.evidence {
				t.Fatalf("assessment = %q/%q, want %q/%q", confidence, evidence, test.confidence, test.evidence)
			}
		})
	}
}

func TestHashScanPersistsExactMediaDigest(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "Movie.mkv")
	content := []byte("exact duplicate bytes")
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	api := &fakeAPI{libs: []models.Library{{ID: "lib", Type: models.LibraryMovies, Folders: []models.Folder{{RootID: "root", AbsolutePath: root}}}}}
	p := &Pipeline{Client: api, Log: slog.New(slog.NewTextHandler(os.Stderr, nil))}
	work := models.Work{
		Item: models.Item{LibraryID: "lib", Type: models.ItemMovie, Path: path, RootID: "root", RelativePath: "Movie.mkv", ProviderIDs: map[string]string{}, Metadata: models.Metadata{Title: "Movie"}},
		Jobs: []string{"hashes"}, Untracked: true,
	}
	payload, err := json.Marshal(work)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.handleProbe(context.Background(), asynq.NewTask(TypeProbe, payload)); err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(content)
	if len(api.got) != 1 || api.got[0].ContentHash != hex.EncodeToString(want[:]) || len(api.got[0].UpdateFields) != 1 || api.got[0].UpdateFields[0] != "hashes" {
		t.Fatalf("hashed media update = %+v", api.got)
	}
}

func TestWriteNFOCreatesSidecarOnlyInsideLibraryRoot(t *testing.T) {
	root := t.TempDir()
	mediaPath := filepath.Join(root, "Series", "Season 1", "Show S01E01.mkv")
	if err := os.MkdirAll(filepath.Dir(mediaPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mediaPath, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	api := &fakeAPI{libs: []models.Library{{ID: "lib", Type: models.LibraryTVShows, Folders: []models.Folder{{RootID: "root", AbsolutePath: root}}}}}
	p := &Pipeline{Client: api}
	request := models.NFOWriteRequest{LibraryID: "lib", ItemType: models.ItemEpisode, Path: mediaPath, Fields: map[string]string{"title": "Episode"}, ProviderIDs: map[string]string{"imdb": "tt1234567"}}
	if err := p.WriteNFO(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	nfoPath := filepath.Join(filepath.Dir(mediaPath), strings.TrimSuffix(filepath.Base(mediaPath), filepath.Ext(mediaPath))+".nfo")
	if _, err := os.Stat(nfoPath); err != nil {
		t.Fatalf("expected sidecar %s: %v", nfoPath, err)
	}
	request.Path = filepath.Join(t.TempDir(), "outside.mkv")
	if err := p.WriteNFO(context.Background(), request); err == nil {
		t.Fatal("expected outside-library write rejection")
	}
}

func TestTrackedWorkDoesNotShareItemLocksWithOtherRuns(t *testing.T) {
	item := models.Item{LibraryID: "lib", Type: models.ItemSeries, Path: "/library/show"}
	lock := func(scanID string) string {
		data, err := json.Marshal(models.Work{Item: item, ScanID: scanID})
		if err != nil {
			t.Fatal(err)
		}
		return taskItemLockKey(TypeIdentify, data)
	}
	if lock("one") == lock("two") || lock("one") == lock("") || lock("one") != lock("one") {
		t.Fatal("item locks must be stable within a scan and isolated from other work")
	}
}

func TestTrickplayOnlyScanSkipsProgressAndUsesDistinctScanPayload(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "movie.mkv"), []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	lib := models.Library{ID: "lib", Type: models.LibraryMovies, Folders: []models.Folder{{RootID: "root", Path: "Movies", AbsolutePath: root}}}
	mr := miniredis.RunT(t)
	opt := asynq.RedisClientOpt{Addr: mr.Addr()}
	queue := asynq.NewClient(opt)
	defer queue.Close()
	tracker := progress.New(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	p := New(&fakeAPI{libs: []models.Library{lib}}, images.NewStore(t.TempDir(), "ffmpeg", "test"), fakeProbe{}, tracker, queue, logger)
	p.SetTrickplay(true, t.TempDir(), "ffmpeg", 10, 320)
	payload, err := json.Marshal(models.ScanRequest{LibraryID: "lib", TrickplayOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.handleScan(context.Background(), asynq.NewTask(TypeScan, payload)); err != nil {
		t.Fatal(err)
	}
	if scan, err := tracker.Get(context.Background(), "lib"); err != nil || scan != nil {
		t.Fatalf("trickplay-only scan changed progress: scan=%+v err=%v", scan, err)
	}
	for _, req := range []models.ScanRequest{{LibraryID: "lib"}, {LibraryID: "lib", TrickplayOnly: true}} {
		queued, err := p.StartScan(context.Background(), req)
		if err != nil || !queued {
			t.Fatalf("scan payload %+v queued=%v err=%v", req, queued, err)
		}
	}
}

func TestTargetedScanQueuesSelectedJobsWithoutFullScanProgress(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "movie.mkv"), []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	lib := models.Library{ID: "lib", Type: models.LibraryMovies, Folders: []models.Folder{{RootID: "root", Path: "Movies", AbsolutePath: root}}}
	mr := miniredis.RunT(t)
	opt := asynq.RedisClientOpt{Addr: mr.Addr()}
	queue := asynq.NewClient(opt)
	defer queue.Close()
	inspector := asynq.NewInspector(opt)
	defer inspector.Close()
	tracker := progress.New(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	p := New(&fakeAPI{libs: []models.Library{lib}}, images.NewStore(t.TempDir(), "ffmpeg", "test"), fakeProbe{}, tracker, queue, logger)

	payload, err := json.Marshal(models.ScanRequest{LibraryID: "lib", Jobs: []string{"images", "descriptions"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.handleScan(context.Background(), asynq.NewTask(TypeScan, payload)); err != nil {
		t.Fatal(err)
	}
	if scan, err := tracker.Get(context.Background(), "lib"); err != nil || scan != nil {
		t.Fatalf("targeted scan changed progress: scan=%+v err=%v", scan, err)
	}
	tasks, err := inspector.ListPendingTasks(config.QueueIdentify)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("identify tasks = %d, %v", len(tasks), err)
	}
	work, err := decodeWork(asynq.NewTask(TypeIdentify, tasks[0].Payload))
	if err != nil || len(work.Jobs) != 2 || !hasJob(work, "images", "descriptions") || !work.Untracked {
		t.Fatalf("targeted work = %+v, %v", work, err)
	}
}

func TestPathScanIndexesOnlyRequestedFileWithoutPruning(t *testing.T) {
	root := t.TempDir()
	first := filepath.Join(root, "First (2000).mkv")
	second := filepath.Join(root, "Second (2001).mkv")
	for _, path := range []string{first, second} {
		if err := os.WriteFile(path, []byte("video"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	lib := models.Library{ID: "lib", Type: models.LibraryMovies, Folders: []models.Folder{{RootID: "root", Path: "Movies", AbsolutePath: root}}}
	api := &fakeAPI{libs: []models.Library{lib}}
	mr := miniredis.RunT(t)
	opt := asynq.RedisClientOpt{Addr: mr.Addr()}
	queue := asynq.NewClient(opt)
	defer queue.Close()
	tracker := progress.New(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	p := New(api, images.NewStore(t.TempDir(), "ffmpeg", "test"), fakeProbe{}, tracker, queue, logger)

	payload, err := json.Marshal(models.ScanRequest{LibraryID: "lib", Paths: []string{first}})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.handleScan(context.Background(), asynq.NewTask(TypeScan, payload)); err != nil {
		t.Fatal(err)
	}
	inspector := asynq.NewInspector(opt)
	defer inspector.Close()
	tasks, err := inspector.ListPendingTasks(config.QueueIdentify)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("identify tasks = %d, %v", len(tasks), err)
	}
	work, err := decodeWork(asynq.NewTask(TypeIdentify, tasks[0].Payload))
	if err != nil || work.Item.Path != first || !work.Untracked {
		t.Fatalf("identify work = %+v, %v; want only %s", work, err, first)
	}
	if scan, err := tracker.Get(context.Background(), "lib"); err != nil || scan != nil {
		t.Fatalf("path scan changed progress: scan=%+v err=%v", scan, err)
	}
	if len(api.pruned) != 0 {
		t.Fatalf("targeted scan pruned libraries: %v", api.pruned)
	}
}

func TestFolderScanIndexesSelectedBranchWithoutPruning(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"Selected/movie.mkv", "Other/movie.mkv"} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("video"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	lib := models.Library{ID: "lib", Type: models.LibraryMovies, Folders: []models.Folder{{RootID: "root", AbsolutePath: root}}}
	api := &fakeAPI{libs: []models.Library{lib}}
	mr := miniredis.RunT(t)
	opt := asynq.RedisClientOpt{Addr: mr.Addr()}
	queue := asynq.NewClient(opt)
	defer queue.Close()
	tracker := progress.New(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	p := New(api, images.NewStore(t.TempDir(), "ffmpeg", "test"), fakeProbe{}, tracker, queue, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	payload, err := json.Marshal(models.ScanRequest{LibraryID: "lib", Paths: []string{filepath.Join(root, "Selected")}})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.handleScan(context.Background(), asynq.NewTask(TypeScan, payload)); err != nil {
		t.Fatal(err)
	}
	inspector := asynq.NewInspector(opt)
	defer inspector.Close()
	tasks, err := inspector.ListPendingTasks(config.QueueIdentify)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("identify tasks = %d, %v", len(tasks), err)
	}
	work, err := decodeWork(asynq.NewTask(TypeIdentify, tasks[0].Payload))
	if err != nil || work.Item.Path != filepath.Join(root, "Selected", "movie.mkv") || !work.Untracked {
		t.Fatalf("folder scan work = %+v, %v", work, err)
	}
	if len(api.pruned) != 0 {
		t.Fatalf("folder scan pruned libraries: %v", api.pruned)
	}
}

func TestTrackedTargetedScanCompletesAfterItemPipeline(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "movie.mkv"), []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	lib := models.Library{ID: "lib", Type: models.LibraryMovies, Folders: []models.Folder{{RootID: "root", Path: "Movies", AbsolutePath: root}}}
	mr := miniredis.RunT(t)
	opt := asynq.RedisClientOpt{Addr: mr.Addr()}
	queue := asynq.NewClient(opt)
	defer queue.Close()
	tracker := progress.New(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	p := New(&fakeAPI{libs: []models.Library{lib}}, images.NewStore(t.TempDir(), "ffmpeg", "test"), fakeProbe{}, tracker, queue, logger)
	pool := NewPool(opt, p, logger)
	concurrency := map[string]int{}
	for _, q := range config.WorkerQueues {
		concurrency[q] = 2
	}
	if err := pool.Start(concurrency); err != nil {
		t.Fatal(err)
	}
	defer pool.Shutdown(context.Background())

	if queued, err := p.StartScan(context.Background(), models.ScanRequest{
		LibraryID: "lib", Jobs: []string{"images", "descriptions"}, TrackProgress: true,
	}); err != nil || !queued {
		t.Fatalf("start tracked targeted scan: queued=%v err=%v", queued, err)
	}

	deadline := time.Now().Add(20 * time.Second)
	var scan *progress.Scan
	for time.Now().Before(deadline) {
		scan, _ = tracker.Get(context.Background(), "lib")
		if scan != nil && (scan.State == progress.StateComplete || scan.State == progress.StateFailed) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if scan == nil || scan.State != progress.StateComplete || scan.Done != 1 || scan.Failed != 0 {
		t.Fatalf("tracked targeted scan did not complete: %+v", scan)
	}
}

func TestTrackedTrickplayScanTracksQueuedGeneration(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "movie.mkv"), []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	lib := models.Library{ID: "lib", Type: models.LibraryMovies, Folders: []models.Folder{{RootID: "root", Path: "Movies", AbsolutePath: root}}}
	mr := miniredis.RunT(t)
	opt := asynq.RedisClientOpt{Addr: mr.Addr()}
	queue := asynq.NewClient(opt)
	defer queue.Close()
	inspector := asynq.NewInspector(opt)
	defer inspector.Close()
	tracker := progress.New(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	p := New(&fakeAPI{libs: []models.Library{lib}}, images.NewStore(t.TempDir(), "ffmpeg", "test"), fakeProbe{}, tracker, queue, logger)
	p.SetTrickplay(true, t.TempDir(), "ffmpeg", 10, 320)

	payload, err := json.Marshal(models.ScanRequest{LibraryID: "lib", TrickplayOnly: true, TrackProgress: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.handleScan(context.Background(), asynq.NewTask(TypeScan, payload)); err != nil {
		t.Fatal(err)
	}
	scan, err := tracker.Get(context.Background(), "lib")
	if err != nil || scan == nil || scan.State != progress.StateIndexing || scan.Discovered != 1 {
		t.Fatalf("tracked trickplay scan progress = %+v, %v", scan, err)
	}
	tasks, err := inspector.ListPendingTasks(config.QueueTrickplay)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("trickplay tasks = %d, %v", len(tasks), err)
	}
	var task trickplay.Task
	if err := json.Unmarshal(tasks[0].Payload, &task); err != nil || !task.TrackProgress {
		t.Fatalf("trickplay task = %+v, %v", task, err)
	}
}

func TestPoolStartKeepsConcurrencyAppliedBeforeStartup(t *testing.T) {
	mr := miniredis.RunT(t)
	opt := asynq.RedisClientOpt{Addr: mr.Addr()}
	queue := asynq.NewClient(opt)
	defer queue.Close()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	p := New(&fakeAPI{}, images.NewStore(t.TempDir(), "ffmpeg", "test"), fakeProbe{}, nil, queue, logger)
	pool := NewPool(opt, p, logger)
	defer pool.Shutdown(context.Background())

	pool.Apply(map[string]int{config.QueueScan: 2})
	defaults := make(map[string]int, len(config.WorkerQueues))
	for _, workerQueue := range config.WorkerQueues {
		defaults[workerQueue] = 4
	}
	if err := pool.Start(defaults); err != nil {
		t.Fatal(err)
	}
	concurrency := pool.Concurrency()
	if concurrency[config.QueueScan] != 2 {
		t.Fatalf("persisted scan concurrency = %d, want 2", concurrency[config.QueueScan])
	}
	if concurrency[config.QueueIdentify] != 4 {
		t.Fatalf("default identify concurrency = %d, want 4", concurrency[config.QueueIdentify])
	}
}

func TestTrickplayOnlyScanQueuesOnlyMissingOrStaleResults(t *testing.T) {
	root := t.TempDir()
	files := map[string][]byte{
		"current.mkv": []byte("current source"),
		"stale.mkv":   []byte("updated source"),
		"missing.mkv": []byte("new source"),
	}
	for name, contents := range files {
		if err := os.WriteFile(filepath.Join(root, name), contents, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cache := t.TempDir()
	for name, sourceSize := range map[string]int64{"current.mkv": int64(len(files["current.mkv"])), "stale.mkv": 1} {
		relativePath := filepath.ToSlash(filepath.Join("Movies", name))
		indexDir := filepath.Join(cache, trickplay.Key("root", relativePath), "trickplay")
		if err := os.MkdirAll(indexDir, 0o755); err != nil {
			t.Fatal(err)
		}
		modifiedAt := "2000-01-01T00:00:00Z"
		if name == "current.mkv" {
			info, err := os.Stat(filepath.Join(root, name))
			if err != nil {
				t.Fatal(err)
			}
			modifiedAt = info.ModTime().UTC().Format(time.RFC3339)
		}
		index, err := json.Marshal(trickplay.Index{SourceSize: sourceSize, SourceModifiedAt: modifiedAt})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(indexDir, "index.json"), index, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	lib := models.Library{ID: "lib", Type: models.LibraryMovies, Folders: []models.Folder{{RootID: "root", Path: "Movies", AbsolutePath: root}}}
	mr := miniredis.RunT(t)
	opt := asynq.RedisClientOpt{Addr: mr.Addr()}
	queue := asynq.NewClient(opt)
	defer queue.Close()
	inspector := asynq.NewInspector(opt)
	defer inspector.Close()
	tracker := progress.New(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	p := New(&fakeAPI{libs: []models.Library{lib}}, images.NewStore(t.TempDir(), "ffmpeg", "test"), fakeProbe{}, tracker, queue, logger)
	p.SetTrickplay(true, cache, "ffmpeg", 10, 320)
	payload, err := json.Marshal(models.ScanRequest{LibraryID: "lib", TrickplayOnly: true, TrackProgress: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.handleScan(context.Background(), asynq.NewTask(TypeScan, payload)); err != nil {
		t.Fatal(err)
	}

	tasks, err := inspector.ListPendingTasks(config.QueueTrickplay)
	if err != nil || len(tasks) != 2 {
		t.Fatalf("trickplay tasks = %d, %v", len(tasks), err)
	}
	queuedPaths := make(map[string]bool, len(tasks))
	for _, task := range tasks {
		var payload trickplay.Task
		if err := json.Unmarshal(task.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		queuedPaths[filepath.Base(payload.Path)] = true
	}
	if !queuedPaths["stale.mkv"] || !queuedPaths["missing.mkv"] || queuedPaths["current.mkv"] {
		t.Fatalf("queued trickplay paths = %v", queuedPaths)
	}
	scan, err := tracker.Get(context.Background(), "lib")
	if err != nil || scan == nil || scan.Discovered != 2 {
		t.Fatalf("tracked trickplay scan progress = %+v, %v", scan, err)
	}
}

func TestScanJobValidation(t *testing.T) {
	for _, test := range []struct {
		jobs []string
		want bool
	}{
		{jobs: []string{"images", "descriptions"}, want: true},
		{jobs: []string{"unknown"}},
		{jobs: []string{"images", "images"}},
	} {
		if err := validateScanJobs(test.jobs); (err == nil) != test.want {
			t.Errorf("validateScanJobs(%v) error = %v", test.jobs, err)
		}
	}
}

func TestEnqueueDeduplicatesSameItemAcrossQueuesAndPayloads(t *testing.T) {
	mr := miniredis.RunT(t)
	opt := asynq.RedisClientOpt{Addr: mr.Addr()}
	queue := asynq.NewClient(opt)
	defer queue.Close()
	inspector := asynq.NewInspector(opt)
	defer inspector.Close()
	locks := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer locks.Close()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	p := New(&fakeAPI{}, images.NewStore(t.TempDir(), "ffmpeg", "test"), fakeProbe{}, nil, queue, logger)
	p.TaskLocks = locks

	work := models.Work{Item: models.Item{LibraryID: "lib", Type: models.ItemMovie, Path: "/movies/a.mkv"}}
	queued, err := p.Enqueue(context.Background(), config.QueueIdentify, TypeIdentify, work, maxRetry)
	if err != nil || !queued {
		t.Fatalf("first enqueue: queued=%v err=%v", queued, err)
	}

	changedPayload := work
	changedPayload.Force = true
	changedPayload.Jobs = []string{"images"}
	queued, err = p.Enqueue(context.Background(), config.QueueIdentify, TypeIdentify, changedPayload, maxRetry)
	if err != nil || queued {
		t.Fatalf("duplicate payload enqueue: queued=%v err=%v", queued, err)
	}

	priorityPayload := work
	priorityPayload.Priority = true
	queued, err = p.Enqueue(context.Background(), config.QueueIdentify, TypeIdentify, priorityPayload, maxRetry)
	if err != nil || queued {
		t.Fatalf("duplicate priority enqueue: queued=%v err=%v", queued, err)
	}

	differentItem := work
	differentItem.Item.Path = "/movies/b.mkv"
	queued, err = p.Enqueue(context.Background(), config.QueueIdentify, TypeIdentify, differentItem, maxRetry)
	if err != nil || !queued {
		t.Fatalf("different item enqueue: queued=%v err=%v", queued, err)
	}

	differentStage, err := p.Enqueue(context.Background(), config.QueueMetadata, TypeMetadata, work, maxRetry)
	if err != nil || !differentStage {
		t.Fatalf("different stage enqueue: queued=%v err=%v", differentStage, err)
	}

	tasks, err := inspector.ListPendingTasks(config.QueueIdentify, asynq.PageSize(10))
	if err != nil || len(tasks) != 2 {
		t.Fatalf("identify pending tasks = %d, err=%v", len(tasks), err)
	}
	var first *asynq.TaskInfo
	for _, task := range tasks {
		if task.Payload == nil {
			continue
		}
		var got models.Work
		if json.Unmarshal(task.Payload, &got) == nil && got.Item.Path == work.Item.Path {
			first = task
			break
		}
	}
	if first == nil {
		t.Fatal("original task not found")
	}
	if first.Headers[taskLockHeader] == "" {
		t.Fatalf("original task has no lock header: %#v", first.Headers)
	}
	wrapped := p.withTaskLog(config.QueueIdentify, func(context.Context, *asynq.Task) error { return nil })
	if err := wrapped(context.Background(), asynq.NewTaskWithHeaders(first.Type, first.Payload, first.Headers)); err != nil {
		t.Fatalf("complete task wrapper: %v", err)
	}
	if err := inspector.DeleteTask(config.QueueIdentify, first.ID); err != nil {
		t.Fatalf("remove completed task: %v", err)
	}
	queued, err = p.Enqueue(context.Background(), config.QueueIdentify, TypeIdentify, work, maxRetry)
	if err != nil || !queued {
		t.Fatalf("enqueue after completion: queued=%v err=%v", queued, err)
	}
}

func TestTaskSubjectFindsTheFileForEveryTaskType(t *testing.T) {
	cases := map[string]struct{ typ, payload, lib, path string }{
		"trickplay": {TypeTrickplay, `{"libraryId":"L","path":"/m/a.mkv","rootId":"r","relativePath":"a.mkv"}`, "L", "/m/a.mkv"},
		"themes":    {TypeThemes, `{"libraryId":"L","path":"/m/show","itemType":"series"}`, "L", "/m/show"},
		"work":      {TypeProbe, `{"item":{"libraryId":"L","type":"movie","path":"/m/b.mkv"}}`, "L", "/m/b.mkv"},
		"scan":      {TypeScan, `{"libraryId":"L"}`, "L", ""},
	}
	for name, c := range cases {
		lib, _, path := TaskSubject(c.typ, []byte(c.payload))
		if lib != c.lib || path != c.path {
			t.Errorf("%s: got %q %q, want %q %q", name, lib, path, c.lib, c.path)
		}
	}
}

func TestPathScanTaskLockUsesItsTargetPaths(t *testing.T) {
	first, err := json.Marshal(models.ScanRequest{LibraryID: "L", Paths: []string{"/media/a.mkv", "/media/b.mkv"}})
	if err != nil {
		t.Fatal(err)
	}
	reversed, err := json.Marshal(models.ScanRequest{LibraryID: "L", Paths: []string{"/media/b.mkv", "/media/a.mkv"}})
	if err != nil {
		t.Fatal(err)
	}
	other, err := json.Marshal(models.ScanRequest{LibraryID: "L", Paths: []string{"/media/c.mkv"}})
	if err != nil {
		t.Fatal(err)
	}
	firstKey := taskItemLockKey(TypeScan, first)
	if firstKey != taskItemLockKey(TypeScan, reversed) {
		t.Fatal("path-set lock changed with path order")
	}
	if firstKey == taskItemLockKey(TypeScan, other) {
		t.Fatal("different path sets shared a scan lock")
	}
}

func TestRemoveTaskDeletesOnlyRequestedPaths(t *testing.T) {
	root := t.TempDir()
	api := &fakeAPI{libs: []models.Library{{
		ID: "lib", Type: models.LibraryMovies,
		Folders: []models.Folder{{RootID: "root", AbsolutePath: root}},
	}}}
	p := &Pipeline{Client: api, Log: slog.New(slog.NewTextHandler(os.Stderr, nil))}
	targets := []models.PathRemoval{
		{Path: "/media/removed.mkv"},
		{Path: "/media/removed-show", Recursive: true},
	}
	payload, err := json.Marshal(models.PathChangeRequest{LibraryID: "lib", Removed: targets})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.handleChange(context.Background(), asynq.NewTask(TypeChange, payload)); err != nil {
		t.Fatal(err)
	}
	if len(api.removedTargets) != len(targets) || api.removedTargets[0] != targets[0] || api.removedTargets[1] != targets[1] {
		t.Fatalf("removed targets = %+v, want %+v", api.removedTargets, targets)
	}
}

func TestRemoveTaskLockUsesTargetPathsOrderIndependently(t *testing.T) {
	targets := []models.PathRemoval{{Path: "/media/a.mkv"}, {Path: "/media/show", Recursive: true}}
	first, err := json.Marshal(models.PathChangeRequest{LibraryID: "L", Removed: targets})
	if err != nil {
		t.Fatal(err)
	}
	targets[0], targets[1] = targets[1], targets[0]
	reversed, err := json.Marshal(models.PathChangeRequest{LibraryID: "L", Removed: targets})
	if err != nil {
		t.Fatal(err)
	}
	if taskItemLockKey(TypeChange, first) != taskItemLockKey(TypeChange, reversed) {
		t.Fatal("change lock changed with target order")
	}
}

func TestChangeTaskDeletesBeforeScanningReplacementPaths(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "Movie (2000).mkv")
	if err := os.WriteFile(path, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	lib := models.Library{ID: "lib", Type: models.LibraryMovies, Folders: []models.Folder{{RootID: "root", AbsolutePath: root}}}
	api := &fakeAPI{libs: []models.Library{}}
	api.libs = append(api.libs, lib)
	mr := miniredis.RunT(t)
	opt := asynq.RedisClientOpt{Addr: mr.Addr()}
	queue := asynq.NewClient(opt)
	defer queue.Close()
	p := New(api, images.NewStore(t.TempDir(), "ffmpeg", "test"), fakeProbe{}, progress.New(redis.NewClient(&redis.Options{Addr: mr.Addr()})), queue,
		slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
	payload, err := json.Marshal(models.PathChangeRequest{
		LibraryID: "lib",
		Paths:     []string{path},
		Removed:   []models.PathRemoval{{Path: path}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.handleChange(context.Background(), asynq.NewTask(TypeChange, payload)); err != nil {
		t.Fatal(err)
	}
	inspector := asynq.NewInspector(opt)
	defer inspector.Close()
	tasks, err := inspector.ListPendingTasks(config.QueueIdentify)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("identify tasks = %d, %v", len(tasks), err)
	}
	work, err := decodeWork(asynq.NewTask(TypeIdentify, tasks[0].Payload))
	if err != nil || work.Item.Path != path {
		t.Fatalf("replacement work = %+v, %v", work, err)
	}
	if len(api.removedTargets) != 1 || api.removedTargets[0].Path != path {
		t.Fatalf("removed targets = %+v", api.removedTargets)
	}
}

func TestPriorityRefreshQueuesManualIDsAheadAtEveryStage(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "movie.mkv")
	if err := os.WriteFile(path, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	lib := models.Library{ID: "lib", Type: models.LibraryMovies, Folders: []models.Folder{{RootID: "root", AbsolutePath: root}}}
	api := &fakeAPI{libs: []models.Library{lib}}
	mr := miniredis.RunT(t)
	opt := asynq.RedisClientOpt{Addr: mr.Addr()}
	queue := asynq.NewClient(opt)
	defer queue.Close()
	inspector := asynq.NewInspector(opt)
	defer inspector.Close()
	tracker := progress.New(redis.NewClient(&redis.Options{Addr: mr.Addr()}))
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	p := New(api, images.NewStore(t.TempDir(), "ffmpeg", "test"), fakeProbe{}, tracker, queue, logger)

	queued, err := p.StartRefresh(context.Background(), models.RefreshRequest{
		LibraryID: "lib", Path: path, ItemType: models.ItemMovie, ProviderIDs: map[string]string{"tmdb": "42"}, Priority: true,
	})
	if err != nil || !queued {
		t.Fatalf("start priority refresh: queued=%v err=%v", queued, err)
	}
	refreshTasks, err := inspector.ListPendingTasks(config.QueueRefresh+config.PriorityQueueSuffix, asynq.PageSize(10))
	if err != nil || len(refreshTasks) != 1 {
		t.Fatalf("priority refresh tasks = %d, err=%v", len(refreshTasks), err)
	}
	if err := p.handleRefresh(context.Background(), asynq.NewTask(TypeRefresh, refreshTasks[0].Payload)); err != nil {
		t.Fatalf("handle priority refresh: %v", err)
	}

	identifyTasks, err := inspector.ListPendingTasks(config.QueueIdentify+config.PriorityQueueSuffix, asynq.PageSize(10))
	if err != nil || len(identifyTasks) != 1 {
		t.Fatalf("priority identify tasks = %d, err=%v", len(identifyTasks), err)
	}
	work, err := decodeWork(asynq.NewTask(TypeIdentify, identifyTasks[0].Payload))
	if err != nil {
		t.Fatal(err)
	}
	if !work.Priority || work.Item.ProviderIDs["tmdb"] != "42" {
		t.Fatalf("priority work lost its settings: %+v", work)
	}
}
