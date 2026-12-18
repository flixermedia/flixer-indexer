// Package models holds the structs shared between the indexer's packages and
// the JSON contract spoken with flixer.
package models

// Library types, mirroring flixer's media library types.
const (
	LibraryMovies     = "movies"
	LibraryTVShows    = "tvshows"
	LibraryMusic      = "music"
	LibraryHomeVideos = "homevideos"
	LibraryBooks      = "books"
	LibraryMixed      = "mixed"
)

// Item types produced by the indexer.
const (
	ItemMovie   = "movie"
	ItemSeries  = "series"
	ItemSeason  = "season"
	ItemEpisode = "episode"
	ItemAlbum     = "album"
	ItemTrack     = "track"
	ItemBook      = "book"
	ItemAudiobook = "audiobook"
	ItemVideo     = "video"
)

const (
	MatchConfidenceUnknown      = "unknown"
	MatchConfidenceHigh         = "high"
	MatchConfidenceMedium       = "medium"
	MatchConfidenceLow          = "low"
	MatchConfidenceUnidentified = "unidentified"
)

// Image storage policies.
const (
	StorageAlongside = "alongside"
	StorageCache     = "cache"
)

// Image types.
const (
	ImagePoster   = "poster"
	ImageBackdrop = "backdrop"
	ImageLogo     = "logo"
	ImageBanner   = "banner"
	ImageThumb    = "thumb"
	ImageDisc     = "disc"
	ImageBack     = "back"
)

// Folder is one folder of a library. AbsolutePath is where the folder lives
// on disk for this process; RootID and Path identify it inside flixer.
type Folder struct {
	RootID       string `json:"rootId"`
	Path         string `json:"path"`
	AbsolutePath string `json:"absolutePath"`
}

// Library is a media library declared by an admin in flixer.
type Library struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	Type              string   `json:"type"`
	ImageStorage      string   `json:"imageStorage"`
	IgnoreLocalImages bool     `json:"ignoreLocalImages"`
	Providers         []string `json:"providers,omitempty"`
	Folders           []Folder `json:"folders"`
}

// ProviderSetting is one provider's configuration from flixer.
type ProviderSetting struct {
	Enabled bool   `json:"enabled"`
	APIKey  string `json:"apiKey,omitempty"`
	AppID   string `json:"appId,omitempty"`
}

// IntroSyncCandidate is one existing media row from Flixer's paged backfill feed.
type IntroSyncCandidate struct {
	ID          string            `json:"id"`
	Type        string            `json:"type"`
	ProviderIDs map[string]string `json:"providerIds"`
	DurationMs  int64             `json:"durationMs,omitempty"`
	Season      *int              `json:"season,omitempty"`
	Episode     *int              `json:"episode,omitempty"`
}

// ScanState is the persisted file identity used to skip unchanged full-scan work.
type ScanState struct {
	ID              string `json:"id"`
	Path            string `json:"path"`
	SizeBytes       *int64 `json:"sizeBytes"`
	ModifiedAt      string `json:"modifiedAt"`
	NFOPresent      bool   `json:"nfoPresent"`
	LocalImagesUsed bool   `json:"localImagesUsed"`
	MatchConfidence string `json:"matchConfidence"`
}

// IntroTimeRange is one TheIntroDB timestamp, in milliseconds.
type IntroTimeRange struct {
	StartMs int64 `json:"startMs"`
	EndMs   int64 `json:"endMs"`
}

// IntroSegmentUpdate replaces the provider-owned timings for one indexed item.
type IntroSegmentUpdate struct {
	ItemID   string                    `json:"itemId"`
	Segments map[string]IntroTimeRange `json:"segments"`
}

type ExistingIntroSegments map[string]bool

// SubtitleSettings configures OpenSubtitles.
type SubtitleSettings struct {
	APIKey    string   `json:"apiKey,omitempty"`
	Username  string   `json:"username,omitempty"`
	Password  string   `json:"password,omitempty"`
	Languages []string `json:"languages,omitempty"`
	AutoFetch bool     `json:"autoFetch"`
}

// Settings is the dynamic configuration flixer owns.
type TranscodingSettings struct {
	HWAccel    string   `json:"hwAccel"`
	GPUDevices []string `json:"gpuDevices"`
}

// TrickplaySettings configures trickplay sprite sheet generation and hardware acceleration.
type TrickplaySettings struct {
	Enabled         bool     `json:"enabled"`
	IntervalSeconds int      `json:"intervalSeconds"`
	Width           int      `json:"width"`
	Columns         int      `json:"columns"`
	Rows            int      `json:"rows"`
	JPEGQuality     int      `json:"jpegQuality"`
	HardwareMode    string   `json:"hardwareMode"`
	HWAccel         string   `json:"hwAccel"`
	GPUDevices      []string `json:"gpuDevices"`
}

type FlixerDatabaseSettings struct {
	ContributeEnabled *bool  `json:"contributeEnabled,omitempty"`
	ReadEnabled       bool   `json:"readEnabled"`
	RequireComplete   *bool  `json:"requireComplete,omitempty"`
	EndpointURL       string `json:"endpointUrl,omitempty"`
	EntitlementsToken string `json:"entitlementsToken,omitempty"`
	InstanceID        string `json:"instanceId,omitempty"`
}

type Settings struct {
	Providers      map[string]ProviderSetting `json:"providers"`
	Concurrency    map[string]int             `json:"concurrency"`
	Language       string                     `json:"language,omitempty"`
	Subtitles      *SubtitleSettings          `json:"subtitles,omitempty"`
	Themes         *ThemeSettings             `json:"themes,omitempty"`
	Trickplay      *TrickplaySettings         `json:"trickplay,omitempty"`
	Transcoding    *TranscodingSettings       `json:"transcoding,omitempty"`
	Plugins        []PluginModule             `json:"plugins,omitempty"`
	FlixerDatabase *FlixerDatabaseSettings    `json:"flixerDatabase,omitempty"`
}

// PluginModule contains the enabled WASI entry points shared by Flixer at DATA_PATH/plugins/installed.
type PluginModule struct {
	ID            string   `json:"id"`
	Version       string   `json:"version"`
	Entry         string   `json:"entry"`
	BackendEntry  string   `json:"backendEntry,omitempty"`
	StreamerEntry string   `json:"streamerEntry,omitempty"`
	Capabilities  []string `json:"capabilities,omitempty"`
}

// PluginRuntimeStatus is the indexer's last settings-reload result for one module.
type PluginRuntimeStatus struct {
	ID      string                        `json:"id"`
	State   string                        `json:"state"`
	Error   string                        `json:"error,omitempty"`
	Targets map[string]PluginTargetStatus `json:"targets,omitempty"`
}

type PluginTargetStatus struct {
	State string `json:"state"`
	Error string `json:"error,omitempty"`
}

// ThemeSettings switches ThemerrDB theme-song downloads on.
type ThemeSettings struct {
	Enabled bool `json:"enabled"`
}

// Person is a cast or crew member.
type Person struct {
	Name          string `json:"name"`
	Type          string `json:"type"` // actor, director, writer, producer, composer, ...
	Role          string `json:"role,omitempty"`
	Order         int    `json:"order,omitempty"`
	Image         string `json:"image,omitempty"`
	FallbackImage string `json:"fallbackImage,omitempty"`
}

// Metadata is the descriptive information about an item.
type Metadata struct {
	Title         string             `json:"title,omitempty"`
	OriginalTitle string             `json:"originalTitle,omitempty"`
	SortTitle     string             `json:"sortTitle,omitempty"`
	Overview      string             `json:"overview,omitempty"`
	Tagline       string             `json:"tagline,omitempty"`
	Year          int                `json:"year,omitempty"`
	PremiereDate  string             `json:"premiereDate,omitempty"`
	Runtime       int                `json:"runtime,omitempty"` // minutes
	Genres        []string           `json:"genres,omitempty"`
	Studios       []string           `json:"studios,omitempty"`
	Tags          []string           `json:"tags,omitempty"`
	Cast          []Person           `json:"cast,omitempty"`
	Crew          []Person           `json:"crew,omitempty"`
	Ratings       map[string]float64 `json:"ratings,omitempty"`
	ContentRating string             `json:"contentRating,omitempty"`
	Status        string             `json:"status,omitempty"`
	Language      string             `json:"language,omitempty"`
	Country       string             `json:"country,omitempty"`
	Collection    string             `json:"collection,omitempty"`
	Artist        string             `json:"artist,omitempty"`
	AlbumArtist   string             `json:"albumArtist,omitempty"`
	Album         string             `json:"album,omitempty"`
	Label         string             `json:"label,omitempty"`
	TrackNumber   int                `json:"trackNumber,omitempty"`
	DiscNumber    int                `json:"discNumber,omitempty"`
	TotalTracks   int                `json:"totalTracks,omitempty"`
	TotalSeasons  int                `json:"totalSeasons,omitempty"`
	TotalEpisodes int                `json:"totalEpisodes,omitempty"`
	Author        string             `json:"author,omitempty"`
	Narrator      string             `json:"narrator,omitempty"`
	ISBN          string             `json:"isbn,omitempty"`
	Format        string             `json:"format,omitempty"`
}

// Image is an artwork file. Path is set once the file is on disk; URL is a
// remote candidate that has not been downloaded yet.
type Image struct {
	Type     string  `json:"type"`
	Path     string  `json:"path,omitempty"`
	URL      string  `json:"url,omitempty"`
	Provider string  `json:"provider"`
	Width    int     `json:"width,omitempty"`
	Height   int     `json:"height,omitempty"`
	Language string  `json:"language,omitempty"`
	Score    float64 `json:"score,omitempty"`
	Season   *int    `json:"season,omitempty"`
}

// Technical is the ffprobe-derived description of a media file.
type Technical struct {
	Container         string    `json:"container,omitempty"`
	Duration          float64   `json:"duration,omitempty"` // seconds
	Bitrate           int64     `json:"bitrate,omitempty"`
	VideoCodec        string    `json:"videoCodec,omitempty"`
	AudioCodec        string    `json:"audioCodec,omitempty"`
	Width             int       `json:"width,omitempty"`
	Height            int       `json:"height,omitempty"`
	FrameRate         float64   `json:"frameRate,omitempty"`
	HDR               string    `json:"hdr,omitempty"`
	AudioChannels     int       `json:"audioChannels,omitempty"`
	BitDepth          int       `json:"bitDepth,omitempty"`
	SampleRate        int       `json:"sampleRate,omitempty"`
	AudioLanguages    []string  `json:"audioLanguages,omitempty"`
	SubtitleLanguages []string  `json:"subtitleLanguages,omitempty"`
	Chapters          []Chapter `json:"chapters,omitempty"`
}

// Chapter is a named span of a video, in seconds, from the container's chapter list.
type Chapter struct {
	Title string  `json:"title"`
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

// Item is what the indexer persists through flixer.
type Item struct {
	LibraryID    string   `json:"libraryId"`
	Type         string   `json:"type"`
	Path         string   `json:"path"`
	UpdateFields []string `json:"updateFields,omitempty"`
	ParentPath   string   `json:"parentPath,omitempty"`
	SeriesPath   string   `json:"seriesPath,omitempty"`
	// ExternalKey is a rename-proof identity (e.g. "tmdb:1234:s1:e2"), or
	// "path:<path>" when the item is unidentified. ParentExternalKey names the
	// parent the same way; ParentProviderIDs lets flixer match a series whose
	// own key differs (e.g. identified by a different provider).
	ExternalKey       string            `json:"externalKey"`
	ParentExternalKey string            `json:"parentExternalKey,omitempty"`
	ParentProviderIDs map[string]string `json:"parentProviderIds,omitempty"`
	RootID            string            `json:"rootId,omitempty"`
	RelativePath      string            `json:"relativePath,omitempty"`
	SeasonNumber      *int              `json:"seasonNumber,omitempty"`
	EpisodeNumber     *int              `json:"episodeNumber,omitempty"`
	EpisodeEnd        *int              `json:"episodeEndNumber,omitempty"`
	ProviderIDs       map[string]string `json:"providerIds"`
	MatchConfidence   string            `json:"matchConfidence,omitempty"`
	MatchEvidence     string            `json:"matchEvidence,omitempty"`
	ContentHash       string            `json:"contentHash,omitempty"`
	Metadata          Metadata          `json:"metadata"`
	Images            []Image           `json:"images"`
	Technical         *Technical        `json:"technical,omitempty"`
	SizeBytes         int64             `json:"sizeBytes,omitempty"`
	ModifiedAt        string            `json:"modifiedAt,omitempty"`
	NFOPresent        bool              `json:"nfoPresent"`
	LocalImagesUsed   bool              `json:"localImagesUsed"`
}

// Hints are what the filesystem told us before any provider was asked.
type Hints struct {
	Title       string            `json:"title,omitempty"`
	Year        int               `json:"year,omitempty"`
	SeriesTitle  string            `json:"seriesTitle,omitempty"`
	SeriesYear   int               `json:"seriesYear,omitempty"`
	SeriesPath   string            `json:"seriesPath,omitempty"`
	SeriesIDs    map[string]string `json:"seriesIds,omitempty"`
	EpisodeOrder string            `json:"episodeOrder,omitempty"`
	Artist       string            `json:"artist,omitempty"`
	Album       string            `json:"album,omitempty"`
}

// Work is the payload carried between pipeline stages for a single item.
type Work struct {
	Item  Item     `json:"item"`
	Hints Hints    `json:"hints"`
	Jobs  []string `json:"jobs,omitempty"`
	Force bool     `json:"force,omitempty"`
	// Priority keeps a manual-ID rescan ahead of ordinary work at each stage.
	Priority bool `json:"priority,omitempty"`
	// NFOComplete means local metadata is enough to skip remote lookups.
	NFOComplete bool `json:"nfoComplete,omitempty"`
	// ManualMatch requires metadata to be resolved using the administrator's provider IDs.
	ManualMatch bool `json:"manualMatch,omitempty"`
	// Untracked work (single-item refreshes) does not count toward scan progress.
	Untracked bool `json:"untracked,omitempty"`
	// DisableProviderLookups skips external metadata, image, and lyrics provider lookups.
	DisableProviderLookups bool `json:"disableProviderLookups,omitempty"`
	// RequireCompleteMatch skips adding items to Flixer unless they have complete metadata.
	RequireCompleteMatch bool `json:"requireCompleteMatch,omitempty"`
	// ScanID associates work with the scan that queued it.
	ScanID string `json:"scanId,omitempty"`
}

// ScanRequest starts a scan of a library, optionally limited to filesystem paths.
type ScanRequest struct {
	LibraryID              string   `json:"libraryId"`
	Paths                  []string `json:"paths,omitempty"`
	Force                  bool     `json:"force,omitempty"`
	TrickplayOnly          bool     `json:"trickplayOnly,omitempty"`
	TrackProgress          bool     `json:"trackProgress,omitempty"`
	DisableProviderLookups bool     `json:"disableProviderLookups,omitempty"`
	RequireCompleteMatch   bool     `json:"requireCompleteMatch,omitempty"`
	Jobs                   []string `json:"jobs,omitempty"`
}

// PathRemoval identifies an indexed filesystem path to remove; recursive removes a directory subtree.
type PathRemoval struct {
	Path      string `json:"path"`
	Recursive bool   `json:"recursive"`
}

// PathChangeRequest applies removals before indexing paths from one filesystem event batch.
type PathChangeRequest struct {
	LibraryID string        `json:"libraryId"`
	Paths     []string      `json:"paths,omitempty"`
	Removed   []PathRemoval `json:"removed,omitempty"`
}

// RefreshRequest re-runs the pipeline for one item.
type RefreshRequest struct {
	LibraryID         string            `json:"libraryId"`
	Path              string            `json:"path"`
	ItemType          string            `json:"itemType"`
	ProviderIDs       map[string]string `json:"providerIds,omitempty"`
	SeriesProviderIDs map[string]string `json:"seriesProviderIds,omitempty"`
	EpisodeOrder      string            `json:"episodeOrder,omitempty"`
	Priority          bool              `json:"priority,omitempty"`
}

type NFOWriteRequest struct {
	LibraryID        string            `json:"libraryId"`
	ItemType         string            `json:"itemType"`
	Path             string            `json:"path"`
	Fields           map[string]string `json:"fields"`
	ProviderIDs      map[string]string `json:"providerIds"`
	ClearProviderIDs []string          `json:"clearProviderIds,omitempty"`
}
