package flixerdb

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/flixermedia/flixer-indexer/internal/models"
	"github.com/flixermedia/flixer-indexer/internal/providers"
)

func TestLookupHitAndDefaultContribute(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/lookup" {
			if r.Header.Get("Authorization") != "Bearer tok-123" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":          "item-1",
				"kind":        "movie",
				"title":       "The Matrix",
				"year":        1999,
				"externalIds": map[string]string{"imdb": "tt0133093"},
				"images": []map[string]any{
					{"kind": "poster", "url": "https://cdn.example.com/p.webp", "width": 500, "height": 750},
				},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	// Default contribute is true even when nil
	defaultClient := New(nil, "test-ua")
	if !defaultClient.CanContribute() {
		t.Fatal("expected CanContribute() to default to true")
	}
	if defaultClient.CanRead() {
		t.Fatal("expected CanRead() to be false without Cloud token")
	}

	c := New(&models.FlixerDatabaseSettings{
		ReadEnabled:       true,
		EndpointURL:       srv.URL,
		EntitlementsToken: "tok-123",
	}, "test-ua")

	res, err := c.Lookup(context.Background(), "movie", providers.Query{
		Title: "The Matrix",
		IDs:   map[string]string{"imdb": "tt0133093"},
	})
	if err != nil || res == nil {
		t.Fatalf("expected lookup hit, got res=%v err=%v", res, err)
	}
	if res.Meta.Title != "The Matrix" || len(res.Images) != 1 || res.Images[0].Provider != "flixer-database" {
		t.Fatalf("unexpected lookup result: %+v", res)
	}
}
