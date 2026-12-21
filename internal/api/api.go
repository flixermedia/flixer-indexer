// Package api exposes the indexer's internal HTTP API. Everything except
// /health requires a request signed with the shared secret.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"

	"github.com/flixermedia/flixer-indexer/internal/auth"
	"github.com/flixermedia/flixer-indexer/internal/bios"
	"github.com/flixermedia/flixer-indexer/internal/config"
	"github.com/flixermedia/flixer-indexer/internal/models"
	"github.com/flixermedia/flixer-indexer/internal/pipeline"
	"github.com/flixermedia/flixer-indexer/internal/progress"
	"github.com/flixermedia/flixer-indexer/internal/settings"
)

const maxBody = 1 << 20

// Server serves the internal API.
type Server struct {
	Secret    []byte
	Pipeline  *pipeline.Pipeline
	Inspector *asynq.Inspector
	Progress  *progress.Tracker
	Redis     redis.UniversalClient
	// Pool and Reloader are nil when this process only serves the API.
	Pool     *pipeline.Pool
	Reloader *settings.Reloader
	Log      *slog.Logger
	Now      func() time.Time
	// CachePath is the root of media caches; cached images there may be served.
	CachePath string
	// Bios looks up people's biographies; a default client is used when unset.
	Bios *bios.Client
}

// Handler returns the routed, authenticated handler.
func (s *Server) Handler() http.Handler {
	if s.Now == nil {
		s.Now = time.Now
	}
	if s.Bios == nil {
		s.Bios = bios.New("flixer-indexer")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("GET /health", s.health)

	signed := http.NewServeMux()
	signed.HandleFunc("POST /api/v1/library/scans", s.scan)
	signed.HandleFunc("POST /api/v1/library/refresh", s.refresh)
	signed.HandleFunc("POST /api/v1/library/nfo", s.writeNFO)
	signed.HandleFunc("GET /api/v1/library/scans", s.scans)
	signed.HandleFunc("GET /api/v1/library/stats", s.stats)
	signed.HandleFunc("GET /api/v1/tasks", s.tasks)
	signed.HandleFunc("DELETE /api/v1/tasks/{queue}/{id}", s.cancelTask)
	signed.HandleFunc("POST /api/v1/tasks/{queue}/{id}/retry", s.retryTask)
	signed.HandleFunc("DELETE /api/v1/queues/{queue}/active", s.cancelActive)
	signed.HandleFunc("DELETE /api/v1/library/{id}/tasks", s.cancelLibraryTasks)
	signed.HandleFunc("DELETE /api/v1/queues/{queue}/failed", s.clearFailed)
	signed.HandleFunc("POST /api/v1/queues/{queue}/pause", s.pause(true))
	signed.HandleFunc("POST /api/v1/queues/{queue}/resume", s.pause(false))
	signed.HandleFunc("GET /api/v1/queues/concurrency", s.getConcurrency)
	signed.HandleFunc("PUT /api/v1/queues/concurrency", s.setConcurrency)
	signed.HandleFunc("POST /api/v1/media/images", s.image)
	signed.HandleFunc("POST /api/v1/media/themes", s.theme)
	signed.HandleFunc("POST /api/v1/media/themes/exists", s.themeExists)
	signed.HandleFunc("POST /api/v1/media/themes/check", s.checkThemes)
	signed.HandleFunc("POST /api/v1/media/themes/queue", s.queueThemes)
	signed.HandleFunc("POST /api/v1/media/intros/queue", s.queueIntroSegments)
	signed.HandleFunc("POST /api/v1/people/images", s.personImage)
	signed.HandleFunc("GET /api/v1/people/{id}/image", s.getPersonImage)
	signed.HandleFunc("PUT /api/v1/people/{id}/image", s.putPersonImage)
	signed.HandleFunc("DELETE /api/v1/people/{id}/image", s.deletePersonImage)
	signed.HandleFunc("POST /api/v1/people/bio", s.personBio)
	signed.HandleFunc("GET /api/v1/subtitles", s.subtitleList)
	signed.HandleFunc("POST /api/v1/subtitles/search", s.subtitleSearch)
	signed.HandleFunc("POST /api/v1/subtitles/download", s.subtitleDownload)
	signed.HandleFunc("DELETE /api/v1/subtitles", s.subtitleDelete)
	signed.HandleFunc("POST /api/v1/settings/reload", s.reload)
	signed.HandleFunc("GET /api/v1/plugins", s.plugins)
	signed.HandleFunc("POST /api/v1/plugins/invoke", s.invokePlugin)
	mux.Handle("/api/v1/", s.authenticate(signed))
	return mux
}

func (s *Server) plugins(w http.ResponseWriter, _ *http.Request) {
	if s.Reloader == nil {
		writeJSON(w, http.StatusOK, map[string]any{"plugins": []models.PluginRuntimeStatus{}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"plugins": s.Reloader.PluginStatuses()})
}

func (s *Server) invokePlugin(w http.ResponseWriter, r *http.Request) {
	if s.Reloader == nil {
		writeError(w, http.StatusServiceUnavailable, "plugin runtime is unavailable")
		return
	}
	var request struct {
		PluginID string          `json:"pluginId"`
		Target   string          `json:"target,omitempty"`
		Input    json.RawMessage `json:"input"`
	}
	if !decode(w, r, &request) {
		return
	}
	if request.PluginID == "" || len(request.Input) == 0 || !json.Valid(request.Input) {
		writeError(w, http.StatusBadRequest, "pluginId and a valid JSON input are required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if request.Target == "" {
		request.Target = "flixer"
	}
	output, err := s.Reloader.InvokePluginTarget(ctx, request.PluginID, request.Target, request.Input)
	if err != nil {
		s.Log.Warn("backend plugin invocation failed", "plugin", request.PluginID, "error", err)
		writeError(w, http.StatusBadGateway, "plugin invocation failed")
		return
	}
	if message := checkPluginResponse(output); message != "" {
		writeError(w, http.StatusBadGateway, message)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(output)
}

// checkPluginResponse returns why a module's output is unusable, or "" when it is a final result or a request for host calls.
func checkPluginResponse(output []byte) string {
	var response map[string]json.RawMessage
	if !json.Valid(output) || json.Unmarshal(output, &response) != nil || response == nil {
		return "plugin returned an invalid response"
	}
	_, hasResult := response["result"]
	_, hasHostCalls := response["hostCalls"]
	if !hasResult && !hasHostCalls {
		return "plugin response is missing its result"
	}
	return ""
}

type ctxKey struct{}

func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit := int64(maxBody)
		if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/internal/people/image/") {
			limit = maxPersonPhoto
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
		if err != nil {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		if err := auth.Verify(s.Secret, r, raw, s.Now()); err != nil {
			s.Log.Warn("rejected request", "path", r.URL.Path, "error", err)
			writeError(w, http.StatusUnauthorized, "invalid signature")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, raw)))
	})
}

func body(r *http.Request) []byte {
	b, _ := r.Context().Value(ctxKey{}).([]byte)
	return b
}

func decode(w http.ResponseWriter, r *http.Request, into any) bool {
	if err := json.Unmarshal(body(r), into); err != nil {
		writeError(w, http.StatusBadRequest, "request body must be valid JSON")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	writeRawJSON(w, status, map[string]any{"data": v})
}

func writeRawJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	code := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(msg), " ", "_"))
	writeRawJSON(w, status, map[string]any{
		"error": map[string]any{
			"code":    code,
			"message": msg,
			"details": nil,
		},
	})
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.Redis.Ping(ctx).Err(); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "unavailable", "redis": false, "version": appVersion()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "redis": true, "version": appVersion()})
}

func (s *Server) scan(w http.ResponseWriter, r *http.Request) {
	var req models.ScanRequest
	if !decode(w, r, &req) {
		return
	}
	if req.LibraryID == "" {
		writeError(w, http.StatusBadRequest, "libraryId is required")
		return
	}
	seenJobs := make(map[string]bool, len(req.Jobs))
	for _, job := range req.Jobs {
		if job != "images" && job != "descriptions" && job != "fileData" && job != "lyrics" && job != "hashes" {
			writeError(w, http.StatusBadRequest, "unsupported scan job")
			return
		}
		if seenJobs[job] {
			writeError(w, http.StatusBadRequest, "duplicate scan job")
			return
		}
		seenJobs[job] = true
	}
	if len(req.Jobs) > 0 && req.TrickplayOnly {
		writeError(w, http.StatusBadRequest, "trickplayOnly cannot be combined with scan jobs")
		return
	}
	if _, err := s.Pipeline.Library(r.Context(), req.LibraryID); err != nil {
		writeError(w, http.StatusNotFound, "library not found")
		return
	}
	queued, err := s.Pipeline.StartScan(r.Context(), req)
	if err != nil {
		s.Log.Error("enqueue scan failed", "error", err)
		writeError(w, http.StatusInternalServerError, "could not queue scan")
		return
	}
	status := http.StatusAccepted
	if !queued {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{"libraryId": req.LibraryID, "queued": queued, "alreadyQueued": !queued})
}

func (s *Server) refresh(w http.ResponseWriter, r *http.Request) {
	var req models.RefreshRequest
	if !decode(w, r, &req) {
		return
	}
	valid := []string{models.ItemMovie, models.ItemSeries, models.ItemSeason, models.ItemEpisode, models.ItemAlbum, models.ItemTrack, models.ItemVideo}
	if req.LibraryID == "" || req.Path == "" || !slices.Contains(valid, req.ItemType) {
		writeError(w, http.StatusBadRequest, "libraryId, path and a valid itemType are required")
		return
	}
	if _, err := s.Pipeline.Library(r.Context(), req.LibraryID); err != nil {
		writeError(w, http.StatusNotFound, "library not found")
		return
	}
	queued, err := s.Pipeline.StartRefresh(r.Context(), req)
	if err != nil {
		s.Log.Error("enqueue refresh failed", "error", err)
		writeError(w, http.StatusInternalServerError, "could not queue refresh")
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"queued": queued, "alreadyQueued": !queued})
}

func (s *Server) scans(w http.ResponseWriter, r *http.Request) {
	list, err := s.Progress.All(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read scans")
		return
	}
	if list == nil {
		list = []progress.Scan{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"scans": list})
}

type queueStats struct {
	Queue     string `json:"queue"`
	Pending   int    `json:"pending"`
	Active    int    `json:"active"`
	Scheduled int    `json:"scheduled"`
	Retry     int    `json:"retry"`
	Archived  int    `json:"archived"`
	Completed int    `json:"completed"`
	Processed int    `json:"processed"`
	Failed    int    `json:"failed"`
	Paused    bool   `json:"paused"`
	LatencyMs int64  `json:"latencyMs"`
}

func (s *Server) stats(w http.ResponseWriter, r *http.Request) {
	queues := make([]queueStats, 0, len(config.WorkerQueues))
	for _, q := range config.WorkerQueues {
		stats := queueStats{Queue: q}
		for _, physicalQueue := range config.QueueGroup(q) {
			info, err := s.Inspector.GetQueueInfo(physicalQueue)
			if err != nil {
				// A queue that has never held a task does not exist in Redis yet.
				continue
			}
			stats.Pending += info.Pending
			stats.Active += info.Active
			stats.Scheduled += info.Scheduled
			stats.Retry += info.Retry
			stats.Archived += info.Archived
			stats.Completed += info.Completed
			stats.Processed += info.Processed
			stats.Failed += info.Failed
			stats.Paused = stats.Paused || info.Paused
			if info.Latency.Milliseconds() > stats.LatencyMs {
				stats.LatencyMs = info.Latency.Milliseconds()
			}
		}
		queues = append(queues, stats)
	}
	scans, _ := s.Progress.All(r.Context())
	if scans == nil {
		scans = []progress.Scan{}
	}
	out := map[string]any{"queues": queues, "scans": scans}
	if reg := s.Pipeline.Registry(); reg != nil {
		out["providers"] = reg.Stats()
		out["enabledProviders"] = reg.Names()
	}
	if s.Pool != nil {
		out["concurrency"] = s.Pool.Concurrency()
	}
	writeJSON(w, http.StatusOK, out)
}

type taskView struct {
	ID          string `json:"id"`
	Queue       string `json:"queue"`
	Type        string `json:"type"`
	State       string `json:"state"`
	Retried     int    `json:"retried"`
	MaxRetry    int    `json:"maxRetry"`
	LastError   string `json:"lastError,omitempty"`
	LastFailed  string `json:"lastFailedAt,omitempty"`
	LibraryID   string `json:"libraryId,omitempty"`
	ItemType    string `json:"itemType,omitempty"`
	Path        string `json:"path,omitempty"`
	LibraryName string `json:"libraryName,omitempty"`
}

func view(info *asynq.TaskInfo) taskView {
	v := taskView{
		ID: info.ID, Queue: info.Queue, Type: info.Type, State: info.State.String(),
		Retried: info.Retried, MaxRetry: info.MaxRetry, LastError: info.LastErr,
	}
	if !info.LastFailedAt.IsZero() {
		v.LastFailed = info.LastFailedAt.UTC().Format(time.RFC3339)
	}
	v.LibraryID, v.ItemType, v.Path = pipeline.TaskSubject(info.Type, info.Payload)
	return v
}

func (s *Server) tasks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	queue := q.Get("queue")
	if !slices.Contains(config.Queues, queue) {
		writeError(w, http.StatusBadRequest, "queue must be one of "+strings.Join(config.Queues, ", "))
		return
	}
	state := q.Get("state")
	if state == "" {
		state = "pending"
	}
	page, _ := strconv.Atoi(q.Get("page"))
	size, _ := strconv.Atoi(q.Get("size"))
	if page < 1 {
		page = 1
	}
	if size < 1 || size > 200 {
		size = 50
	}
	opts := []asynq.ListOption{asynq.Page(page), asynq.PageSize(size)}

	var list []*asynq.TaskInfo
	var err error
	switch state {
	case "pending":
		list, err = s.Inspector.ListPendingTasks(queue, opts...)
	case "active":
		list, err = s.Inspector.ListActiveTasks(queue, opts...)
	case "scheduled":
		list, err = s.Inspector.ListScheduledTasks(queue, opts...)
	case "retry":
		list, err = s.Inspector.ListRetryTasks(queue, opts...)
	case "archived":
		list, err = s.Inspector.ListArchivedTasks(queue, opts...)
	case "completed":
		list, err = s.Inspector.ListCompletedTasks(queue, opts...)
	default:
		writeError(w, http.StatusBadRequest, "state must be pending, active, scheduled, retry, archived or completed")
		return
	}
	if err != nil {
		if errors.Is(err, asynq.ErrQueueNotFound) {
			list = nil
		} else {
			writeError(w, http.StatusInternalServerError, "could not list tasks")
			return
		}
	}
	out := make([]taskView, 0, len(list))
	for _, t := range list {
		v := view(t)
		if v.LibraryID != "" && s.Pipeline != nil {
			if lib, err := s.Pipeline.Library(r.Context(), v.LibraryID); err == nil {
				v.LibraryName = lib.Name
			}
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"queue": queue, "state": state, "page": page, "tasks": out})
}

func (s *Server) cancelTask(w http.ResponseWriter, r *http.Request) {
	queue, id := r.PathValue("queue"), r.PathValue("id")
	info, err := s.Inspector.GetTaskInfo(queue, id)
	if err != nil {
		writeError(w, http.StatusNotFound, "task not found")
		return
	}
	if info.State == asynq.TaskStateActive {
		err = s.Inspector.CancelProcessing(id)
	} else {
		err = s.Inspector.DeleteTask(queue, id)
		if err == nil && s.Pipeline != nil {
			s.Pipeline.ForceReleaseTaskLock(info.Type, info.Payload)
		}
	}
	if err != nil {
		writeError(w, http.StatusConflict, "task could not be cancelled")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cancelled": id})
}

func (s *Server) retryTask(w http.ResponseWriter, r *http.Request) {
	queue, id := r.PathValue("queue"), r.PathValue("id")
	if err := s.Inspector.RunTask(queue, id); err != nil {
		if errors.Is(err, asynq.ErrTaskNotFound) || errors.Is(err, asynq.ErrQueueNotFound) {
			writeError(w, http.StatusNotFound, "task not found")
			return
		}
		writeError(w, http.StatusConflict, "only archived, scheduled or retrying tasks can be retried")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"retrying": id})
}

// cancelLibraryTasks cancels running tasks and deletes waiting ones that belong to a library.
// Running tasks go first so a scan can't keep queueing work while the rest is removed.
func (s *Server) cancelLibraryTasks(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "library id is required")
		return
	}
	lists := []struct {
		list   func(string, ...asynq.ListOption) ([]*asynq.TaskInfo, error)
		active bool
	}{
		{s.Inspector.ListActiveTasks, true},
		{s.Inspector.ListPendingTasks, false},
		{s.Inspector.ListScheduledTasks, false},
		{s.Inspector.ListRetryTasks, false},
	}
	cancelled := 0
	for _, queue := range config.Queues {
		for _, l := range lists {
			tasks, err := l.list(queue, asynq.PageSize(100000))
			if err != nil {
				if errors.Is(err, asynq.ErrQueueNotFound) {
					continue
				}
				writeError(w, http.StatusInternalServerError, "could not list tasks")
				return
			}
			for _, t := range tasks {
				if view(t).LibraryID != id {
					continue
				}
				if l.active {
					err = s.Inspector.CancelProcessing(t.ID)
				} else {
					err = s.Inspector.DeleteTask(queue, t.ID)
					if err == nil && s.Pipeline != nil {
						s.Pipeline.ForceReleaseTaskLock(t.Type, t.Payload)
					}
				}
				if err == nil {
					cancelled++
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"libraryId": id, "cancelled": cancelled})
}

// deleteWaiting removes every pending, scheduled and retrying task in a queue.
func (s *Server) deleteWaiting(queue string) (int, error) {
	total := 0
	for _, del := range []func(string) (int, error){
		s.Inspector.DeleteAllPendingTasks, s.Inspector.DeleteAllScheduledTasks, s.Inspector.DeleteAllRetryTasks,
	} {
		n, err := del(queue)
		if err != nil && !errors.Is(err, asynq.ErrQueueNotFound) {
			return total, err
		}
		total += n
	}
	return total, nil
}

// cancelActive removes every pending task and cancels every running task in a queue.
func (s *Server) cancelActive(w http.ResponseWriter, r *http.Request) {
	queue := r.PathValue("queue")
	if !slices.Contains(config.Queues, queue) {
		writeError(w, http.StatusNotFound, "unknown queue")
		return
	}
	// Waiting tasks go first so workers can't pick up new ones while we cancel.
	waiting, running := 0, 0
	for _, physicalQueue := range config.QueueGroup(queue) {
		n, err := s.deleteWaiting(physicalQueue)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "could not clear waiting tasks")
			return
		}
		waiting += n
		active, err := s.Inspector.ListActiveTasks(physicalQueue, asynq.PageSize(1000))
		if err != nil && !errors.Is(err, asynq.ErrQueueNotFound) {
			writeError(w, http.StatusInternalServerError, "could not list running tasks")
			return
		}
		for _, task := range active {
			if s.Inspector.CancelProcessing(task.ID) == nil {
				running++
			}
		}
	}
	if running > 0 {
		// A cancelled task is handed back for retry, so sweep again once workers have let go of it.
		time.Sleep(1500 * time.Millisecond)
		for _, physicalQueue := range config.QueueGroup(queue) {
			again, err := s.deleteWaiting(physicalQueue)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "could not clear waiting tasks")
				return
			}
			waiting += again
		}
	}
	pending := waiting
	writeJSON(w, http.StatusOK, map[string]any{"queue": queue, "cancelled": pending + running, "pending": pending, "running": running})
}

// clearFailed deletes every archived (permanently failed) task in a queue.
func (s *Server) clearFailed(w http.ResponseWriter, r *http.Request) {
	queue := r.PathValue("queue")
	if !slices.Contains(config.Queues, queue) {
		writeError(w, http.StatusNotFound, "unknown queue")
		return
	}
	existingQueues, err := s.Inspector.Queues()
	if err != nil {
		s.Log.Error("could not list task queues for clearing failed tasks", "queue", queue, "error", err)
		writeError(w, http.StatusInternalServerError, "could not list task queues")
		return
	}
	existing := make(map[string]struct{}, len(existingQueues))
	for _, existingQueue := range existingQueues {
		existing[existingQueue] = struct{}{}
	}
	total := 0
	for _, physicalQueue := range config.QueueGroup(queue) {
		if _, ok := existing[physicalQueue]; !ok {
			continue
		}
		n, err := s.Inspector.DeleteAllArchivedTasks(physicalQueue)
		if err != nil {
			s.Log.Error("could not clear failed tasks", "queue", queue, "physical_queue", physicalQueue, "cleared", total, "error", err)
			writeError(w, http.StatusInternalServerError, "could not clear failed tasks")
			return
		}
		total += n
	}
	writeJSON(w, http.StatusOK, map[string]any{"queue": queue, "cleared": total})
}

func (s *Server) pause(paused bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		queue := r.PathValue("queue")
		if !slices.Contains(config.Queues, queue) {
			writeError(w, http.StatusNotFound, "unknown queue")
			return
		}
		for _, physicalQueue := range config.QueueGroup(queue) {
			var err error
			if paused {
				err = s.Inspector.PauseQueue(physicalQueue)
			} else {
				err = s.Inspector.UnpauseQueue(physicalQueue)
			}
			if err != nil && !errors.Is(err, asynq.ErrQueueNotFound) {
				writeError(w, http.StatusConflict, err.Error())
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"queue": queue, "paused": paused})
	}
}

func (s *Server) getConcurrency(w http.ResponseWriter, _ *http.Request) {
	if s.Pool == nil {
		writeError(w, http.StatusConflict, "this process does not run workers")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"concurrency": s.Pool.Concurrency(), "max": config.MaxConcurrency})
}

func (s *Server) setConcurrency(w http.ResponseWriter, r *http.Request) {
	if s.Pool == nil {
		writeError(w, http.StatusConflict, "this process does not run workers")
		return
	}
	var req map[string]int
	if !decode(w, r, &req) {
		return
	}
	for q, n := range req {
		if !slices.Contains(config.WorkerQueues, q) {
			writeError(w, http.StatusBadRequest, "unknown queue "+q)
			return
		}
		if n < 1 || n > config.MaxConcurrency {
			writeError(w, http.StatusBadRequest, q+" concurrency must be between 1 and "+strconv.Itoa(config.MaxConcurrency))
			return
		}
	}
	for q, n := range req {
		if err := s.Pool.SetConcurrency(q, n); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"concurrency": s.Pool.Concurrency()})
}

func (s *Server) reload(w http.ResponseWriter, r *http.Request) {
	if s.Reloader == nil {
		writeError(w, http.StatusConflict, "this process does not load settings")
		return
	}
	if err := s.Reloader.Reload(r.Context()); err != nil {
		writeError(w, http.StatusBadGateway, "could not load settings from flixer")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"reloaded": true})
}
