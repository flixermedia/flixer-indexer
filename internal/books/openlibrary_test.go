package books

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLookupOpenLibrary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search.json":
			_, _ = w.Write([]byte(`{
				"docs": [{
					"key": "/works/OL66554W",
					"title": "Pride and Prejudice",
					"author_name": ["Jane Austen"],
					"first_publish_year": 1813,
					"subject": ["Fiction", "Classics", "Romance"],
					"isbn": ["9780141439518"],
					"cover_i": 8231990
				}]
			}`))
		case "/works/OL66554W.json":
			_, _ = w.Write([]byte(`{"description":{"value":"<p>A classic novel of manners.</p>"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	res, err := lookupOpenLibraryWithBase(context.Background(), srv.Client(), srv.URL, "https://covers.openlibrary.org", "Pride and Prejudice", "Jane Austen", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res == nil {
		t.Fatal("expected non-nil result")
	}
	if res.OpenLibraryID != "OL66554W" {
		t.Fatalf("OpenLibraryID = %q, want OL66554W", res.OpenLibraryID)
	}
	if res.Author != "Jane Austen" || res.Year != 1813 || res.ISBN != "9780141439518" {
		t.Fatalf("unexpected metadata: %+v", res)
	}
	if res.Description != "A classic novel of manners." {
		t.Fatalf("Description = %q, want cleaned plain text", res.Description)
	}
	if res.CoverURL != "https://covers.openlibrary.org/b/id/8231990-L.jpg" {
		t.Fatalf("CoverURL = %q", res.CoverURL)
	}
}
