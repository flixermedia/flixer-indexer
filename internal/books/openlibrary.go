package books

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// OpenLibraryResult holds book metadata fetched from OpenLibrary.
type OpenLibraryResult struct {
	OpenLibraryID string
	Title         string
	Author        string
	Description   string
	ISBN          string
	Year          int
	Genres        []string
	CoverURL      string
}

var openLibraryClient = &http.Client{Timeout: 10 * time.Second}

// LookupOpenLibrary queries OpenLibrary by ISBN or title/author and returns fallback book metadata.
func LookupOpenLibrary(ctx context.Context, title, author, isbn string) (*OpenLibraryResult, error) {
	return lookupOpenLibraryWithBase(ctx, openLibraryClient, "https://openlibrary.org", "https://covers.openlibrary.org", title, author, isbn)
}

func lookupOpenLibraryWithBase(ctx context.Context, client *http.Client, baseURL, coversBaseURL, title, author, isbn string) (*OpenLibraryResult, error) {
	params := url.Values{}
	isbn = strings.TrimSpace(isbn)
	title = strings.TrimSpace(title)
	author = strings.TrimSpace(author)
	switch {
	case isbn != "":
		params.Set("isbn", isbn)
	case title != "":
		params.Set("title", title)
		if author != "" {
			params.Set("author", author)
		}
	default:
		return nil, nil
	}
	params.Set("limit", "1")
	params.Set("fields", "key,title,author_name,first_publish_year,subject,isbn,cover_i")

	var searchResp struct {
		Docs []struct {
			Key              string   `json:"key"`
			Title            string   `json:"title"`
			AuthorName       []string `json:"author_name"`
			FirstPublishYear int      `json:"first_publish_year"`
			Subject          []string `json:"subject"`
			ISBN             []string `json:"isbn"`
			CoverID          int      `json:"cover_i"`
		} `json:"docs"`
	}
	if err := fetchJSON(ctx, client, strings.TrimRight(baseURL, "/")+"/search.json?"+params.Encode(), &searchResp); err != nil {
		return nil, err
	}
	if len(searchResp.Docs) == 0 {
		return nil, nil
	}

	doc := searchResp.Docs[0]
	out := &OpenLibraryResult{
		OpenLibraryID: strings.TrimPrefix(doc.Key, "/works/"),
		Title:         strings.TrimSpace(doc.Title),
		Year:          doc.FirstPublishYear,
	}
	if len(doc.AuthorName) > 0 {
		out.Author = strings.TrimSpace(doc.AuthorName[0])
	}
	if len(doc.ISBN) > 0 {
		out.ISBN = strings.TrimSpace(doc.ISBN[0])
	} else if isbn != "" {
		out.ISBN = isbn
	}
	if len(doc.Subject) > 0 {
		limit := 5
		if len(doc.Subject) < limit {
			limit = len(doc.Subject)
		}
		for _, s := range doc.Subject[:limit] {
			if s = strings.TrimSpace(s); s != "" {
				out.Genres = append(out.Genres, s)
			}
		}
	}
	if doc.CoverID > 0 {
		out.CoverURL = fmt.Sprintf("%s/b/id/%s-L.jpg", strings.TrimRight(coversBaseURL, "/"), strconv.Itoa(doc.CoverID))
	} else if out.ISBN != "" {
		out.CoverURL = fmt.Sprintf("%s/b/isbn/%s-L.jpg?default=false", strings.TrimRight(coversBaseURL, "/"), url.PathEscape(out.ISBN))
	}

	if doc.Key != "" {
		var workResp struct {
			Description json.RawMessage `json:"description"`
		}
		workURL := strings.TrimRight(baseURL, "/") + doc.Key + ".json"
		if err := fetchJSON(ctx, client, workURL, &workResp); err == nil && len(workResp.Description) > 0 {
			out.Description = cleanDescription(extractDescription(workResp.Description))
		}
	}

	return out, nil
}

func extractDescription(raw json.RawMessage) string {
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		return strings.TrimSpace(str)
	}
	var obj struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		return strings.TrimSpace(obj.Value)
	}
	return ""
}

func fetchJSON(ctx context.Context, client *http.Client, rawURL string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "FlixerIndexer/1.0 (https://flixer.dev)")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("openlibrary http %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
