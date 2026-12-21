package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/hibiken/asynq"

	"github.com/flixermedia/flixer-indexer/internal/config"
	"github.com/flixermedia/flixer-indexer/internal/introdb"
	"github.com/flixermedia/flixer-indexer/internal/models"
	"github.com/flixermedia/flixer-indexer/internal/theintrodb"
)

const (
	introBackfillPageSize    = 250
	introRateLimitRetryDelay = time.Hour
	introSpacingWaitMax      = 5 * time.Second
	introMaxRetry            = 8
)

func (p *Pipeline) acquireIntroPermit(ctx context.Context, provider string) (time.Duration, error) {
	for {
		delay, err := p.introPermit(ctx, provider)
		if err != nil || delay == 0 || delay > introSpacingWaitMax {
			return delay, err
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

func (p *Pipeline) enqueueIntroCandidate(ctx context.Context, queue, taskType string, candidate models.IntroSyncCandidate) (bool, error) {
	if p.hasQueuedIntroTask(queue, taskType, candidate.ID) {
		return false, nil
	}
	return p.Enqueue(ctx, queue, taskType, candidate, introMaxRetry)
}

func (p *Pipeline) queueIntroSync(ctx context.Context, item models.Item, itemID string) {
	if !p.introSyncEnabled() || itemID == "" {
		return
	}
	queue, taskType := "", ""
	switch item.Type {
	case models.ItemMovie:
		queue, taskType = config.QueueIntroMovies, TypeIntroMovie
	case models.ItemEpisode:
		queue, taskType = config.QueueIntroEpisodes, TypeIntroEpisode
	default:
		return
	}
	candidate := models.IntroSyncCandidate{ID: itemID, Type: item.Type, ProviderIDs: item.ProviderIDs}
	if item.Technical != nil && item.Technical.Duration > 0 {
		candidate.DurationMs = int64(item.Technical.Duration * 1000)
	}
	if item.Type == models.ItemEpisode {
		candidate.ProviderIDs = item.ParentProviderIDs
		candidate.Season, candidate.Episode = item.SeasonNumber, item.EpisodeNumber
	}
	if _, err := p.enqueueIntroCandidate(ctx, queue, taskType, candidate); err != nil {
		p.logger(ctx).Warn("could not queue intro timing sync", "item", itemID, "type", item.Type, "error", err)
	}
}

func (p *Pipeline) handleIntroMovie(ctx context.Context, task *asynq.Task) error {
	return p.handleIntroSync(ctx, task, models.ItemMovie)
}

func (p *Pipeline) handleIntroEpisode(ctx context.Context, task *asynq.Task) error {
	return p.handleIntroSync(ctx, task, models.ItemEpisode)
}

func (p *Pipeline) handleIntroSync(ctx context.Context, task *asynq.Task, itemType string) error {
	if !p.introSyncEnabled() {
		return nil
	}
	var candidate models.IntroSyncCandidate
	if err := json.Unmarshal(task.Payload(), &candidate); err != nil || candidate.ID == "" || candidate.Type != itemType {
		return fmt.Errorf("bad intro timing task payload: %w", asynq.SkipRetry)
	}
	existing, err := p.Client.ExistingIntroSegments(ctx, candidate.ID)
	if err != nil {
		return fmt.Errorf("check existing intro timings for %s: %w", candidate.ID, err)
	}
	if existing["intro"] || existing["credits"] {
		p.logger(ctx).Info("intro timing sync skipped; segment results already exist", "item", candidate.ID, "type", itemType)
		return nil
	}
	missKey, err := introMissKey(candidate, p.introDBEnabled.Load(), p.introDBFallbackEnabled.Load())
	if err != nil {
		return fmt.Errorf("prepare intro lookup cache key: %w", err)
	}
	if p.TaskLocks != nil {
		missing, err := p.TaskLocks.Exists(ctx, missKey).Result()
		if err != nil {
			return fmt.Errorf("check intro lookup cache: %w", err)
		}
		if missing > 0 {
			return nil
		}
	}
	segments := map[string]models.IntroTimeRange{}
	lookedUp := false
	fromFlixerDB := false
	if hasAddress(candidate.ProviderIDs) && (itemType == models.ItemMovie || candidate.Season != nil && candidate.Episode != nil) {
		if reg := p.Registry(); reg != nil {
			if db := reg.FlixerDB(); db != nil && db.CanRead() {
				if hit, ok := db.LookupSegments(ctx, itemType, candidate.ProviderIDs, candidate.Season, candidate.Episode); ok {
					segments = hit
					fromFlixerDB = true
				}
			}
		}
	}
	if !fromFlixerDB && hasAddress(candidate.ProviderIDs) && (itemType == models.ItemMovie || candidate.Season != nil && candidate.Episode != nil) {
		var primaryErr error
		if p.introDBEnabled.Load() {
			if p.IntroDB == nil {
				primaryErr = errors.New("TheIntroDB client is unavailable")
			} else {
				delay, err := p.acquireIntroPermit(ctx, "theintrodb")
				if err != nil {
					return err
				}
				if delay > 0 {
					primaryErr = deferredIntro(max(delay, 30*time.Second))
				} else {
					lookedUp = true
					segments, primaryErr = p.IntroDB.GetMedia(ctx, candidate)
					if errors.Is(primaryErr, theintrodb.ErrRateLimited) {
						delay, err = p.introCooldown(ctx, "theintrodb", primaryErr)
						if err != nil {
							return err
						}
						primaryErr = deferredIntro(delay)
					}
				}
			}
		}
		primaryRateLimited := errors.Is(primaryErr, errIntroDeferred)
		if primaryErr != nil && !primaryRateLimited {
			p.logger(ctx).Warn("TheIntroDB lookup failed; trying IntroDB fallback", "item", candidate.ID, "error", primaryErr)
		}

		needsFallback := p.introDBFallbackEnabled.Load() &&
			candidate.ProviderIDs["imdb"] != "" &&
			(primaryErr != nil || segments["intro"].EndMs == 0 || segments["credits"].EndMs == 0)
		if primaryRateLimited && !needsFallback {
			return primaryErr
		}
		if needsFallback {
			if p.IntroDBFallback == nil {
				err := errors.New("IntroDB fallback client is unavailable")
				return err
			}
			delay, err := p.acquireIntroPermit(ctx, "introdb")
			if err != nil {
				return err
			}
			if delay > 0 {
				return deferredIntro(max(delay, 30*time.Second))
			}
			lookedUp = true
			fallbackSegments, err := p.IntroDBFallback.GetMedia(ctx, candidate)
			if err != nil {
				if errors.Is(err, introdb.ErrRateLimited) {
					delay, cooldownErr := p.introCooldown(ctx, "introdb", err)
					if cooldownErr != nil {
						return cooldownErr
					}
					return deferredIntro(delay)
				}
				return fmt.Errorf("IntroDB fallback lookup failed: %w", err)
			}
			if primaryRateLimited && len(fallbackSegments) == 0 {
				return primaryErr
			}
			if primaryErr != nil && len(fallbackSegments) == 0 {
				return fmt.Errorf("TheIntroDB lookup failed and IntroDB had no timings: %w", primaryErr)
			}
			if segments == nil {
				segments = make(map[string]models.IntroTimeRange, len(fallbackSegments))
			}
			for name, segment := range fallbackSegments {
				if segments[name].EndMs == 0 {
					segments[name] = segment
				}
			}
			if primaryErr != nil && !primaryRateLimited {
				p.logger(ctx).Info("IntroDB fallback recovered intro timings after TheIntroDB failed", "item", candidate.ID)
			}
		} else if primaryErr != nil {
			return primaryErr
		}
	}
	if err := p.Client.UpsertIntroSegments(ctx, models.IntroSegmentUpdate{ItemID: candidate.ID, Segments: segments}); err != nil {
		return err
	}
	if !fromFlixerDB && len(segments) > 0 {
		if reg := p.Registry(); reg != nil {
			if db := reg.FlixerDB(); db != nil {
				db.ContributeSegmentsAsync(itemType, candidate.ProviderIDs, candidate.Season, candidate.Episode, segments)
			}
		}
	}
	if len(segments) == 0 && lookedUp && p.TaskLocks != nil {
		if err := p.TaskLocks.Set(ctx, missKey, "1", introMissTTL).Err(); err != nil {
			return fmt.Errorf("save intro lookup miss: %w", err)
		}
	}
	return nil
}

func hasAddress(ids map[string]string) bool {
	for _, name := range []string{"tvdb", "tmdb", "imdb"} {
		if ids[name] != "" {
			return true
		}
	}
	return false
}

// RunIntroBackfill queues already indexed movies and episodes on startup and
// periodically thereafter. Enabling the provider wakes the backfill immediately.
func (p *Pipeline) RunIntroBackfill(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 12 * time.Hour
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	p.queueExistingIntroData(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.introSyncWake:
			if p.introSyncEnabled() {
				p.queueExistingIntroData(ctx)
			}
		case <-ticker.C:
			p.queueExistingIntroData(ctx)
		}
	}
}

func (p *Pipeline) queueExistingIntroData(ctx context.Context) {
	if !p.introSyncEnabled() {
		return
	}
	for _, itemType := range []string{models.ItemMovie, models.ItemEpisode} {
		if _, err := p.QueueIntroBackfill(ctx, "", itemType); err != nil {
			p.Log.Warn("TheIntroDB backfill failed", "type", itemType, "error", err)
		}
	}
}

// QueueIntroBackfill schedules provider timing lookups for indexed items, optionally limited to one library.
func (p *Pipeline) QueueIntroBackfill(ctx context.Context, libraryID, itemType string) (int, error) {
	if !p.introSyncEnabled() {
		return 0, errors.New("intro segment providers are disabled")
	}
	if itemType != models.ItemMovie && itemType != models.ItemEpisode {
		return 0, fmt.Errorf("unsupported intro segment type %q", itemType)
	}
	queue, taskType := config.QueueIntroMovies, TypeIntroMovie
	if itemType == models.ItemEpisode {
		queue, taskType = config.QueueIntroEpisodes, TypeIntroEpisode
	}
	queued := 0
	cursor := ""
	for {
		items, next, err := p.Client.IntroSyncCandidates(ctx, itemType, libraryID, cursor, introBackfillPageSize)
		if err != nil {
			return queued, fmt.Errorf("load %s intro candidates: %w", itemType, err)
		}
		for _, candidate := range items {
			if candidate.Type != itemType || candidate.ID == "" {
				continue
			}
			added, err := p.enqueueIntroCandidate(ctx, queue, taskType, candidate)
			if err != nil {
				return queued, fmt.Errorf("queue intro timing for %s: %w", candidate.ID, err)
			}
			if added {
				queued++
			}
		}
		if next == "" || next == cursor || len(items) == 0 {
			break
		}
		cursor = next
	}
	return queued, nil
}
