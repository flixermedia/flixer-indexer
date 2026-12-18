package flixerclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/flixermedia/flixer-indexer/internal/auth"
	"github.com/flixermedia/flixer-indexer/internal/models"
	"github.com/flixermedia/flixer-indexer/internal/tasklog"
)

var secret = []byte("s3cret")

func serve(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if err := auth.Verify(secret, r, body, time.Now()); err != nil {
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL+"/", secret)
}

func TestLibrariesNormalizesStorage(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != librariesPath {
			t.Errorf("path = %s", r.URL.Path)
		}
		if r.Header.Get("traceparent") != "" {
			t.Error("non-task request unexpectedly received task correlation")
		}

		_, _ = w.Write([]byte(`{"libraries":[{"id":"a","type":"movies","imageStorage":"weird","folders":[]},{"id":"b","type":"music","imageStorage":"alongside","folders":[]}]}`))
	})
	libs, err := c.Libraries(context.Background())
	if err != nil || len(libs) != 2 {
		t.Fatalf("libs = %+v, %v", libs, err)
	}
	if libs[0].ImageStorage != models.StorageCache || libs[1].ImageStorage != models.StorageAlongside {
		t.Errorf("storage = %q, %q", libs[0].ImageStorage, libs[1].ImageStorage)
	}
}

func TestTaskRequestsPropagateTraceparent(t *testing.T) {
	ctx := tasklog.WithTask(context.Background(), "scan", "task-1")
	wantTrace := strings.Split(tasklog.Traceparent(ctx), "-")[1]
	var spans []string
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("traceparent")
		parts := strings.Split(header, "-")
		if len(parts) != 4 || parts[0] != "00" || parts[1] != wantTrace || len(parts[2]) != 16 || parts[3] != "01" {
			t.Errorf("unexpected traceparent %q", header)
		} else {
			spans = append(spans, parts[2])
		}
		_, _ = w.Write([]byte(`{"libraries":[]}`))
	})
	for range 2 {
		if _, err := c.Libraries(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(spans) != 2 || spans[0] == spans[1] {
		t.Fatalf("request spans must be distinct: %v", spans)
	}
}

func TestUpsertItem(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != itemsPath {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"id":"item-1"}`))
	})
	id, err := c.UpsertItem(context.Background(), models.Item{Type: models.ItemMovie, Path: "/x.mkv"})
	if err != nil || id != "item-1" {
		t.Errorf("id = %q, %v", id, err)
	}
}

func TestScanStateAndMarkSeen(t *testing.T) {
	calls := 0
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if calls == 1 {
			if r.URL.Path != scanStatePath || body["libraryId"] != "lib" || body["afterId"] != "cursor" || body["limit"] != float64(500) {
				t.Fatalf("scan state request = %s %v", r.URL.Path, body)
			}
			_, _ = w.Write([]byte(`{"items":[{"id":"item","path":"/movie.mkv","sizeBytes":12,"modifiedAt":"2026-01-01T00:00:00Z"}]}`))
			return
		}
		if r.URL.Path != scanSeenPath || body["libraryId"] != "lib" {
			t.Fatalf("mark seen request = %s %v", r.URL.Path, body)
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	items, err := c.ScanState(context.Background(), "lib", "cursor", 500)
	if err != nil || len(items) != 1 || items[0].SizeBytes == nil || *items[0].SizeBytes != 12 {
		t.Fatalf("scan state = %+v, %v", items, err)
	}
	if err := c.MarkScanItemsSeen(context.Background(), "lib", []string{"item"}); err != nil {
		t.Fatal(err)
	}
}

func TestManualMatch(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != manualMatchPath {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["libraryId"] != "lib" || body["type"] != "series" || body["path"] != "/tv/A" {
			t.Fatalf("body = %v", body)
		}
		_, _ = w.Write([]byte(`{"providerIds":{"tmdb":"123"}}`))
	})
	ids, err := c.ManualMatch(context.Background(), "lib", "series", "/tv/A")
	if err != nil || ids["tmdb"] != "123" {
		t.Fatalf("ids = %v, %v", ids, err)
	}
}

func TestPluginHostCallsAreSigned(t *testing.T) {
	client := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/indexer/plugins/flixer.example/host-calls" {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		var body struct {
			Calls []json.RawMessage `json:"calls"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Calls) != 1 {
			t.Fatalf("unexpected calls: %+v, %v", body, err)
		}
		_, _ = w.Write([]byte(`{"results":[{"id":"one","ok":true}]}`))
	})
	results, err := client.CallPluginHost(context.Background(), "flixer.example", []json.RawMessage{json.RawMessage(`{"id":"one","op":"http.get"}`)})
	if err != nil || len(results) != 1 || string(results[0]) != `{"id":"one","ok":true}` {
		t.Fatalf("unexpected host results: %s, %v", results, err)
	}
}

func TestUpsertItemLyrics(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != lyricsPath+"track-1/lyrics" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		var body struct {
			Lyrics string `json:"lyrics"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.Lyrics != "[00:01.00]hello" {
			t.Errorf("lyrics = %q", body.Lyrics)
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	if err := c.UpsertItemLyrics(context.Background(), "track-1", "[00:01.00]hello"); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteItemsAtPaths(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != librariesPath+"/lib"+librariesPathSuffix {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		var body struct {
			Targets []models.PathRemoval `json:"targets"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if len(body.Targets) != 2 || body.Targets[0] != (models.PathRemoval{Path: "/movies/a.mkv"}) ||
			body.Targets[1] != (models.PathRemoval{Path: "/movies/show", Recursive: true}) {
			t.Errorf("targets = %+v", body.Targets)
		}
		_, _ = w.Write([]byte(`{"removed":3}`))
	})
	removed, err := c.DeleteItemsAtPaths(context.Background(), "lib", []models.PathRemoval{
		{Path: "/movies/a.mkv"},
		{Path: "/movies/show", Recursive: true},
	})
	if err != nil || removed != 3 {
		t.Fatalf("removed = %d, err = %v", removed, err)
	}
}

func TestIntroSyncContract(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case introSyncPath:
			if r.URL.Query().Get("type") != "episode" || r.URL.Query().Get("libraryId") != "library" || r.URL.Query().Get("afterId") != "cursor" || r.URL.Query().Get("limit") != "25" {
				t.Errorf("query = %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"items":[{"id":"item","type":"episode","providerIds":{"tvdb":"123"},"season":1,"episode":2}],"nextCursor":"next"}`))
		case introSavePath:
			if r.Method == http.MethodGet {
				if r.URL.Query().Get("itemId") != "item" {
					t.Errorf("query = %s", r.URL.RawQuery)
				}
				_, _ = w.Write([]byte(`{"segments":{"intro":true,"credits":true}}`))
				return
			}
			var update models.IntroSegmentUpdate
			if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
				t.Fatal(err)
			}
			if update.ItemID != "item" || update.Segments["intro"].StartMs != 10 {
				t.Errorf("update = %+v", update)
			}
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	})
	items, cursor, err := c.IntroSyncCandidates(context.Background(), "episode", "library", "cursor", 25)
	if err != nil || cursor != "next" || len(items) != 1 || items[0].Episode == nil || *items[0].Episode != 2 {
		t.Fatalf("candidates = %+v cursor=%q err=%v", items, cursor, err)
	}
	existing, err := c.ExistingIntroSegments(context.Background(), "item")
	if err != nil || !existing["intro"] || !existing["credits"] {
		t.Fatalf("existing segments = %+v, err=%v", existing, err)
	}
	if err := c.UpsertIntroSegments(context.Background(), models.IntroSegmentUpdate{
		ItemID: "item", Segments: map[string]models.IntroTimeRange{"intro": {StartMs: 10, EndMs: 20}},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestErrorClassification(t *testing.T) {
	status := http.StatusBadRequest
	c := serve(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })

	if _, err := c.UpsertItem(context.Background(), models.Item{}); !errors.Is(err, ErrPermanent) {
		t.Errorf("400 should be permanent: %v", err)
	}
	status = http.StatusTooManyRequests
	if _, err := c.UpsertItem(context.Background(), models.Item{}); err == nil || errors.Is(err, ErrPermanent) {
		t.Errorf("429 should be retryable: %v", err)
	}
	status = http.StatusBadGateway
	if _, err := c.UpsertItem(context.Background(), models.Item{}); err == nil || errors.Is(err, ErrPermanent) {
		t.Errorf("502 should be retryable: %v", err)
	}
}

func TestStubWritesItems(t *testing.T) {
	dir := t.TempDir()
	stub := NewStub("", dir+"/out.jsonl", models.Settings{})
	if _, err := stub.UpsertItem(context.Background(), models.Item{Type: models.ItemMovie, Path: "/a"}); err != nil {
		t.Fatal(err)
	}
	if libs, err := stub.Libraries(context.Background()); err != nil || libs != nil {
		t.Errorf("libs = %v, %v", libs, err)
	}
}
