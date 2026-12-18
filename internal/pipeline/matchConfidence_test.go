package pipeline

import (
	"testing"

	"github.com/flixermedia/flixer-indexer/internal/models"
	"github.com/flixermedia/flixer-indexer/internal/nfo"
)

func TestNfoMatchesWorkRejectsConflictingNfo(t *testing.T) {
	// Conflicting tvshow.nfo (My Hero Academia folder vs Vigilantes NFO)
	vigilantesNfo := &nfo.Data{
		Metadata: models.Metadata{
			Title:         "My Hero Academia: Vigilantes",
			OriginalTitle: "ヴィジランテ -僕のヒーローアカデミア ILLEGALS-",
		},
	}
	if tvshowNfoMatchesSeries("My Hero Academia", vigilantesNfo) {
		t.Fatal("expected tvshowNfoMatchesSeries to reject Vigilantes NFO for My Hero Academia folder")
	}
	if !tvshowNfoMatchesSeries("My Hero Academia - Vigilantes", vigilantesNfo) {
		t.Fatal("expected tvshowNfoMatchesSeries to accept Vigilantes NFO for Vigilantes folder")
	}

	// Conflicting episode NFO (Friends S06E23 The One with the Ring vs The One with the Proposal)
	season := 6
	episode := 23
	proposalNfo := &nfo.Data{
		Metadata: models.Metadata{
			Title:         "The One with the Proposal",
			OriginalTitle: "The One with the Proposal (1)",
		},
		Season:  &season,
		Episode: &episode,
	}
	work := models.Work{
		Item: models.Item{
			Type:          models.ItemEpisode,
			SeasonNumber:  &season,
			EpisodeNumber: &episode,
		},
		Hints: models.Hints{
			Title: "The One with the Ring",
		},
	}
	if nfoMatchesWork(work, proposalNfo) {
		t.Fatal("expected nfoMatchesWork to reject conflicting episode title")
	}

	// Matching episode NFO
	ringNfo := &nfo.Data{
		Metadata: models.Metadata{Title: "The One with the Ring"},
		Season:   &season,
		Episode:  &episode,
	}
	if !nfoMatchesWork(work, ringNfo) {
		t.Fatal("expected nfoMatchesWork to accept matching episode NFO")
	}
}
