package api

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"

	"github.com/flixermedia/flixer-indexer/internal/auth"
	"github.com/flixermedia/flixer-indexer/internal/flixerclient"
	"github.com/flixermedia/flixer-indexer/internal/images"
	"github.com/flixermedia/flixer-indexer/internal/models"
	"github.com/flixermedia/flixer-indexer/internal/pipeline"
	"github.com/flixermedia/flixer-indexer/internal/probe"
	"github.com/flixermedia/flixer-indexer/internal/progress"
)

type noProbe struct{}

func (noProbe) Probe(context.Context, string) (*probe.Result, error) { return &probe.Result{}, nil }

var secret = []byte("test-secret")

func newServer(t *testing.T) http.Handler {
	t.Helper()
	mr := miniredis.RunT(t)
	opt := asynq.RedisClientOpt{Addr: mr.Addr()}
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	client := asynq.NewClient(opt)
	t.Cleanup(func() { client.Close() })
	insp := asynq.NewInspector(opt)
	t.Cleanup(func() { insp.Close() })

	stub := flixerclientStub(t)
	log := slog.New(slog.NewTextHandler(testWriter{t}, nil))
	tracker := progress.New(rdb)
	p := pipeline.New(stub, images.NewStore(t.TempDir(), "ffmpeg", "t"), noProbe{}, tracker, client, log)
	t.Cleanup(func() {
		rdb.Close()
	})
	return (&Server{Secret: secret, Pipeline: p, Inspector: insp, Progress: tracker, Redis: rdb, Log: log}).Handler()
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(b []byte) (int, error) { w.t.Log(string(b)); return len(b), nil }

func flixerclientStub(t *testing.T) flixerclient.API {
	t.Helper()
	dir := t.TempDir()
	file := dir + "/libs.json"
	data, _ := json.Marshal(map[string]any{"libraries": []models.Library{{ID: "lib1", Type: models.LibraryMovies, Folders: []models.Folder{{AbsolutePath: dir}}}}})
	if err := os.WriteFile(file, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return flixerclient.NewStub(file, dir+"/out.jsonl", models.Settings{})
}

func do(h http.Handler, method, path string, payload any, signed bool) *httptest.ResponseRecorder {
	var body []byte
	if payload != nil {
		body, _ = json.Marshal(payload)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if signed {
		auth.Sign(secret, req, body, time.Now())
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAuthRequired(t *testing.T) {
	h := newServer(t)
	if rec := do(h, "GET", "/api/v1/library/stats", nil, false); rec.Code != http.StatusUnauthorized {
		t.Errorf("unsigned status = %d", rec.Code)
	}
	if rec := do(h, "GET", "/healthz", nil, false); rec.Code != http.StatusOK {
		t.Errorf("health status = %d", rec.Code)
	}
}

func TestPluginStatusEndpointRequiresSignature(t *testing.T) {
	h := newServer(t)
	if rec := do(h, http.MethodGet, "/api/v1/plugins", nil, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned plugin status = %d", rec.Code)
	}
	rec := do(h, http.MethodGet, "/api/v1/plugins", nil, true)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"plugins":[]`) {
		t.Fatalf("plugin status = %d %s", rec.Code, rec.Body)
	}
}

func TestPluginInvocationRequiresSignatureAndRuntime(t *testing.T) {
	h := newServer(t)
	payload := map[string]any{"pluginId": "flixer.example", "input": map[string]any{"apiVersion": 1}}
	if rec := do(h, http.MethodPost, "/api/v1/plugins/invoke", payload, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned plugin invocation = %d", rec.Code)
	}
	if rec := do(h, http.MethodPost, "/api/v1/plugins/invoke", payload, true); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("invocation without a runtime = %d", rec.Code)
	}
}

func TestScanAndInspect(t *testing.T) {
	h := newServer(t)

	if rec := do(h, "POST", "/api/v1/library/scans", models.ScanRequest{LibraryID: "nope"}, true); rec.Code != http.StatusNotFound {
		t.Errorf("unknown library status = %d", rec.Code)
	}
	if rec := do(h, "POST", "/api/v1/library/scans", models.ScanRequest{LibraryID: "lib1"}, true); rec.Code != http.StatusAccepted {
		t.Fatalf("scan status = %d: %s", rec.Code, rec.Body)
	}
	rec := do(h, "POST", "/api/v1/library/scans", models.ScanRequest{LibraryID: "lib1"}, true)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"alreadyQueued":true`)) {
		t.Errorf("duplicate scan = %d %s", rec.Code, rec.Body)
	}

	rec = do(h, "GET", "/api/v1/tasks?queue=scan&state=pending", nil, true)
	var out struct {
		Data struct {
			Tasks []struct{ Type, LibraryID string } `json:"tasks"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != http.StatusOK || len(out.Data.Tasks) != 1 || out.Data.Tasks[0].LibraryID != "lib1" {
		t.Errorf("tasks = %d %s", rec.Code, rec.Body)
	}

	if rec := do(h, "GET", "/api/v1/library/stats", nil, true); rec.Code != http.StatusOK {
		t.Errorf("stats = %d %s", rec.Code, rec.Body)
	}
	if rec := do(h, "POST", "/api/v1/queues/scan/pause", nil, true); rec.Code != http.StatusOK {
		t.Errorf("pause = %d %s", rec.Code, rec.Body)
	}
	if rec := do(h, "PUT", "/api/v1/queues/concurrency", map[string]int{"scan": 2}, true); rec.Code != http.StatusConflict {
		t.Errorf("concurrency without pool = %d", rec.Code)
	}
	if rec := do(h, "GET", "/api/v1/tasks?queue=bogus", nil, true); rec.Code != http.StatusBadRequest {
		t.Errorf("bad queue = %d", rec.Code)
	}
}

func TestScanHashJobValidation(t *testing.T) {
	h := newServer(t)
	for _, test := range []struct {
		name string
		jobs []string
		want int
	}{
		{name: "hashes", jobs: []string{"hashes"}, want: http.StatusAccepted},
		{name: "duplicate hashes", jobs: []string{"hashes", "hashes"}, want: http.StatusBadRequest},
		{name: "unsupported job", jobs: []string{"unknown"}, want: http.StatusBadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			rec := do(h, http.MethodPost, "/api/v1/library/scans", models.ScanRequest{LibraryID: "lib1", Jobs: test.jobs}, true)
			if rec.Code != test.want {
				t.Fatalf("scan status = %d, want %d: %s", rec.Code, test.want, rec.Body)
			}
		})
	}
}

func TestIntroSegmentQueueValidatesRequestAndProviderSettings(t *testing.T) {
	h := newServer(t)
	if rec := do(h, http.MethodPost, "/api/v1/media/intros/queue", map[string]string{"libraryId": "lib1", "type": "series"}, true); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid type status = %d: %s", rec.Code, rec.Body)
	}
	if rec := do(h, http.MethodPost, "/api/v1/media/intros/queue", map[string]string{"libraryId": "lib1", "type": "movie"}, true); rec.Code != http.StatusAccepted {
		t.Fatalf("valid queue status = %d: %s", rec.Code, rec.Body)
	}
}

func TestClearFailedSkipsPriorityQueueThatHasNeverExisted(t *testing.T) {
	h := newServer(t)
	rec := do(h, http.MethodDelete, "/api/v1/queues/identify/failed", nil, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear failed = %d %s, want 200", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `"cleared":0`) {
		t.Fatalf("unexpected clear response %s", rec.Body)
	}
}

func TestClearFailedDeletesArchivedTasksFromBothQueuesOnly(t *testing.T) {
	mr := miniredis.RunT(t)
	opt := asynq.RedisClientOpt{Addr: mr.Addr()}
	client := asynq.NewClient(opt)
	t.Cleanup(func() { _ = client.Close() })
	inspector := asynq.NewInspector(opt)
	t.Cleanup(func() { _ = inspector.Close() })
	h := (&Server{Secret: secret, Inspector: inspector, Log: slog.New(slog.NewTextHandler(testWriter{t}, nil))}).Handler()

	enqueue := func(queue string, archive bool) {
		t.Helper()
		info, err := client.Enqueue(asynq.NewTask("test", nil), asynq.Queue(queue))
		if err != nil {
			t.Fatal(err)
		}
		if archive {
			if err := inspector.ArchiveTask(queue, info.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	enqueue("images", true)
	enqueue("images-priority", true)
	enqueue("images", false)
	enqueue("metadata", true)

	rec := do(h, http.MethodDelete, "/api/v1/queues/images/failed", nil, true)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"cleared":2`) {
		t.Fatalf("clear failed = %d %s, want two archived tasks cleared", rec.Code, rec.Body)
	}
	images, err := inspector.GetQueueInfo("images")
	if err != nil || images.Archived != 0 || images.Pending != 1 {
		t.Fatalf("images queue = %+v, error %v", images, err)
	}
	priority, err := inspector.GetQueueInfo("images-priority")
	if err != nil || priority.Archived != 0 {
		t.Fatalf("priority queue = %+v, error %v", priority, err)
	}
	other, err := inspector.GetQueueInfo("metadata")
	if err != nil || other.Archived != 1 {
		t.Fatalf("other queue = %+v, error %v", other, err)
	}
}

func TestClearFailedDeletesNormalQueueWhenPriorityQueueIsAbsent(t *testing.T) {
	mr := miniredis.RunT(t)
	opt := asynq.RedisClientOpt{Addr: mr.Addr()}
	client := asynq.NewClient(opt)
	t.Cleanup(func() { _ = client.Close() })
	inspector := asynq.NewInspector(opt)
	t.Cleanup(func() { _ = inspector.Close() })
	info, err := client.Enqueue(asynq.NewTask("test", nil), asynq.Queue("images"))
	if err != nil {
		t.Fatal(err)
	}
	if err := inspector.ArchiveTask("images", info.ID); err != nil {
		t.Fatal(err)
	}
	h := (&Server{Secret: secret, Inspector: inspector, Log: slog.New(slog.NewTextHandler(testWriter{t}, nil))}).Handler()

	rec := do(h, http.MethodDelete, "/api/v1/queues/images/failed", nil, true)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"cleared":1`) {
		t.Fatalf("clear failed = %d %s, want one archived task cleared", rec.Code, rec.Body)
	}
	queue, err := inspector.GetQueueInfo("images")
	if err != nil || queue.Archived != 0 {
		t.Fatalf("images queue = %+v, error %v", queue, err)
	}
}

func TestClearFailedReportsRedisFailure(t *testing.T) {
	mr := miniredis.RunT(t)
	inspector := asynq.NewInspector(asynq.RedisClientOpt{Addr: mr.Addr(), DialTimeout: 100 * time.Millisecond})
	t.Cleanup(func() { _ = inspector.Close() })
	var logs bytes.Buffer
	h := (&Server{Secret: secret, Inspector: inspector, Log: slog.New(slog.NewTextHandler(&logs, nil))}).Handler()
	mr.Close()

	rec := do(h, http.MethodDelete, "/api/v1/queues/images/failed", nil, true)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "could not list task queues") {
		t.Fatalf("clear failed = %d %s, want 500", rec.Code, rec.Body)
	}
	if !strings.Contains(logs.String(), "could not list task queues for clearing failed tasks") || !strings.Contains(logs.String(), "images") {
		t.Fatalf("missing diagnostic log: %s", logs.String())
	}
}

func TestCheckPluginResponse(t *testing.T) {
	for output, wantOK := range map[string]bool{
		`{"result":{"ok":true}}`:                         true,
		`{"hostCalls":[{"id":"a"}],"continuation":null}`: true,
		`{"storage":{}}`:                                 false,
		`{"error":{"code":"x"}}`:                         false,
		`null`:                                           false,
		`not json`:                                       false,
	} {
		if got := checkPluginResponse([]byte(output)) == ""; got != wantOK {
			t.Errorf("checkPluginResponse(%s) accepted = %v, want %v", output, got, wantOK)
		}
	}
}
