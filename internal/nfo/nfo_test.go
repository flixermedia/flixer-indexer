package nfo

import "testing"

func TestParseMovie(t *testing.T) {
	data, err := Parse([]byte(`<?xml version="1.0" encoding="utf-8" standalone="yes"?>
<movie>
  <title>Inception</title>
  <originaltitle>Inception</originaltitle>
  <year>2010</year>
  <plot>A thief who steals secrets.</plot>
  <runtime>148 min</runtime>
  <mpaa>PG-13</mpaa>
  <genre>Action</genre><genre>Sci-Fi</genre>
  <studio>Warner Bros.</studio>
  <director>Christopher Nolan</director>
  <set><name>Nolan Collection</name></set>
  <uniqueid type="imdb" default="true">tt1375666</uniqueid>
  <uniqueid type="tmdb">27205</uniqueid>
  <ratings><rating name="imdb" max="10"><value>8.8</value></rating></ratings>
  <actor><name>Leonardo DiCaprio</name><role>Cobb</role><order>0</order></actor>
</movie>
https://www.themoviedb.org/movie/27205`))
	if err != nil {
		t.Fatal(err)
	}
	m := data.Metadata
	if m.Title != "Inception" || m.Year != 2010 || m.Runtime != 148 || m.ContentRating != "PG-13" || m.Collection != "Nolan Collection" {
		t.Errorf("metadata = %+v", m)
	}
	if data.IDs["imdb"] != "tt1375666" || data.IDs["tmdb"] != "27205" {
		t.Errorf("ids = %v", data.IDs)
	}
	if m.Ratings["imdb"] != 8.8 || len(m.Cast) != 1 || m.Cast[0].Role != "Cobb" {
		t.Errorf("ratings/cast = %v / %+v", m.Ratings, m.Cast)
	}
	if len(m.Crew) != 1 || m.Crew[0].Type != "director" {
		t.Errorf("crew = %+v", m.Crew)
	}
	if !data.Complete() {
		t.Error("expected NFO to be complete")
	}
}

func TestParseEpisode(t *testing.T) {
	data, err := Parse([]byte("\xef\xbb\xbf<episodedetails><title>Pilot</title><season>1</season><episode>2</episode><aired>2008-01-20</aired></episodedetails>"))
	if err != nil {
		t.Fatal(err)
	}
	if data.Season == nil || *data.Season != 1 || data.Episode == nil || *data.Episode != 2 {
		t.Errorf("season/episode = %v/%v", data.Season, data.Episode)
	}
	if data.Metadata.Year != 2008 || data.Complete() {
		t.Errorf("metadata = %+v", data.Metadata)
	}
}

func TestParseAlbum(t *testing.T) {
	data, err := Parse([]byte(`<?xml version="1.0" encoding="utf-8" standalone="yes"?>
<album>
  <title>The Visitors</title>
  <year>2012</year>
  <review>Eighth studio album by ABBA.</review>
  <genre>Pop</genre>
  <artist>ABBA</artist>
  <albumartist>ABBA</albumartist>
  <musicbrainzalbumid>5fe0dbc4-6da4-43d4-80e6-09a4e204b31b</musicbrainzalbumid>
  <musicbrainzalbumartistid>89ad4ac3-39f7-470e-963a-56509c546377</musicbrainzalbumartistid>
  <musicbrainzreleasegroupid>76bb9f69-b5c1-31be-9bbf-b4b3d98988b0</musicbrainzreleasegroupid>
  <audiodbalbumid>2109873</audiodbalbumid>
  <discogsid>618301</discogsid>
</album>`))
	if err != nil {
		t.Fatal(err)
	}
	if data.Metadata.AlbumArtist != "ABBA" || data.Metadata.Artist != "ABBA" {
		t.Errorf("artists = %+v", data.Metadata)
	}
	if data.IDs["musicbrainz"] != "5fe0dbc4-6da4-43d4-80e6-09a4e204b31b" ||
		data.IDs["musicbrainzAlbumArtist"] != "89ad4ac3-39f7-470e-963a-56509c546377" ||
		data.IDs["musicbrainzReleaseGroup"] != "76bb9f69-b5c1-31be-9bbf-b4b3d98988b0" ||
		data.IDs["audiodb"] != "2109873" ||
		data.IDs["discogs"] != "618301" {
		t.Errorf("ids = %v", data.IDs)
	}
	if !data.Complete() {
		t.Error("expected album NFO to be complete")
	}

	noReview, err := Parse([]byte(`<?xml version="1.0" encoding="utf-8" standalone="yes"?>
<album>
  <review />
  <outline />
  <title>Classic</title>
  <year>1971</year>
  <genre>Soul</genre>
  <artist>Michael Jackson</artist>
  <albumartist>Michael Jackson</albumartist>
  <musicbrainzalbumid>0fb0c90e-1d03-415d-aaed-10f3bb2c235e</musicbrainzalbumid>
</album>`))
	if err != nil {
		t.Fatal(err)
	}
	if !noReview.Complete() {
		t.Error("expected album NFO without review/outline to be complete")
	}
}

func TestParseGarbage(t *testing.T) {
	if _, err := Parse([]byte("not xml at all")); err == nil {
		t.Error("expected an error")
	}
}
