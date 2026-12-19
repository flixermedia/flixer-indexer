package config

import (
	"bufio"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Queue names, shared by the pipeline, the pool and the API.
const (
	QueueScan          = "scan"
	QueueIdentify      = "identify"
	QueueMetadata      = "metadata"
	QueueImages        = "images"
	QueueProbe         = "probe"
	QueueRefresh       = "refresh"
	QueueTrickplay     = "trickplay"
	QueueThemes        = "themes"
	QueueLyrics        = "lyrics"
	QueueIntroMovies   = "intro-movies"
	QueueIntroEpisodes = "intro-episodes"
)

const PriorityQueueSuffix = "-priority"

// WorkerQueues lists queues with independently configurable worker counts.
var WorkerQueues = []string{QueueScan, QueueIdentify, QueueMetadata, QueueImages, QueueProbe, QueueRefresh, QueueTrickplay, QueueThemes, QueueLyrics, QueueIntroMovies, QueueIntroEpisodes}

// PriorityQueues have matching workers that prefer these queues over normal
// work at the same pipeline stage.
var PriorityQueues = []string{QueueIdentify + PriorityQueueSuffix, QueueMetadata + PriorityQueueSuffix, QueueImages + PriorityQueueSuffix, QueueProbe + PriorityQueueSuffix, QueueRefresh + PriorityQueueSuffix}

// Queues lists every physical queue, including queues used for priority rescans.
var Queues = append(append([]string{}, WorkerQueues...), PriorityQueues...)

// PriorityQueue returns the priority counterpart of a pipeline stage queue.
func PriorityQueue(queue string) (string, bool) {
	for _, priorityQueue := range PriorityQueues {
		base := strings.TrimSuffix(priorityQueue, PriorityQueueSuffix)
		if base == queue {
			return priorityQueue, true
		}
	}
	return "", false
}

// QueueGroup returns a stage's normal and priority queues, or one exact queue.
func QueueGroup(queue string) []string {
	if priorityQueue, ok := PriorityQueue(queue); ok {
		return []string{queue, priorityQueue}
	}
	if strings.HasSuffix(queue, PriorityQueueSuffix) {
		return []string{queue}
	}
	return []string{queue}
}

// MaxConcurrency caps what an admin can set for a single queue.
const MaxConcurrency = 64

// Roles select which halves of the service run in this process.
const (
	RoleAll    = "all"
	RoleAPI    = "api"
	RoleWorker = "worker"
)

type Config struct {
	Port       string
	Role       string
	FlixerURL  string
	Secret     []byte
	Stub       bool
	StubLibs   string
	StubOutput string
	RedisAddr  string
	RedisUser  string
	RedisPass  string
	RedisDB    int
	RedisTLS   bool
	// RedisFromEnv is true when REDIS_ADDR is set; otherwise flixer supplies the Redis settings.
	RedisFromEnv bool
	CachePath    string
	// LyricsDir holds downloaded lyrics as <track id>.lrc (DATA_DIR/cache/lyrics).
	LyricsDir         string
	PluginsPath       string
	FFprobePath       string
	FFmpegPath        string
	TrickplayEnabled  bool
	TrickplayDir      string
	SubtitleDir       string
	TrickplayInterval int
	TrickplayWidth    int
	Concurrency       map[string]int
	LogLevel          slog.Level
	// ProviderKeys seed provider keys from the environment; flixer's values win.
	ProviderKeys map[string]string
	UserAgent    string
	Language     string
	// LyricsFetch enables downloading missing synced lyrics from configured providers.
	LyricsFetch bool
	// OpenSubtitles credentials enable subtitle search and download; SubtitleLanguages are fetched automatically.
	OpenSubtitlesKey      string
	OpenSubtitlesUser     string
	OpenSubtitlesPassword string
	SubtitleLanguages     []string
	SubtitleAutoFetch     bool
	// WatchFolders scans a library automatically when files appear in its folders.
	WatchFolders bool
	// WatchDebounce is how long a library must be quiet after a change before it is scanned.
	WatchDebounce time.Duration
	// WatchRescan scans every library on this interval, for network shares that report no changes. Zero disables it.
	WatchRescan time.Duration
}

// secretFileWait is how long to wait for flixer to publish the shared secret on first start.
const secretFileWait = 2 * time.Minute

// ReadSecretFile returns the trimmed contents of path, waiting up to wait for it to appear. An empty path gives "".
func ReadSecretFile(path string, wait time.Duration) (string, error) {
	if path == "" {
		return "", nil
	}
	deadline := time.Now().Add(wait)
	for {
		data, err := os.ReadFile(path)
		if err == nil && strings.TrimSpace(string(data)) != "" {
			return strings.TrimSpace(string(data)), nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("read APP_SECRET_FILE: %w", err)
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("APP_SECRET_FILE %s was not published by flixer in time", path)
		}
		time.Sleep(time.Second)
	}
}

func Load() (Config, error) {
	if err := loadDotEnv(".env"); err != nil {
		return Config{}, fmt.Errorf("load .env: %w", err)
	}

	port := strings.TrimPrefix(strings.TrimSpace(envOrDefault("PORT", "8092")), ":")
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return Config{}, errors.New("PORT must be a valid port number from 1 to 65535")
	}

	role := strings.ToLower(envOrDefault("ROLE", RoleAll))
	if role != RoleAll && role != RoleAPI && role != RoleWorker {
		return Config{}, errors.New("ROLE must be all, api or worker")
	}

	secret := strings.TrimSpace(legacyEnv("APP_SECRET", "STREAM_TOKEN_SECRET"))
	if secret == "" {
		secret = strings.TrimSpace(os.Getenv("JWT_SECRET"))
	}
	if secret == "" {
		fromFile, err := ReadSecretFile(legacyEnv("APP_SECRET_FILE", "STREAM_TOKEN_SECRET_FILE"), secretFileWait)
		if err != nil {
			return Config{}, err
		}
		secret = fromFile
	}
	if len([]byte(secret)) < 32 {
		return Config{}, errors.New("APP_SECRET, APP_SECRET_FILE or JWT_SECRET must contain at least 32 bytes")
	}

	level, err := parseLogLevel(envOrDefault("LOG_LEVEL", "info"))
	if err != nil {
		return Config{}, err
	}

	redisDB, err := strconv.Atoi(envOrDefault("REDIS_DB", "0"))
	if err != nil || redisDB < 0 {
		return Config{}, errors.New("REDIS_DB must be a non-negative integer")
	}

	budget := max(1, EffectiveCPUs()/2)
	defaults := map[string]int{
		QueueScan:          max(1, min(2, budget/2)),
		QueueIdentify:      max(2, min(6, budget*2)),
		QueueMetadata:      max(2, min(6, budget*2)),
		QueueImages:        max(2, min(4, budget)),
		QueueProbe:         max(1, min(4, budget)),
		QueueRefresh:       max(1, min(3, budget)),
		QueueTrickplay:     max(1, min(2, budget/2)),
		QueueThemes:        max(1, min(2, budget/2)),
		QueueLyrics:        1,
		QueueIntroMovies:   2,
		QueueIntroEpisodes: 2,
	}
	concurrency := make(map[string]int, len(defaults))
	for queue, fallback := range defaults {
		key := "CONCURRENCY_" + strings.NewReplacer("-", "_").Replace(strings.ToUpper(queue))
		n, err := strconv.Atoi(envOrDefault(key, strconv.Itoa(fallback)))
		if err != nil || n < 1 || n > MaxConcurrency {
			return Config{}, fmt.Errorf("%s must be an integer from 1 to %d", key, MaxConcurrency)
		}
		concurrency[queue] = n
	}

	trickplayEnabled, err := strconv.ParseBool(envOrDefault("TRICKPLAY_ENABLED", "true"))
	if err != nil {
		return Config{}, errors.New("TRICKPLAY_ENABLED must be true or false")
	}
	trickplayInterval, err := strconv.Atoi(envOrDefault("TRICKPLAY_INTERVAL", "10"))
	if err != nil || trickplayInterval < 2 || trickplayInterval > 60 {
		return Config{}, errors.New("TRICKPLAY_INTERVAL must be an integer from 2 to 60")
	}
	trickplayWidth, err := strconv.Atoi(envOrDefault("TRICKPLAY_WIDTH", "320"))
	if err != nil || trickplayWidth < 80 || trickplayWidth > 640 {
		return Config{}, errors.New("TRICKPLAY_WIDTH must be an integer from 80 to 640")
	}

	ffprobe := envOrDefault("FFPROBE_PATH", "ffprobe")
	keys := map[string]string{}
	for provider, env := range map[string]string{
		"tmdb": "TMDB_API_KEY", "tvdb": "TVDB_API_KEY", "omdb": "OMDB_API_KEY",
		"fanart": "FANART_API_KEY", "audiodb": "AUDIODB_API_KEY",
		"discogs": "DISCOGS_TOKEN", "anidb": "ANIDB_CLIENT", "lrclib": "LRCLIB_API_KEY",
	} {
		if value := strings.TrimSpace(os.Getenv(env)); value != "" {
			keys[provider] = value
		}
	}
	if value := strings.TrimSpace(os.Getenv("LRCLIB_APP_ID")); value != "" {
		keys["lrclib_app_id"] = value
	}

	dataPath := strings.TrimSpace(envOrDefault("DATA_PATH", os.Getenv("DATA_DIR")))
	cacheDefault := filepath.Join(dataPath, "cache")
	if dataPath == "" {
		cacheDefault = "./cache"
	}
	cachePath := envOrDefault("CACHE_PATH", cacheDefault)
	if abs, err := filepath.Abs(cachePath); err == nil {
		cachePath = abs
	}
	lyricsDefault := filepath.Join(dataPath, "cache", "library", "lyrics")
	if dataPath == "" {
		lyricsDefault = "./cache/library/lyrics"
	}
	lyricsDir := envOrDefault("LYRICS_PATH", lyricsDefault)
	if abs, err := filepath.Abs(lyricsDir); err == nil {
		lyricsDir = abs
	}
	pluginsDefault := filepath.Join(dataPath, "plugins", "installed")
	if dataPath == "" {
		pluginsDefault = "./data/plugins/installed"
	}
	pluginsPath := envOrDefault("PLUGINS_PATH", pluginsDefault)
	if abs, err := filepath.Abs(pluginsPath); err == nil {
		pluginsPath = abs
	}
	flixerURL := envOrDefault("FLIXER_URL", envOrDefault("FLIXER_INTERNAL_URL", "http://localhost:8083"))
	debounce, err := parseDuration("WATCH_DEBOUNCE", "30s")
	if err != nil {
		return Config{}, err
	}
	rescan, err := parseDuration("WATCH_RESCAN_INTERVAL", "15m")
	if err != nil {
		return Config{}, err
	}
	return Config{
		Port:              port,
		Role:              role,
		FlixerURL:         strings.TrimRight(flixerURL, "/"),
		Secret:            []byte(secret),
		Stub:              strings.EqualFold(os.Getenv("FLIXER_MODE"), "stub"),
		StubLibs:          os.Getenv("STUB_LIBRARIES_FILE"),
		StubOutput:        envOrDefault("STUB_OUTPUT_FILE", "./cache/stub-items.jsonl"),
		RedisAddr:         envOrDefault("REDIS_ADDR", "localhost:6379"),
		RedisUser:         os.Getenv("REDIS_USERNAME"),
		RedisPass:         os.Getenv("REDIS_PASSWORD"),
		RedisDB:           redisDB,
		RedisTLS:          strings.EqualFold(os.Getenv("REDIS_TLS"), "true"),
		RedisFromEnv:      strings.TrimSpace(os.Getenv("REDIS_ADDR")) != "",
		CachePath:         cachePath,
		LyricsDir:         lyricsDir,
		PluginsPath:       pluginsPath,
		FFprobePath:       ffprobe,
		FFmpegPath:        envOrDefault("FFMPEG_PATH", "ffmpeg"),
		TrickplayEnabled:  trickplayEnabled,
		TrickplayDir:      filepath.Clean(envOrDefault("TRICKPLAY_DIR", filepath.Join(cachePath, "library"))),
		SubtitleDir:       filepath.Clean(envOrDefault("SUBTITLE_DIR", filepath.Join(cachePath, "library"))),
		TrickplayInterval: trickplayInterval,
		TrickplayWidth:    trickplayWidth,
		Concurrency:       concurrency,
		LogLevel:          level,
		ProviderKeys:      keys,
		UserAgent:         envOrDefault("USER_AGENT", "flixer-indexer/1.0 (+https://github.com/flixermedia/flixer-indexer)"),
		Language:          envOrDefault("METADATA_LANGUAGE", "en"),
		LyricsFetch:       !strings.EqualFold(strings.TrimSpace(os.Getenv("LYRICS_FETCH")), "false"),

		OpenSubtitlesKey:      strings.TrimSpace(os.Getenv("OPENSUBTITLES_API_KEY")),
		OpenSubtitlesUser:     strings.TrimSpace(os.Getenv("OPENSUBTITLES_USERNAME")),
		OpenSubtitlesPassword: os.Getenv("OPENSUBTITLES_PASSWORD"),
		SubtitleLanguages:     splitCSV(envOrDefault("SUBTITLE_LANGUAGES", envOrDefault("METADATA_LANGUAGE", "en"))),
		SubtitleAutoFetch:     !strings.EqualFold(strings.TrimSpace(os.Getenv("SUBTITLE_AUTO_FETCH")), "false"),

		WatchFolders:  !strings.EqualFold(strings.TrimSpace(os.Getenv("WATCH_FOLDERS")), "false"),
		WatchDebounce: debounce,
		WatchRescan:   rescan,
	}, nil
}

func parseDuration(key, fallback string) (time.Duration, error) {
	value := envOrDefault(key, fallback)
	if value == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("%s must be a duration such as 30s or 15m", key)
	}
	return d, nil
}

func splitCSV(value string) []string {
	var out []string
	for _, part := range strings.Split(value, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func (c Config) ListenAddress() string { return ":" + c.Port }

func parseLogLevel(value string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, errors.New("LOG_LEVEL must be debug, info, warn, or error")
	}
}

func loadDotEnv(file string) error {
	f, err := os.Open(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for lineNumber := 1; scanner.Scan(); lineNumber++ {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" {
			return fmt.Errorf(".env line %d must be KEY=VALUE", lineNumber)
		}
		if _, exists := os.LookupEnv(key); exists {
			continue
		}
		value = strings.TrimSpace(value)
		if strings.HasPrefix(value, "\"") {
			unquoted, err := strconv.Unquote(value)
			if err != nil {
				return fmt.Errorf(".env line %d: %w", lineNumber, err)
			}
			value = unquoted
		} else if len(value) >= 2 && value[0] == '\'' && value[len(value)-1] == '\'' {
			value = value[1 : len(value)-1]
		} else if comment := strings.Index(value, " #"); comment >= 0 {
			value = strings.TrimSpace(value[:comment])
		}
		if err := os.Setenv(key, value); err != nil {
			return fmt.Errorf(".env line %d: set %s: %w", lineNumber, key, err)
		}
	}
	return scanner.Err()
}

func envOrDefault(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

// EffectiveCPUs returns the container cgroup CPU limit when set, capped by runtime.NumCPU().
func EffectiveCPUs() int {
	host := max(1, runtime.NumCPU())
	if raw, err := os.ReadFile("/sys/fs/cgroup/cpu.max"); err == nil {
		fields := strings.Fields(string(raw))
		if len(fields) == 2 && fields[0] != "max" {
			quota, errQ := strconv.ParseInt(fields[0], 10, 64)
			period, errP := strconv.ParseInt(fields[1], 10, 64)
			if errQ == nil && errP == nil && quota > 0 && period > 0 {
				return min(host, max(1, int((quota+period-1)/period)))
			}
		}
	}
	if rawQ, errQ := os.ReadFile("/sys/fs/cgroup/cpu/cpu.cfs_quota_us"); errQ == nil {
		if rawP, errP := os.ReadFile("/sys/fs/cgroup/cpu/cpu.cfs_period_us"); errP == nil {
			quota, err1 := strconv.ParseInt(strings.TrimSpace(string(rawQ)), 10, 64)
			period, err2 := strconv.ParseInt(strings.TrimSpace(string(rawP)), 10, 64)
			if err1 == nil && err2 == nil && quota > 0 && period > 0 {
				return min(host, max(1, int((quota+period-1)/period)))
			}
		}
	}
	return host
}

// legacyEnv reads name, falling back to the variable it replaced so existing deployments keep working.
func legacyEnv(name, legacy string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return os.Getenv(legacy)
}
