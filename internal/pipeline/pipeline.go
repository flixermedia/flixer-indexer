// Package pipeline wires the indexing stages together as Asynq tasks:
// scan -> identify -> metadata -> images -> probe (which persists the item).
package pipeline

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"

	"github.com/flixermedia/flixer-indexer/internal/config"
	"github.com/flixermedia/flixer-indexer/internal/flixerclient"
	"github.com/flixermedia/flixer-indexer/internal/httpx"
	"github.com/flixermedia/flixer-indexer/internal/images"
	"github.com/flixermedia/flixer-indexer/internal/introdb"
	"github.com/flixermedia/flixer-indexer/internal/lyrics"
	"github.com/flixermedia/flixer-indexer/internal/models"
	"github.com/flixermedia/flixer-indexer/internal/probe"
	"github.com/flixermedia/flixer-indexer/internal/progress"
	"github.com/flixermedia/flixer-indexer/internal/providers/registry"
	"github.com/flixermedia/flixer-indexer/internal/tasklog"
	"github.com/flixermedia/flixer-indexer/internal/theintrodb"
	"github.com/flixermedia/flixer-indexer/internal/themes"
	"github.com/flixermedia/flixer-indexer/internal/trickplay"
)

// Task types, one per stage.
const (
	TypeScan         = "scan:library"
	TypeChange       = "change:paths"
	TypeIdentify     = "identify:item"
	TypeMetadata     = "metadata:fetch"
	TypeImages       = "images:fetch"
	TypeProbe        = "probe:item"
	TypeRefresh      = "refresh:item"
	TypeTrickplay    = "trickplay:item"
	TypeThemes       = "themes:item"
	TypeLyrics       = "lyrics:item"
	TypeIntroMovie   = "intro:movie"
	TypeIntroEpisode = "intro:episode"
)

const (
	maxRetry                     = 3
	uniqueFor                    = 30 * time.Minute
	taskLockTTL                  = 24 * time.Hour
	libraryTTL                   = 30 * time.Second
	providerRateLimitLogInterval = 10 * time.Minute
)

const taskLockHeader = "flixer-item-task-lock"

var errProviderDeferred = errors.New("provider rate limited; retry scheduled")

// Prober inspects media files; *probe.Prober is the production implementation.
type Prober interface {
	Probe(ctx context.Context, file string) (*probe.Result, error)
}

type IntroDBLookup interface {
	GetMedia(context.Context, models.IntroSyncCandidate) (map[string]models.IntroTimeRange, error)
}

// Pipeline holds everything the stage handlers need.
type Pipeline struct {
	Client          flixerclient.API
	IntroDB         IntroDBLookup
	IntroDBFallback IntroDBLookup
	Images          *images.Store
	Probe           Prober
	// Lyrics downloads missing .lrc files; nil keeps lyrics local-only.
	Lyrics *lyrics.Fetcher
	// LyricsDir is where downloaded lyrics are stored as <track id>.lrc.
	LyricsDir string
	Progress  *progress.Tracker
	Queue     *asynq.Client
	Inspector *asynq.Inspector
	TaskLocks redis.UniversalClient
	Log       *slog.Logger
	// TaskLogs adds Logger correlation to task records; nil disables it.
	TaskLogs         *tasklog.Store
	Trickplay        *trickplay.Generator
	TrickplayEnabled bool
	trickplayEnabled atomic.Bool
	// SubtitleDir stores subtitles for videos whose media folder is read-only.
	SubtitleDir string

	// Themes downloads ThemerrDB theme songs; nil disables them.
	Themes                 *themes.Fetcher
	themesEnabled          atomic.Bool
	introDBEnabled         atomic.Bool
	introDBFallbackEnabled atomic.Bool
	subtitleQuotaWarnAt    atomic.Int64
	introSyncWake          chan struct{}

	subs           atomic.Pointer[subtitleState]
	subtitleMisses sync.Map // video path -> time of the last fruitless search

	registry atomic.Pointer[registry.Registry]

	mu        sync.Mutex
	libs      map[string]models.Library
	libsFetch time.Time

	providerRateLimitMu     sync.Mutex
	providerRateLimitLogged map[string]time.Time
}

// New builds a pipeline. The provider registry must be set before work runs.
func New(client flixerclient.API, store *images.Store, prober Prober, tracker *progress.Tracker, queue *asynq.Client, log *slog.Logger) *Pipeline {
	p := &Pipeline{Client: client, IntroDB: theintrodb.New(""), IntroDBFallback: introdb.New(""), Images: store, Probe: prober, Progress: tracker, Queue: queue, Log: log, introSyncWake: make(chan struct{}, 1)}
	p.introDBEnabled.Store(true)
	return p
}

// SetRegistry swaps the provider set; running tasks keep the one they started with.
func (p *Pipeline) SetRegistry(r *registry.Registry) { p.registry.Store(r) }

func (p *Pipeline) SetTheIntroDBEnabled(enabled bool) {
	wasEnabled := p.introDBEnabled.Swap(enabled)
	if enabled && !wasEnabled {
		p.wakeIntroBackfill()
	}
}

func (p *Pipeline) SetIntroDBEnabled(enabled bool) {
	wasEnabled := p.introDBFallbackEnabled.Swap(enabled)
	if enabled && !wasEnabled {
		p.wakeIntroBackfill()
	}
}

func (p *Pipeline) introSyncEnabled() bool {
	return p.introDBEnabled.Load() || p.introDBFallbackEnabled.Load()
}

func (p *Pipeline) wakeIntroBackfill() {
	select {
	case p.introSyncWake <- struct{}{}:
	default:
	}
}

// SetLyricsEnabled switches lyric providers while preserving sidecar lyrics.
func (p *Pipeline) SetLyricsEnabled(lrclibEnabled, unisonEnabled bool, userAgent, appID, apiKey string) {
	if !lrclibEnabled && !unisonEnabled {
		p.Lyrics = nil
		return
	}
	if p.Lyrics == nil {
		p.Lyrics = lyrics.NewFetcher(userAgent)
	}
	p.Lyrics.SetCredentials(appID, apiKey)
	p.Lyrics.SetProviders(lrclibEnabled, unisonEnabled)
}

func (p *Pipeline) SetTrickplay(enabled bool, directory, ffmpeg string, interval, width int) {
	p.TrickplayEnabled = enabled
	p.trickplayEnabled.Store(enabled)
	p.Trickplay = &trickplay.Generator{Directory: directory, FFmpeg: ffmpeg, Interval: interval, Width: width, Prober: p.Probe}
}

// SetTrickplayEnabled toggles trickplay generation dynamically without restarting.
func (p *Pipeline) SetTrickplayEnabled(enabled bool) {
	p.trickplayEnabled.Store(enabled)
}

// IsTrickplayEnabled reports whether trickplay generation is currently enabled.
func (p *Pipeline) IsTrickplayEnabled() bool {
	return p.trickplayEnabled.Load()
}

// Registry returns the provider set currently in use, or nil before the first load.
func (p *Pipeline) Registry() *registry.Registry { return p.registry.Load() }

func (p *Pipeline) providers(lib models.Library) *registry.Registry {
	r := p.registry.Load()
	if r == nil {
		return nil
	}
	if len(lib.Providers) > 0 {
		return r.Restrict(lib.Providers)
	}
	return r
}

// Library returns a library by id, refreshing the cached list when it is stale
// or the id is unknown.
func (p *Pipeline) Library(ctx context.Context, id string) (models.Library, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if lib, ok := p.libs[id]; ok && time.Since(p.libsFetch) < libraryTTL {
		return lib, nil
	}
	list, err := p.Client.Libraries(ctx)
	if err != nil {
		if lib, ok := p.libs[id]; ok {
			return lib, nil
		}
		return models.Library{}, err
	}
	p.libs = make(map[string]models.Library, len(list))
	for _, l := range list {
		p.libs[l.ID] = l
	}
	p.libsFetch = time.Now()
	lib, ok := p.libs[id]
	if !ok {
		return lib, fmt.Errorf("library %s not found: %w", id, asynq.SkipRetry)
	}
	return lib, nil
}

// Libraries lists all libraries from flixer.
func (p *Pipeline) Libraries(ctx context.Context) ([]models.Library, error) {
	return p.Client.Libraries(ctx)
}

func queueTimeout(queue string) time.Duration {
	switch queue {
	case config.QueueScan:
		return 12 * time.Hour
	case config.QueueProbe:
		return 3 * time.Minute
	case config.QueueTrickplay:
		return 3 * time.Hour
	case config.QueueThemes:
		return 15 * time.Minute
	case config.QueueLyrics:
		return 3 * time.Minute
	default:
		return 5 * time.Minute
	}
}

// Enqueue adds a task. It reports false when an identical task is already queued.
func (p *Pipeline) Enqueue(ctx context.Context, queue, typ string, payload any, retries int) (bool, error) {
	if work, ok := payload.(models.Work); ok && work.Priority {
		if priorityQueue, supported := config.PriorityQueue(queue); supported {
			queue = priorityQueue
		}
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return false, err
	}
	lockKey := taskItemLockKey(typ, data)
	locked := false
	lockToken := ""
	if lockKey != "" && p.TaskLocks != nil {
		lockToken, err = newTaskLockToken()
		if err != nil {
			return false, fmt.Errorf("create %s task lock token: %w", typ, err)
		}
		locked, err = p.TaskLocks.SetNX(ctx, lockKey, lockToken, taskLockTTL).Result()
		if err != nil {
			return false, fmt.Errorf("deduplicate %s task: %w", typ, err)
		}
		if !locked {
			p.markDeduplicatedProgress(ctx, typ, payload)
			return false, nil
		}
	}
	headers := map[string]string(nil)
	if lockToken != "" {
		headers = map[string]string{taskLockHeader: lockToken}
	}
	_, err = p.Queue.EnqueueContext(ctx, asynq.NewTaskWithHeaders(typ, data, headers),
		asynq.Queue(queue), asynq.MaxRetry(retries), asynq.Unique(uniqueFor),
		asynq.Timeout(queueTimeout(queue)), asynq.Retention(2*time.Hour))
	if errors.Is(err, asynq.ErrDuplicateTask) || errors.Is(err, asynq.ErrTaskIDConflict) {
		p.releaseTaskLock(lockKey, lockToken)
		p.markDeduplicatedProgress(ctx, typ, payload)
		return false, nil
	}
	if err != nil {
		p.releaseTaskLock(lockKey, lockToken)
	}
	return err == nil, err
}

func (p *Pipeline) markDeduplicatedProgress(ctx context.Context, typ string, payload any) {
	if p.Progress == nil {
		return
	}
	work, ok := payload.(models.Work)
	if !ok || work.Untracked || work.ScanID == "" || work.Item.LibraryID == "" || work.Item.Path == "" {
		return
	}
	if typ != TypeIdentify && typ != TypeMetadata && typ != TypeImages && typ != TypeProbe {
		return
	}
	_ = p.Progress.Done(ctx, work.Item.LibraryID, work.ScanID, progressItemID(work.Item.Type, work.Item.Path))
}

func newTaskLockToken() (string, error) {
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(token[:]), nil
}

func taskItemLockKey(typ string, payload []byte) string {
	libraryID, itemType, path := TaskSubject(typ, payload)
	if typ == TypeScan {
		var request models.ScanRequest
		if json.Unmarshal(payload, &request) == nil {
			libraryID, itemType, path = request.LibraryID, "scan", scanScopeKey(request)
		}
	}
	if typ == TypeChange {
		var request models.PathChangeRequest
		if json.Unmarshal(payload, &request) == nil {
			libraryID = request.LibraryID
			targets := make([]string, 0, len(request.Paths)+len(request.Removed))
			for _, target := range request.Paths {
				targets = append(targets, "path:"+filepath.Clean(target))
			}
			for _, target := range request.Removed {
				targets = append(targets, fmt.Sprintf("remove:%s:%t", filepath.Clean(target.Path), target.Recursive))
			}
			if len(targets) > 0 {
				sort.Strings(targets)
				itemType, path = "change", strings.Join(targets, "\x00")
			}
		}
	}
	if typ == TypeIntroMovie || typ == TypeIntroEpisode {
		var candidate models.IntroSyncCandidate
		if json.Unmarshal(payload, &candidate) == nil {
			libraryID, itemType, path = "intro", candidate.Type, candidate.ID
		}
	}
	if libraryID == "" || path == "" {
		return ""
	}
	if libraryID != "intro" {
		path = filepath.Clean(path)
	}
	sum := sha256.Sum256([]byte(typ + "\x00" + libraryID + "\x00" + itemType + "\x00" + path))
	return "flixer:indexer:item-task:" + hex.EncodeToString(sum[:])
}

func progressItemID(itemType, path string) string {
	sum := sha256.Sum256([]byte(itemType + "\x00" + filepath.Clean(path)))
	return hex.EncodeToString(sum[:])
}

func (p *Pipeline) releaseTaskLock(key, token string) {
	if key == "" || token == "" || p.TaskLocks == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	const compareAndDelete = `if redis.call("GET", KEYS[1]) == ARGV[1] then return redis.call("DEL", KEYS[1]) else return 0 end`
	if err := p.TaskLocks.Eval(ctx, compareAndDelete, []string{key}, token).Err(); err != nil {
		p.Log.Warn("could not release item task lock", "key", key, "error", err)
	}
}

func (p *Pipeline) releaseFinishedTaskLock(ctx context.Context, task *asynq.Task, taskErr error) {
	retried, hasRetryCount := asynq.GetRetryCount(ctx)
	limit, hasMaxRetry := asynq.GetMaxRetry(ctx)
	if taskErr == nil || errors.Is(taskErr, asynq.SkipRetry) || (hasRetryCount && hasMaxRetry && retried >= limit) {
		p.releaseTaskLock(taskItemLockKey(task.Type(), task.Payload()), task.Headers()[taskLockHeader])
	}
}

// ForceReleaseTaskLock removes any deduplication lock for a task that was cancelled or deleted externally.
func (p *Pipeline) ForceReleaseTaskLock(typ string, payload []byte) {
	if p == nil || p.TaskLocks == nil {
		return
	}
	key := taskItemLockKey(typ, payload)
	if key == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := p.TaskLocks.Del(ctx, key).Err(); err != nil {
		p.Log.Warn("could not clear item task lock", "key", key, "error", err)
	}
}

func scanScopeKey(req models.ScanRequest) string {
	var scope string
	if len(req.Paths) == 0 {
		scope = "library"
	} else {
		paths := make([]string, len(req.Paths))
		for i, target := range req.Paths {
			paths[i] = filepath.Clean(target)
		}
		sort.Strings(paths)
		scope = "paths:" + strings.Join(paths, "\x00")
	}
	jobs := append([]string(nil), req.Jobs...)
	sort.Strings(jobs)
	return fmt.Sprintf("%s|%t|%s", scope, req.TrickplayOnly, strings.Join(jobs, ","))
}

func (p *Pipeline) hasQueuedScan(req models.ScanRequest) bool {
	if p.Inspector == nil {
		return false
	}
	target := scanScopeKey(req)
	listers := []func(string, ...asynq.ListOption) ([]*asynq.TaskInfo, error){
		p.Inspector.ListActiveTasks,
		p.Inspector.ListPendingTasks,
		p.Inspector.ListScheduledTasks,
		p.Inspector.ListRetryTasks,
	}
	for _, listFn := range listers {
		tasks, err := listFn(config.QueueScan, asynq.PageSize(500))
		if err != nil {
			continue
		}
		for _, task := range tasks {
			if task.Type != TypeScan {
				continue
			}
			var existing models.ScanRequest
			if json.Unmarshal(task.Payload, &existing) != nil {
				continue
			}
			if existing.LibraryID == req.LibraryID && scanScopeKey(existing) == target {
				return true
			}
		}
	}
	return false
}

func (p *Pipeline) hasQueuedIntroTask(queue, taskType, itemID string) bool {
	if p.Inspector == nil || itemID == "" {
		return false
	}
	listers := []func(string, ...asynq.ListOption) ([]*asynq.TaskInfo, error){
		p.Inspector.ListActiveTasks,
		p.Inspector.ListPendingTasks,
		p.Inspector.ListScheduledTasks,
		p.Inspector.ListRetryTasks,
	}
	for _, listFn := range listers {
		tasks, err := listFn(queue, asynq.PageSize(1000))
		if err != nil {
			continue
		}
		for _, task := range tasks {
			if task.Type != taskType {
				continue
			}
			var existing models.IntroSyncCandidate
			if json.Unmarshal(task.Payload, &existing) != nil {
				continue
			}
			if existing.ID == itemID {
				return true
			}
		}
	}
	return false
}

// StartScan queues a scan of one library.
func (p *Pipeline) StartScan(ctx context.Context, req models.ScanRequest) (bool, error) {
	if !req.Force && len(req.Paths) == 0 && !req.TrickplayOnly && len(req.Jobs) == 0 && p.Progress != nil {
		if cur, err := p.Progress.Get(ctx, req.LibraryID); err == nil && cur != nil {
			if (cur.State == progress.StateScanning || cur.State == progress.StateIndexing) && cur.Discovered > cur.Done+cur.Failed {
				return false, nil
			}
		}
	}
	if p.hasQueuedScan(req) {
		return false, nil
	}
	return p.Enqueue(ctx, config.QueueScan, TypeScan, req, 0)
}

// StartChange queues deletion and indexing for one batch of filesystem changes.
func (p *Pipeline) StartChange(ctx context.Context, req models.PathChangeRequest) (bool, error) {
	return p.Enqueue(ctx, config.QueueScan, TypeChange, req, maxRetry)
}

// StartRefresh queues a forced re-index of one item.
func (p *Pipeline) StartRefresh(ctx context.Context, req models.RefreshRequest) (bool, error) {
	queue := config.QueueRefresh
	if req.Priority {
		if priorityQueue, supported := config.PriorityQueue(queue); supported {
			queue = priorityQueue
		}
	}
	return p.Enqueue(ctx, queue, TypeRefresh, req, maxRetry)
}

// logger returns the logger for work running under ctx; inside a task it also records into that task's log.
func (p *Pipeline) logger(ctx context.Context) *slog.Logger {
	return tasklog.Logger(ctx, p.TaskLogs, p.Log)
}

// withTaskLog records the start and outcome of every attempt in the task's log.
func (p *Pipeline) withTaskLog(queue string, h asynq.HandlerFunc) asynq.HandlerFunc {
	return func(ctx context.Context, t *asynq.Task) error {
		id, ok := asynq.GetTaskID(ctx)
		if !ok || p.TaskLogs == nil {
			err := p.deferProviderRateLimit(h(ctx, t))
			p.releaseFinishedTaskLock(ctx, t, err)
			return err
		}
		taskQueue := queue
		if priorityQueue, supported := config.PriorityQueue(queue); supported && isPriorityTask(t) {
			taskQueue = priorityQueue
		}
		ctx = tasklog.WithTask(ctx, taskQueue, id)
		retried, _ := asynq.GetRetryCount(ctx)
		lib, _, path := TaskSubject(t.Type(), t.Payload())
		args := []any{"type", t.Type(), "attempt", retried + 1}
		if path != "" {
			args = append(args, "path", path)
		}
		if lib != "" {
			if l, err := p.Library(ctx, lib); err == nil && l.Name != "" {
				args = append(args, "library", l.Name)
			}
		}
		p.logger(ctx).Info("attempt started", args...)
		err := p.deferProviderRateLimit(h(ctx, t))
		p.releaseFinishedTaskLock(ctx, t, err)
		if err != nil {
			if !errors.Is(err, errProviderDeferred) {
				p.logger(ctx).Error("attempt failed", "error", err)
			}
		} else {
			p.logger(ctx).Info("attempt finished")
		}
		return err
	}
}

func (p *Pipeline) deferProviderRateLimit(err error) error {
	var limited *httpx.RateLimitError
	if !errors.As(err, &limited) {
		return err
	}
	delay := limited.RetryAfter
	if delay <= 0 {
		delay = time.Minute
	}

	now := time.Now()
	p.providerRateLimitMu.Lock()
	if p.providerRateLimitLogged == nil {
		p.providerRateLimitLogged = make(map[string]time.Time)
	}
	last, logged := p.providerRateLimitLogged[limited.Provider]
	if !logged || now.Sub(last) >= providerRateLimitLogInterval {
		p.providerRateLimitLogged[limited.Provider] = now
		logged = false
	} else {
		logged = true
	}
	p.providerRateLimitMu.Unlock()

	if !logged {
		p.Log.Warn("metadata provider rate limited; lookups temporarily deferred", "provider", limited.Provider, "retry_after", delay)
	}
	return retryAfter(errProviderDeferred, delay)
}

func isPriorityTask(task *asynq.Task) bool {
	if task.Type() == TypeRefresh {
		var req models.RefreshRequest
		return json.Unmarshal(task.Payload(), &req) == nil && req.Priority
	}
	var work models.Work
	return json.Unmarshal(task.Payload(), &work) == nil && work.Priority
}

// Handlers maps each worker queue to the handler for its task type.
func (p *Pipeline) Handlers() map[string]map[string]asynq.HandlerFunc {
	handlers := p.handlers()
	for queue, byType := range handlers {
		for typ, h := range byType {
			byType[typ] = p.withTaskLog(queue, h)
		}
	}
	return handlers
}

func (p *Pipeline) handlers() map[string]map[string]asynq.HandlerFunc {
	return map[string]map[string]asynq.HandlerFunc{
		config.QueueScan:          {TypeScan: p.handleScan, TypeChange: p.handleChange},
		config.QueueIdentify:      {TypeIdentify: p.handleIdentify},
		config.QueueMetadata:      {TypeMetadata: p.handleMetadata},
		config.QueueImages:        {TypeImages: p.handleImages},
		config.QueueProbe:         {TypeProbe: p.handleProbe},
		config.QueueRefresh:       {TypeRefresh: p.handleRefresh},
		config.QueueTrickplay:     {TypeTrickplay: p.handleTrickplay},
		config.QueueThemes:        {TypeThemes: p.handleThemes},
		config.QueueLyrics:        {TypeLyrics: p.handleLyrics},
		config.QueueIntroMovies:   {TypeIntroMovie: p.handleIntroMovie},
		config.QueueIntroEpisodes: {TypeIntroEpisode: p.handleIntroEpisode},
	}
}

// OnError is the Asynq error handler. When a task has used up its retries the
// item counts as failed in its scan's progress.
func (p *Pipeline) OnError(ctx context.Context, task *asynq.Task, err error) {
	if errors.Is(err, errIntroDeferred) || errors.Is(err, errProviderDeferred) {
		return
	}
	retried, _ := asynq.GetRetryCount(ctx)
	limit, _ := asynq.GetMaxRetry(ctx)
	terminal := retried >= limit || errors.Is(err, asynq.SkipRetry)
	level := slog.LevelWarn
	if terminal {
		level = slog.LevelError
	}
	p.Log.Log(ctx, level, "task failed", "type", task.Type(), "retry", retried, "terminal", terminal, "error", err)
	if errors.Is(err, os.ErrPermission) {
		_, _, path := TaskSubject(task.Type(), task.Payload())
		p.ReportPermissionError(ctx, task.Type(), path, err)
	}
	if !terminal || task.Type() == TypeScan || task.Type() == TypeRefresh || task.Type() == TypeLyrics {
		return
	}
	if task.Type() == TypeTrickplay {
		var trickplayTask trickplay.Task
		if json.Unmarshal(task.Payload(), &trickplayTask) == nil && trickplayTask.TrackProgress {
			if progressErr := p.Progress.Failed(context.WithoutCancel(ctx), trickplayTask.LibraryID, trickplayTask.ScanID, progressItemID("trickplay", trickplayTask.Path)); progressErr != nil {
				p.Log.Error("could not record task failure", "error", progressErr)
			}
		}
		return
	}
	var w models.Work
	if (task.Type() == TypeIdentify || task.Type() == TypeMetadata || task.Type() == TypeImages || task.Type() == TypeProbe) &&
		json.Unmarshal(task.Payload(), &w) == nil && !w.Untracked {
		if progressErr := p.Progress.Failed(context.WithoutCancel(ctx), w.Item.LibraryID, w.ScanID, progressItemID(w.Item.Type, w.Item.Path)); progressErr != nil {
			p.Log.Error("could not record task failure", "error", progressErr)
		}
	}
}

// ReportPermissionError forwards filesystem permission failures to flixer so admins are notified.
func (p *Pipeline) ReportPermissionError(ctx context.Context, operation, path string, err error) {
	if p.Client == nil || err == nil || !errors.Is(err, os.ErrPermission) {
		return
	}
	reportCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if reportErr := p.Client.ReportPermissionError(reportCtx, flixerclient.PermissionErrorReport{
		Source:    "flixer-indexer",
		Operation: operation,
		Path:      path,
		Message:   err.Error(),
	}); reportErr != nil {
		p.Log.Warn("could not report permission error to flixer", "operation", operation, "path", path, "error", reportErr)
	}
}

// TaskSubject says which library and media file a queued task works on.
func TaskSubject(typ string, payload []byte) (libraryID, itemType, path string) {
	switch typ {
	case TypeScan:
		var req models.ScanRequest
		if json.Unmarshal(payload, &req) == nil {
			libraryID = req.LibraryID
		}
	case TypeChange:
		var req models.PathChangeRequest
		if json.Unmarshal(payload, &req) == nil {
			libraryID = req.LibraryID
			if len(req.Paths) > 0 {
				path = req.Paths[0]
				itemType = "change"
			} else if len(req.Removed) > 0 {
				path = req.Removed[0].Path
				itemType = "removal"
			}
		}
	case TypeRefresh:
		var req models.RefreshRequest
		if json.Unmarshal(payload, &req) == nil {
			libraryID, itemType, path = req.LibraryID, req.ItemType, req.Path
		}
	case TypeTrickplay, TypeThemes, TypeLyrics:
		var task struct {
			LibraryID string `json:"libraryId"`
			ItemType  string `json:"itemType"`
			Path      string `json:"path"`
		}
		if json.Unmarshal(payload, &task) == nil {
			libraryID, itemType, path = task.LibraryID, task.ItemType, task.Path
		}
	default:
		var w models.Work
		if json.Unmarshal(payload, &w) == nil {
			libraryID, itemType, path = w.Item.LibraryID, w.Item.Type, w.Item.Path
		}
	}
	return libraryID, itemType, path
}

func decodeWork(t *asynq.Task) (models.Work, error) {
	var w models.Work
	if err := json.Unmarshal(t.Payload(), &w); err != nil {
		return w, fmt.Errorf("bad payload: %w", asynq.SkipRetry)
	}
	return w, nil
}
