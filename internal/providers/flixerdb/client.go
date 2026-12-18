package flixerdb

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/flixermedia/flixer-indexer/internal/models"
	"github.com/flixermedia/flixer-indexer/internal/providers"
	"github.com/gen2brain/webp"
	_ "golang.org/x/image/webp"
)

const DefaultEndpointURL = "https://cloud.flixer.dev/api"

// Client communicates with flixer-database for high-priority reads and async WebP q=75 contributions.
type Client struct {
	endpoint          string
	entitlementsToken string
	instanceID        string
	userAgent         string
	readEnabled       bool
	contributeEnabled bool
	requireComplete   bool
	readHTTP          *http.Client
	writeHTTP         *http.Client
}

// New creates a Flixer Database client from settings. By default, contributing
// and requiring complete metadata + primary photo are enabled.
func New(cfg *models.FlixerDatabaseSettings, userAgent string) *Client {
	contribute := true
	requireComplete := true
	readEnabled := false
	endpoint := DefaultEndpointURL
	token := ""
	instanceID := ""

	if cfg != nil {
		if cfg.ContributeEnabled != nil {
			contribute = *cfg.ContributeEnabled
		}
		if cfg.RequireComplete != nil {
			requireComplete = *cfg.RequireComplete
		}
		readEnabled = cfg.ReadEnabled
		if strings.TrimSpace(cfg.EndpointURL) != "" {
			endpoint = strings.TrimRight(strings.TrimSpace(cfg.EndpointURL), "/")
		}
		token = strings.TrimSpace(cfg.EntitlementsToken)
		instanceID = strings.TrimSpace(cfg.InstanceID)
	}

	return &Client{
		endpoint:          endpoint,
		entitlementsToken: token,
		instanceID:        instanceID,
		userAgent:         userAgent,
		readEnabled:       readEnabled,
		contributeEnabled: contribute,
		requireComplete:   requireComplete,
		readHTTP:          &http.Client{Timeout: 1500 * time.Millisecond},
		writeHTTP:         &http.Client{Timeout: 15 * time.Second},
	}
}

func (c *Client) CanRead() bool {
	return c != nil && c.readEnabled && c.entitlementsToken != "" && c.endpoint != ""
}

func (c *Client) CanContribute() bool {
	return c != nil && c.contributeEnabled && c.endpoint != ""
}

// IsSatisfiedForFlixerDB reports whether an item has a complete dataset of
// reasonable metadata (not counting lyrics/segments) and at least one primary photo.
func IsSatisfiedForFlixerDB(kind string, meta models.Metadata, imgs []models.Image) bool {
	if strings.TrimSpace(meta.Title) == "" {
		return false
	}
	hasPrimaryPhoto := false
	for _, img := range imgs {
		if (img.Type == models.ImagePoster || img.Type == models.ImageThumb || img.Type == models.ImageBackdrop) &&
			(strings.TrimSpace(img.Path) != "" || strings.TrimSpace(img.URL) != "") {
			hasPrimaryPhoto = true
			break
		}
	}
	if !hasPrimaryPhoto {
		return false
	}
	switch kind {
	case models.ItemMovie, models.ItemSeries:
		return meta.Year > 0 && strings.TrimSpace(meta.Overview) != "" && len(meta.Genres) > 0
	case models.ItemEpisode:
		return strings.TrimSpace(meta.Overview) != ""
	case models.ItemAlbum, models.ItemTrack:
		hasArtist := strings.TrimSpace(meta.Artist) != "" || strings.TrimSpace(meta.AlbumArtist) != ""
		return meta.Year > 0 && len(meta.Genres) > 0 && hasArtist
	case models.ItemBook, models.ItemAudiobook:
		return strings.TrimSpace(meta.Overview) != "" || strings.TrimSpace(meta.Author) != "" || strings.TrimSpace(meta.ISBN) != ""
	default:
		return false
	}
}

type VideoContribution struct {
	Kind       string `json:"kind"` // trailer | teaser | theme
	YouTubeURL string `json:"youtubeUrl,omitempty"`
	YouTubeID  string `json:"youtubeId,omitempty"`
	Title      string `json:"title,omitempty"`
	Source     string `json:"source,omitempty"`
	IsPrimary  bool   `json:"isPrimary,omitempty"`
}

type dbItemResponse struct {
	ID            string            `json:"id"`
	ShortID       string            `json:"shortId"`
	Slug          string            `json:"slug"`
	Kind          string            `json:"kind"`
	Title         string            `json:"title"`
	OriginalTitle string            `json:"originalTitle"`
	SortTitle     string            `json:"sortTitle"`
	Year          int               `json:"year"`
	Overview      string            `json:"overview"`
	Tagline       string            `json:"tagline"`
	PremiereDate  string            `json:"premiereDate"`
	ContentRating string            `json:"contentRating"`
	Status        string            `json:"status"`
	Language      string            `json:"language"`
	Country       string            `json:"country"`
	Runtime       int               `json:"runtime"`
	ParentID      string            `json:"parentId"`
	SeasonNumber  int               `json:"seasonNumber"`
	EpisodeNumber int               `json:"episodeNumber"`
	TrackNumber   int               `json:"trackNumber"`
	DiscNumber    int               `json:"discNumber"`
	CollectionID  string            `json:"collectionId"`
	Collection    *struct {
		Name string `json:"name"`
	} `json:"collection"`
	Genres      []string          `json:"genres"`
	ExternalIDs map[string]string `json:"externalIds"`
	Videos      []VideoContribution `json:"videos"`
	Images      []struct {
		Kind     string `json:"kind"`
		Language string `json:"language"`
		Width    int    `json:"width"`
		Height   int    `json:"height"`
		URL      string `json:"url"`
	} `json:"images"`
}

// LookupEpisode queries flixer-database for an episode by series external IDs, order, season, and episode.
func (c *Client) LookupEpisode(ctx context.Context, seriesIDs map[string]string, order string, season, episode int) (*providers.Result, error) {
	if !c.CanRead() || episode <= 0 {
		return nil, nil
	}
	u, err := url.Parse(c.endpoint + "/v1/lookup")
	if err != nil {
		return nil, nil
	}
	params := u.Query()
	params.Set("kind", "episode")
	if v := strings.TrimSpace(seriesIDs["tmdb"]); v != "" {
		params.Set("seriesTmdbId", v)
	}
	if v := strings.TrimSpace(seriesIDs["tvdb"]); v != "" {
		params.Set("seriesTvdbId", v)
	}
	if v := strings.TrimSpace(seriesIDs["imdb"]); v != "" {
		params.Set("seriesImdbId", v)
	}
	if order != "" {
		params.Set("order", order)
	}
	params.Set("season", strconv.Itoa(season))
	params.Set("episode", strconv.Itoa(episode))
	u.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, nil
	}
	req.Header.Set("Authorization", "Bearer "+c.entitlementsToken)
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	resp, err := c.readHTTP.Do(req)
	if err != nil {
		return nil, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil
	}
	var item dbItemResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 512*1024)).Decode(&item); err != nil {
		return nil, nil
	}
	if item.ExternalIDs == nil {
		item.ExternalIDs = map[string]string{}
	}
	if item.Slug != "" {
		item.ExternalIDs["flixer"] = item.Slug
	} else if item.ShortID != "" {
		item.ExternalIDs["flixer"] = item.ShortID
	}
	var colName string
	if item.Collection != nil {
		colName = item.Collection.Name
	}
	res := &providers.Result{
		IDs: item.ExternalIDs,
		Meta: models.Metadata{
			Title: item.Title, OriginalTitle: item.OriginalTitle, SortTitle: item.SortTitle,
			Year: item.Year, Overview: item.Overview, Tagline: item.Tagline,
			PremiereDate: item.PremiereDate, ContentRating: item.ContentRating, Status: item.Status,
			Language: item.Language, Country: item.Country, Runtime: item.Runtime,
			Genres: item.Genres, Collection: colName, TrackNumber: item.TrackNumber, DiscNumber: item.DiscNumber,
		},
	}
	for _, img := range item.Images {
		res.Images = append(res.Images, models.Image{
			Type: img.Kind, URL: img.URL, Language: img.Language,
			Width: img.Width, Height: img.Height, Provider: "flixer-database",
		})
	}
	return res, nil
}

// Lookup queries flixer-database first, prioritizing FlixerDB slug/short IDs. Returns nil, nil on miss or error so callers fall back cleanly.
func (c *Client) Lookup(ctx context.Context, kind string, q providers.Query) (*providers.Result, error) {
	if !c.CanRead() {
		return nil, nil
	}
	var targetURL string
	for _, key := range []string{"slug", "flixerdb", "flixer"} {
		if v := strings.TrimSpace(q.IDs[key]); v != "" {
			targetURL = c.endpoint + "/v1/items/" + url.PathEscape(v)
			break
		}
	}
	if targetURL == "" {
		u, err := url.Parse(c.endpoint + "/v1/lookup")
		if err != nil {
			return nil, nil
		}
		params := u.Query()
		params.Set("kind", kind)
		if q.Title != "" {
			params.Set("title", q.Title)
		}
		if q.Year > 0 {
			params.Set("year", strconv.Itoa(q.Year))
		}
		for k, v := range q.IDs {
			if v != "" {
				params.Set(strings.ToLower(k), v)
			}
		}
		u.RawQuery = params.Encode()
		targetURL = u.String()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, nil
	}
	req.Header.Set("Authorization", "Bearer "+c.entitlementsToken)
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}

	resp, err := c.readHTTP.Do(req)
	if err != nil {
		return nil, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil
	}

	var item dbItemResponse
	if err := json.NewDecoder(resp.Body).Decode(&item); err != nil {
		return nil, nil
	}
	if item.ExternalIDs == nil {
		item.ExternalIDs = map[string]string{}
	}
	if item.Slug != "" {
		item.ExternalIDs["flixer"] = item.Slug
	} else if item.ShortID != "" {
		item.ExternalIDs["flixer"] = item.ShortID
	}
	colName := ""
	if item.Collection != nil {
		colName = item.Collection.Name
	}
	res := &providers.Result{
		IDs: item.ExternalIDs,
		Meta: models.Metadata{
			Title:         item.Title,
			OriginalTitle: item.OriginalTitle,
			SortTitle:     item.SortTitle,
			Year:          item.Year,
			Overview:      item.Overview,
			Tagline:       item.Tagline,
			PremiereDate:  item.PremiereDate,
			ContentRating: item.ContentRating,
			Status:        item.Status,
			Language:      item.Language,
			Country:       item.Country,
			Runtime:       item.Runtime,
			Genres:        item.Genres,
			Collection:    colName,
			TrackNumber:   item.TrackNumber,
			DiscNumber:    item.DiscNumber,
		},
	}
	for _, img := range item.Images {
		res.Images = append(res.Images, models.Image{
			Type:     img.Kind,
			URL:      img.URL,
			Language: img.Language,
			Width:    img.Width,
			Height:   img.Height,
			Provider: "flixer-database",
		})
	}
	return res, nil
}

// ContributeAsync sends upstream metadata and WebP q=75 converted images in the background.
func (c *Client) ContributeAsync(kind string, res *providers.Result) {
	if !c.CanContribute() || res == nil {
		return
	}
	if c.requireComplete && !IsSatisfiedForFlixerDB(kind, res.Meta, res.Images) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		itemID := c.contributeItem(ctx, kind, res)
		if itemID != "" && len(res.Images) > 0 {
			c.contributeImages(ctx, itemID, res.Images)
		}
		if len(res.Meta.Cast) > 0 || len(res.Meta.Crew) > 0 {
			c.contributePeople(ctx, res.Meta.Cast, res.Meta.Crew)
		}
	}()
}

// ContributeEpisodeAsync sends episode metadata with parent series external IDs and season/episode numbers.
func (c *Client) ContributeEpisodeAsync(res *providers.Result, seriesIDs map[string]string, season, episode int) {
	if !c.CanContribute() || res == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		itemID := c.contributeItemWithParent(ctx, "episode", res, seriesIDs, season, episode)
		if itemID != "" && len(res.Images) > 0 {
			c.contributeImages(ctx, itemID, res.Images)
		}
	}()
}

func (c *Client) contributeItem(ctx context.Context, kind string, res *providers.Result) string {
	return c.contributeItemWithParent(ctx, kind, res, nil, 0, 0)
}

func (c *Client) contributeItemWithParent(ctx context.Context, kind string, res *providers.Result, parentExternalIDs map[string]string, season, episode int) string {
	var parentID string
	if kind == "album" {
		artistName := strings.TrimSpace(res.Meta.AlbumArtist)
		if artistName == "" {
			artistName = strings.TrimSpace(res.Meta.Artist)
		}
		if artistName != "" {
			artistIDs := map[string]string{}
			mb := strings.TrimSpace(res.IDs["musicbrainz_artist"])
			if mb == "" {
				mb = strings.TrimSpace(res.IDs["musicbrainzAlbumArtist"])
			}
			if mb != "" {
				artistIDs["musicbrainz"] = mb
			}
			if adb := strings.TrimSpace(res.IDs["audiodb_artist"]); adb != "" {
				artistIDs["audiodb"] = adb
			}
			parentID = c.contributeItem(ctx, "artist", &providers.Result{
				Meta: models.Metadata{Title: artistName},
				IDs:  artistIDs,
			})
		}
	}

	payload := map[string]any{
		"instanceId":    c.instanceID,
		"kind":          kind,
		"title":         res.Meta.Title,
		"originalTitle": res.Meta.OriginalTitle,
		"sortTitle":     res.Meta.SortTitle,
		"year":          res.Meta.Year,
		"overview":      res.Meta.Overview,
		"tagline":       res.Meta.Tagline,
		"premiereDate":  res.Meta.PremiereDate,
		"contentRating": res.Meta.ContentRating,
		"status":        res.Meta.Status,
		"language":      res.Meta.Language,
		"country":       res.Meta.Country,
		"runtime":       res.Meta.Runtime,
		"trackNumber":   res.Meta.TrackNumber,
		"discNumber":    res.Meta.DiscNumber,
		"genres":        res.Meta.Genres,
		"externalIds":   res.IDs,
	}
	if kind == models.ItemBook || kind == models.ItemAudiobook {
		extra := map[string]any{}
		if v := strings.TrimSpace(res.Meta.Author); v != "" {
			extra["author"] = v
		}
		if v := strings.TrimSpace(res.Meta.Narrator); v != "" {
			extra["narrator"] = v
		}
		if v := strings.TrimSpace(res.Meta.ISBN); v != "" {
			extra["isbn"] = v
		}
		if v := strings.TrimSpace(res.Meta.Format); v != "" {
			extra["format"] = v
		}
		if len(extra) > 0 {
			payload["extra"] = extra
		}
	}
	if parentID != "" {
		payload["parentId"] = parentID
	}
	if len(parentExternalIDs) > 0 {
		payload["parentExternalIds"] = parentExternalIDs
	}
	if season > 0 {
		payload["seasonNumber"] = season
	}
	if episode > 0 {
		payload["episodeNumber"] = episode
	}
	if strings.TrimSpace(res.Meta.Collection) != "" {
		payload["collection"] = map[string]string{"name": strings.TrimSpace(res.Meta.Collection)}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+"/v1/contribute/item", bytes.NewReader(body))
	if err != nil {
		return ""
	}
	req.Header.Set("Content-Type", "application/json")
	if c.instanceID != "" {
		req.Header.Set("X-Flixer-Instance-ID", c.instanceID)
	}
	resp, err := c.writeHTTP.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var out struct {
		ID string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out.ID
}

func (c *Client) contributeImages(ctx context.Context, itemID string, imgs []models.Image) {
	selected := selectDiverseImages(imgs, 12)
	for i, img := range selected {
		if img.URL == "" || img.Provider == "flixer-database" {
			continue
		}
		webpBytes, err := c.fetchAndConvertWebPQ75(ctx, img.URL)
		if err != nil || len(webpBytes) == 0 {
			continue
		}
		sum := sha256.Sum256(webpBytes)
		hashHex := hex.EncodeToString(sum[:])

		// Pre-check hash to skip redundant uploads
		if c.isImageHashStored(ctx, hashHex) {
			continue
		}
		c.uploadWebP(ctx, itemID, img, webpBytes, i == 0)
	}
}

// ContributeImagesAsync resolves/creates an item by external IDs and uploads WebP q=75 images in the background.
func (c *Client) ContributeImagesAsync(kind string, ids map[string]string, imgs []models.Image) {
	if !c.CanContribute() || len(ids) == 0 || len(imgs) == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		itemID := c.contributeItem(ctx, kind, &providers.Result{IDs: ids})
		if itemID != "" {
			c.contributeImages(ctx, itemID, imgs)
		}
	}()
}

// ContributeLocalItemAndImagesAsync uploads local metadata and local image files (converted to WebP q=75)
// during library rescans even when upstream providers were skipped (e.g. NFO or already-cached files).
func (c *Client) ContributeLocalItemAndImagesAsync(kind string, meta models.Metadata, ids map[string]string, localImgs []models.Image) {
	if !c.CanContribute() || strings.TrimSpace(meta.Title) == "" {
		return
	}
	if c.requireComplete && !IsSatisfiedForFlixerDB(kind, meta, localImgs) {
		return
	}
	if !c.requireComplete && len(ids) == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		itemID := c.contributeItem(ctx, kind, &providers.Result{IDs: ids, Meta: meta})
		if len(meta.Cast) > 0 || len(meta.Crew) > 0 {
			c.contributePeople(ctx, meta.Cast, meta.Crew)
		}
		if itemID == "" || len(localImgs) == 0 {
			return
		}
		selected := selectDiverseImages(localImgs, 12)
		for i, img := range selected {
			if img.Path == "" {
				continue
			}
			webpBytes, err := readFileAndConvertWebPQ75(img.Path)
			if err != nil || len(webpBytes) == 0 {
				continue
			}
			sum := sha256.Sum256(webpBytes)
			hashHex := hex.EncodeToString(sum[:])
			if c.isImageHashStored(ctx, hashHex) {
				continue
			}
			c.uploadWebP(ctx, itemID, img, webpBytes, i == 0)
		}
	}()
}

// selectDiverseImages picks at least one image of each Type first (poster, backdrop, logo, etc.),
// then fills remaining slots up to maxTotal so backdrops never crowd out logos or discs.
func selectDiverseImages(imgs []models.Image, maxTotal int) []models.Image {
	if len(imgs) <= maxTotal {
		return imgs
	}
	seenType := map[string]bool{}
	usedIdx := map[int]bool{}
	out := make([]models.Image, 0, maxTotal)
	for i, img := range imgs {
		if !seenType[img.Type] {
			seenType[img.Type] = true
			usedIdx[i] = true
			out = append(out, img)
			if len(out) >= maxTotal {
				return out
			}
		}
	}
	for i, img := range imgs {
		if !usedIdx[i] {
			out = append(out, img)
			if len(out) >= maxTotal {
				break
			}
		}
	}
	return out
}

func readFileAndConvertWebPQ75(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 10*1024*1024))
	if err != nil {
		return nil, err
	}
	decoded, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := webp.Encode(&out, decoded, webp.Options{Quality: 75}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func (c *Client) fetchAndConvertWebPQ75(ctx context.Context, rawURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	resp, err := c.writeHTTP.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
	if err != nil {
		return nil, err
	}
	decoded, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := webp.Encode(&out, decoded, webp.Options{Quality: 75}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func (c *Client) isImageHashStored(ctx context.Context, hashHex string) bool {
	payload, _ := json.Marshal(map[string][]string{"hashes": {hashHex}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+"/v1/contribute/image/check", bytes.NewReader(payload))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	if c.instanceID != "" {
		req.Header.Set("X-Flixer-Instance-ID", c.instanceID)
	}
	resp, err := c.writeHTTP.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var out struct {
		Existing map[string]string `json:"existing"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	_, exists := out.Existing[hashHex]
	return exists
}

func (c *Client) uploadWebP(ctx context.Context, itemID string, img models.Image, data []byte, isPrimary bool) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("itemId", itemID)
	_ = mw.WriteField("kind", img.Type)
	_ = mw.WriteField("language", img.Language)
	_ = mw.WriteField("sourceUrl", img.URL)
	if isPrimary {
		_ = mw.WriteField("isPrimary", "true")
	}
	fw, err := mw.CreateFormFile("file", "image.webp")
	if err != nil {
		return
	}
	_, _ = fw.Write(data)
	_ = mw.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+"/v1/contribute/image", &body)
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if c.instanceID != "" {
		req.Header.Set("X-Flixer-Instance-ID", c.instanceID)
	}
	resp, err := c.writeHTTP.Do(req)
	if err == nil {
		resp.Body.Close()
	}
}

// LookupLyrics checks flixer-database for cached synced or plain lyrics.
func (c *Client) LookupLyrics(ctx context.Context, title, artist, album string, durationMs int) (string, bool) {
	if !c.CanRead() || strings.TrimSpace(title) == "" {
		return "", false
	}
	u, err := url.Parse(c.endpoint + "/v1/lyrics")
	if err != nil {
		return "", false
	}
	params := u.Query()
	params.Set("title", title)
	if artist != "" {
		params.Set("artist", artist)
	}
	if album != "" {
		params.Set("album", album)
	}
	if durationMs > 0 {
		params.Set("durationMs", strconv.Itoa(durationMs))
	}
	u.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", false
	}
	req.Header.Set("Authorization", "Bearer "+c.entitlementsToken)
	resp, err := c.readHTTP.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	var out struct {
		SyncedLRC string `json:"syncedLrc"`
		PlainText string `json:"plainText"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", false
	}
	if strings.TrimSpace(out.SyncedLRC) != "" {
		return out.SyncedLRC, true
	}
	if strings.TrimSpace(out.PlainText) != "" {
		return out.PlainText, true
	}
	return "", false
}

// ContributeTrackAsync sends a track's metadata and parent album external IDs to flixer-database in the background.
func (c *Client) ContributeTrackAsync(title, artist, album string, albumIDs map[string]string, trackNumber, discNumber, durationMs int) {
	if !c.CanContribute() || strings.TrimSpace(title) == "" || len(albumIDs) == 0 {
		return
	}
	idsCopy := make(map[string]string, len(albumIDs))
	for k, v := range albumIDs {
		if v != "" {
			idsCopy[k] = v
		}
	}
	if len(idsCopy) == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		runtimeMin := 0
		if durationMs > 0 {
			runtimeMin = (durationMs + 30000) / 60000
			if runtimeMin < 1 {
				runtimeMin = 1
			}
		}
		payload := map[string]any{
			"instanceId":        c.instanceID,
			"source":            "flixer-indexer",
			"kind":              "track",
			"title":             title,
			"parentExternalIds": idsCopy,
			"trackNumber":       trackNumber,
			"discNumber":        discNumber,
			"runtime":           runtimeMin,
			"externalIds":       map[string]string{},
			"extra": map[string]any{
				"artist":          artist,
				"album":           album,
				"durationSeconds": durationMs / 1000,
			},
		}
		c.postJSON(ctx, "/v1/contribute/item", payload)
	}()
}

// ContributeLyricsAsync sends fetched track lyrics to flixer-database in the background.
func (c *Client) ContributeLyricsAsync(title, artist, album string, durationMs int, text string) {
	if !c.CanContribute() || strings.TrimSpace(title) == "" || strings.TrimSpace(text) == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		payload := map[string]any{
			"instanceId": c.instanceID,
			"kind":       "track",
			"title":      title,
			"extra": map[string]any{
				"artist": artist,
				"album":  album,
			},
			"lyrics": map[string]any{
				"source":     "lrclib",
				"syncedLrc":  text,
				"durationMs": durationMs,
			},
		}
		c.postJSON(ctx, "/v1/contribute/item", payload)
	}()
}

// LookupSegments checks flixer-database for cached intro/outro/credits timings.
func (c *Client) LookupSegments(ctx context.Context, kind string, providerIDs map[string]string, season, episode *int) (map[string]models.IntroTimeRange, bool) {
	if !c.CanRead() || len(providerIDs) == 0 {
		return nil, false
	}
	u, err := url.Parse(c.endpoint + "/v1/segments")
	if err != nil {
		return nil, false
	}
	params := u.Query()
	if kind != "" {
		params.Set("kind", kind)
	}
	if kind == models.ItemEpisode && season != nil && episode != nil {
		params.Set("season", strconv.Itoa(*season))
		params.Set("episode", strconv.Itoa(*episode))
	}
	for k, v := range providerIDs {
		if v != "" {
			params.Set(strings.ToLower(k), v)
		}
	}
	u.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("Authorization", "Bearer "+c.entitlementsToken)
	resp, err := c.readHTTP.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	var out struct {
		Segments []struct {
			SegmentType string `json:"segmentType"`
			StartMs     int    `json:"startMs"`
			EndMs       int    `json:"endMs"`
		} `json:"segments"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || len(out.Segments) == 0 {
		return nil, false
	}
	res := make(map[string]models.IntroTimeRange, len(out.Segments))
	for _, seg := range out.Segments {
		if seg.SegmentType != "" && seg.EndMs > seg.StartMs {
			key := seg.SegmentType
			if key == "outro" {
				key = "credits"
			}
			if _, exists := res[key]; !exists {
				res[key] = models.IntroTimeRange{StartMs: int64(seg.StartMs), EndMs: int64(seg.EndMs)}
			}
		}
	}
	return res, len(res) > 0
}

// ContributeSegmentsAsync sends fetched intro/credits segments to flixer-database in the background.
func (c *Client) ContributeSegmentsAsync(kind string, providerIDs map[string]string, season, episode *int, segments map[string]models.IntroTimeRange) {
	if !c.CanContribute() || len(providerIDs) == 0 || len(segments) == 0 {
		return
	}
	idsCopy := make(map[string]string, len(providerIDs))
	for k, v := range providerIDs {
		if v != "" {
			idsCopy[k] = v
		}
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var segList []map[string]any
		for segType, rng := range segments {
			if rng.EndMs <= rng.StartMs {
				continue
			}
			normType := segType
			if normType == "credits" {
				normType = "outro"
			}
			segList = append(segList, map[string]any{
				"segmentType": normType,
				"startMs":     rng.StartMs,
				"endMs":       rng.EndMs,
				"source":      "theintrodb",
			})
		}
		if len(segList) == 0 {
			return
		}
		payload := map[string]any{
			"instanceId": c.instanceID,
			"kind":       kind,
			"segments":   segList,
		}
		if kind == models.ItemEpisode && season != nil && episode != nil {
			payload["parentExternalIds"] = idsCopy
			payload["seasonNumber"] = *season
			payload["episodeNumber"] = *episode
		} else {
			payload["externalIds"] = idsCopy
		}
		c.postJSON(ctx, "/v1/contribute/item", payload)
	}()
}

func (c *Client) postJSON(ctx context.Context, path string, payload any) {
	body, err := json.Marshal(payload)
	if err != nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+path, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if c.instanceID != "" {
		req.Header.Set("X-Flixer-Instance-ID", c.instanceID)
	}
	resp, err := c.writeHTTP.Do(req)
	if err == nil {
		resp.Body.Close()
	}
}

func (c *Client) contributePeople(ctx context.Context, cast, crew []models.Person) {
	seen := map[string]bool{}
	count := 0
	for _, list := range [][]models.Person{cast, crew} {
		for _, p := range list {
			name := strings.TrimSpace(p.Name)
			key := strings.ToLower(name)
			if name == "" || seen[key] {
				continue
			}
			seen[key] = true
			count++
			if count > 15 {
				return
			}
			res := &providers.Result{
				IDs:  map[string]string{"person_name": key},
				Meta: models.Metadata{Title: name},
			}
			existing, found := c.lookupPersonEntry(ctx, name)
			var personID string
			if found {
				personID = existing.ID
			} else {
				personID = c.contributeItem(ctx, "person", res)
			}
			if personID == "" {
				continue
			}
			if found && len(existing.Images) > 0 {
				continue
			}
			var remoteURL, localPath string
			for _, candidate := range []string{p.Image, p.FallbackImage} {
				candidate = strings.TrimSpace(candidate)
				if candidate == "" {
					continue
				}
				if strings.HasPrefix(candidate, "http://") || strings.HasPrefix(candidate, "https://") {
					if remoteURL == "" {
						remoteURL = candidate
					}
				} else if localPath == "" {
					localPath = candidate
				}
			}
			if remoteURL != "" {
				c.contributeImages(ctx, personID, []models.Image{{Type: "portrait", URL: remoteURL}})
			} else if localPath != "" {
				if webpBytes, err := readFileAndConvertWebPQ75(localPath); err == nil && len(webpBytes) > 0 {
					sum := sha256.Sum256(webpBytes)
					hashHex := hex.EncodeToString(sum[:])
					if !c.isImageHashStored(ctx, hashHex) {
						c.uploadWebP(ctx, personID, models.Image{Type: "portrait"}, webpBytes, true)
					}
				}
			}
		}
	}
}

type personLookupEntry struct {
	ID       string
	Overview string
	Tagline  string
	Source   string
	URL      string
	Images   []string
}

func (c *Client) lookupPersonEntry(ctx context.Context, name string) (personLookupEntry, bool) {
	if !c.CanRead() || strings.TrimSpace(name) == "" {
		return personLookupEntry{}, false
	}
	for _, kind := range []string{"person", "artist"} {
		u, err := url.Parse(c.endpoint + "/v1/lookup")
		if err != nil {
			continue
		}
		params := u.Query()
		params.Set("kind", kind)
		params.Set("title", strings.TrimSpace(name))
		u.RawQuery = params.Encode()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			continue
		}
		req.Header.Set("Authorization", "Bearer "+c.entitlementsToken)
		resp, err := c.readHTTP.Do(req)
		if err != nil {
			continue
		}
		var out struct {
			ID       string         `json:"id"`
			Overview string         `json:"overview"`
			Tagline  string         `json:"tagline"`
			Extra    map[string]any `json:"extra"`
			Images   []struct {
				URL string `json:"url"`
			} `json:"images"`
		}
		decErr := json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || decErr != nil {
			continue
		}
		src, _ := out.Extra["source"].(string)
		uVal, _ := out.Extra["url"].(string)
		imgs := make([]string, 0, len(out.Images))
		for _, im := range out.Images {
			if strings.TrimSpace(im.URL) != "" {
				imgs = append(imgs, im.URL)
			}
		}
		return personLookupEntry{
			ID:       out.ID,
			Overview: out.Overview,
			Tagline:  out.Tagline,
			Source:   src,
			URL:      uVal,
			Images:   imgs,
		}, true
	}
	return personLookupEntry{}, false
}

// LookupPerson checks flixer-database for a cached person biography and portrait.
func (c *Client) LookupPerson(ctx context.Context, name string) (bio, description, source, urlStr, imageURL string, ok bool) {
	entry, found := c.lookupPersonEntry(ctx, name)
	if !found || strings.TrimSpace(entry.Overview) == "" {
		return "", "", "", "", "", false
	}
	img := ""
	if len(entry.Images) > 0 {
		img = entry.Images[0]
	}
	return entry.Overview, entry.Tagline, entry.Source, entry.URL, img, true
}

// ContributePersonBioAsync sends a fetched person biography and portrait to flixer-database,
// looking up the person first so existing FlixerDB data is never overwritten.
func (c *Client) ContributePersonBioAsync(name, description, biography, source, pageURL, imageURL string) {
	if !c.CanContribute() || strings.TrimSpace(name) == "" || strings.TrimSpace(biography) == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		key := strings.ToLower(strings.TrimSpace(name))
		existing, found := c.lookupPersonEntry(ctx, name)
		if found {
			missingOverview := strings.TrimSpace(existing.Overview) == "" && strings.TrimSpace(biography) != ""
			missingTagline := strings.TrimSpace(existing.Tagline) == "" && strings.TrimSpace(description) != ""
			missingImage := len(existing.Images) == 0 && strings.HasPrefix(imageURL, "http")
			if !missingOverview && !missingTagline && !missingImage {
				return
			}
			personID := existing.ID
			if missingOverview || missingTagline {
				meta := models.Metadata{Title: strings.TrimSpace(name)}
				if missingTagline {
					meta.Tagline = description
				}
				if missingOverview {
					meta.Overview = biography
				}
				if id := c.contributeItem(ctx, "person", &providers.Result{
					IDs:  map[string]string{"person_name": key},
					Meta: meta,
				}); id != "" {
					personID = id
				}
			}
			if personID != "" && missingImage {
				c.contributeImages(ctx, personID, []models.Image{{Type: "portrait", URL: imageURL}})
			}
			return
		}
		res := &providers.Result{
			IDs: map[string]string{"person_name": key},
			Meta: models.Metadata{
				Title:    strings.TrimSpace(name),
				Tagline:  description,
				Overview: biography,
			},
		}
		personID := c.contributeItem(ctx, "person", res)
		if personID != "" && strings.HasPrefix(imageURL, "http") {
			c.contributeImages(ctx, personID, []models.Image{{Type: "portrait", URL: imageURL}})
		}
	}()
}

// ContributeVideosAsync sends YouTube trailer/teaser/theme links for a media item to flixer-database.
func (c *Client) ContributeVideosAsync(kind string, providerIDs map[string]string, title string, year int, videos []VideoContribution) {
	if !c.CanContribute() || len(providerIDs) == 0 || len(videos) == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		payload := map[string]any{
			"instanceId":  c.instanceID,
			"kind":        kind,
			"title":       title,
			"year":        year,
			"externalIds": providerIDs,
			"videos":      videos,
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+"/v1/contribute/item", bytes.NewReader(body))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		if c.instanceID != "" {
			req.Header.Set("X-Flixer-Instance-ID", c.instanceID)
		}
		resp, err := c.writeHTTP.Do(req)
		if err == nil {
			resp.Body.Close()
		}
	}()
}
