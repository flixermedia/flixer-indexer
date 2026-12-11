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

func TestContributePeopleSkipsExistingAndOnlyAddsMissing(t *testing.T) {
	var contributed []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/lookup":
			title := r.URL.Query().Get("title")
			if title == "Existing Person" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":       "existing-id",
					"overview": "Already has bio",
					"tagline":  "Already has tagline",
					"images":   []map[string]string{{"url": "https://cdn.flixer.dev/webp/existing.webp"}},
				})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case "/v1/contribute/item":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if title, ok := body["title"].(string); ok {
				contributed = append(contributed, title)
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "new-id"})
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	c := New(&models.FlixerDatabaseSettings{
		ReadEnabled:       true,
		EndpointURL:       srv.URL,
		EntitlementsToken: "tok",
	}, "test-ua")
	c.contributePeople(context.Background(), []models.Person{
		{Name: "Existing Person", Image: "https://image.tmdb.org/t/p/w185/new.jpg"},
		{Name: "New Person"},
	}, nil)

	if len(contributed) != 1 || contributed[0] != "New Person" {
		t.Fatalf("expected only New Person to be contributed, got %v", contributed)
	}
}
