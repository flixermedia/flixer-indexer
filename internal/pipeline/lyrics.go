package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/hibiken/asynq"

	"github.com/flixermedia/flixer-indexer/internal/config"
	"github.com/flixermedia/flixer-indexer/internal/flixerclient"
	"github.com/flixermedia/flixer-indexer/internal/lyrics"
	"github.com/flixermedia/flixer-indexer/internal/models"
)

// lyricsRetries is high because lrclib's rate limits and outages are temporary.
const (
	lyricsRetries           = 8
	lyricsRequestInterval   = time.Second
	lyricsSpacingWaitMax    = 5 * time.Second
	lyricsRateLimitCooldown = 5 * time.Minute
)

// lyricsTask is one track whose lyrics should be downloaded.
type lyricsTask struct {
	LibraryID string       `json:"libraryId"`
	ItemType  string       `json:"itemType"`
	Path      string       `json:"path"`
	TrackID   string       `json:"trackId"`
	Query     lyrics.Query `json:"query"`
}

// queueLyrics syncs existing lyrics and fetches missing lyrics when enabled.
// Lyrics are optional, so failing to queue only logs.
func (p *Pipeline) queueLyrics(ctx context.Context, item *models.Item, h models.Hints, id string) {
	store := lyrics.StorePath(p.LyricsDir, id)
	hasLyrics := lyrics.Exists(item.Path)
	if !hasLyrics && store != "" {
		if st, err := os.Stat(store); err == nil && !st.IsDir() && st.Size() > 0 {
			hasLyrics = true
		}
	}
	if !hasLyrics && p.Lyrics == nil {
		return
	}
	m := item.Metadata
	q := lyrics.Query{
		Artist:      firstNonEmpty(m.Artist, h.Artist),
		AlbumArtist: m.AlbumArtist,
		Title:       firstNonEmpty(m.Title, h.Title),
		Album:       firstNonEmpty(m.Album, h.Album),
	}
	if item.Technical != nil {
		q.Duration = item.Technical.Duration
	}
	task := lyricsTask{LibraryID: item.LibraryID, ItemType: item.Type, Path: item.Path, TrackID: id, Query: q}
	if _, err := p.Enqueue(ctx, config.QueueLyrics, TypeLyrics, task, lyricsRetries); err != nil {
		p.logger(ctx).Warn("could not queue lyrics", "path", item.Path, "error", err)
	}
}

func (p *Pipeline) handleLyrics(ctx context.Context, t *asynq.Task) error {
	var task lyricsTask
	if err := json.Unmarshal(t.Payload(), &task); err != nil || task.TrackID == "" || task.Path == "" {
		return fmt.Errorf("bad lyrics payload: %w", asynq.SkipRetry)
	}
	storage := models.StorageCache
	if task.LibraryID != "" {
		if lib, err := p.Library(ctx, task.LibraryID); err == nil {
			storage = lib.ImageStorage
		}
	}
	var found bool
	var err error
	var cachedText string
	if reg := p.Registry(); reg != nil {
		if db := reg.FlixerDB(); db != nil {
			if lrc, ok := db.LookupLyrics(ctx, task.Query.Title, task.Query.Artist, task.Query.Album, int(task.Query.Duration*1000)); ok {
				cachedText = lrc
				found = true
			}
		}
	}
	if !found {
		delay, permitErr := p.acquireLyricsPermit(ctx)
		if permitErr != nil {
			return permitErr
		}
		if delay > 0 {
			return retryAfter(errors.New("lrclib rate limit cooldown active"), delay)
		}
		found, err = lyrics.EnsureInStorage(ctx, p.Lyrics, task.Path, p.LyricsDir, task.TrackID, storage, task.Query)
		if err != nil {
			if isLyricsRateLimitError(err) {
				cooldown, cdErr := p.lyricsCooldown(ctx)
				if cdErr != nil {
					return cdErr
				}
				return retryAfter(err, cooldown)
			}
			p.logger(ctx).Warn("lyrics download failed", "path", task.Path, "error", err)
			return err
		}
	}
	text := cachedText
	if found && text == "" {
		for _, path := range []string{lyrics.Path(task.Path), lyrics.StorePath(p.LyricsDir, task.TrackID)} {
			if path == "" {
				continue
			}
			data, readErr := os.ReadFile(path)
			if readErr == nil {
				text = string(data)
				break
			}
			if !os.IsNotExist(readErr) {
				return fmt.Errorf("read track lyrics: %w", readErr)
			}
		}
		if text == "" {
			return fmt.Errorf("lyrics were reported available but no lyrics file could be read")
		}
		if reg := p.Registry(); reg != nil {
			if db := reg.FlixerDB(); db != nil {
				db.ContributeLyricsAsync(task.Query.Title, task.Query.Artist, task.Query.Album, int(task.Query.Duration*1000), text)
			}
		}
		p.logger(ctx).Info("lyrics ready", "path", task.Path, "id", task.TrackID)
	} else if found {
		p.logger(ctx).Info("lyrics ready from flixer-database", "path", task.Path, "id", task.TrackID)
	} else {
		p.logger(ctx).Info("no synced lyrics found", "path", task.Path)
	}
	if err := p.Client.UpsertItemLyrics(ctx, task.TrackID, text); err != nil {
		if errors.Is(err, flixerclient.ErrPermanent) {
			return fmt.Errorf("%w: %w", err, asynq.SkipRetry)
		}
		return fmt.Errorf("sync track lyrics with flixer: %w", err)
	}
	return nil
}

func isLyricsRateLimitError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "rate limit") || strings.Contains(msg, "429")
}

func (p *Pipeline) acquireLyricsPermit(ctx context.Context) (time.Duration, error) {
	if p.TaskLocks == nil {
		return 0, nil
	}
	const script = `
local wait = redis.call("PTTL", KEYS[1])
if wait > 0 then return wait end
wait = redis.call("PTTL", KEYS[2])
if wait > 0 then return wait end
redis.call("PSETEX", KEYS[2], ARGV[1], "1")
return 0`
	for {
		ms, err := p.TaskLocks.Eval(ctx, script, []string{"flixer:lyrics:cooldown:lrclib", "flixer:lyrics:spacing:lrclib"}, lyricsRequestInterval.Milliseconds()).Int64()
		if err != nil {
			return 0, fmt.Errorf("check lrclib throttle: %w", err)
		}
		delay := time.Duration(ms) * time.Millisecond
		if delay <= 0 || delay > lyricsSpacingWaitMax {
			return delay, nil
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return 0, ctx.Err()
		case <-timer.C:
		}
	}
}

func (p *Pipeline) lyricsCooldown(ctx context.Context) (time.Duration, error) {
	if p.TaskLocks == nil {
		return lyricsRateLimitCooldown, nil
	}
	const script = `
local old = redis.call("PTTL", KEYS[1])
if old < tonumber(ARGV[1]) then redis.call("PSETEX", KEYS[1], ARGV[1], "1") end
return old`
	prev, err := p.TaskLocks.Eval(ctx, script, []string{"flixer:lyrics:cooldown:lrclib"}, lyricsRateLimitCooldown.Milliseconds()).Int64()
	if err != nil {
		return 0, fmt.Errorf("save lrclib cooldown: %w", err)
	}
	if prev <= 0 {
		p.Log.Warn("lrclib rate limited; lyrics lookups temporarily deferred", "retry_after", lyricsRateLimitCooldown)
	}
	return max(lyricsRateLimitCooldown, time.Duration(prev)*time.Millisecond), nil
}
