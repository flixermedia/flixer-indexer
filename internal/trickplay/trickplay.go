package trickplay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/flixermedia/flixer-indexer/internal/mediaid"
	"github.com/flixermedia/flixer-indexer/internal/probe"
)

const (
	Columns = 10
	Rows    = 10
)

type Prober interface {
	Probe(context.Context, string) (*probe.Result, error)
}

type Generator struct {
	Directory   string
	FFmpeg      string
	Interval    int
	Width       int
	Columns     int
	Rows        int
	JPEGQuality int
	Prober      Prober
	Runner      func(context.Context, string, []string, io.Writer) error

	mu         sync.RWMutex
	hwAccel    string
	gpuDevices []string
	gpus       gpuScheduler
}

// SetConfig updates the dynamic trickplay dimensions, interval, and JPEG quality.
func (g *Generator) SetConfig(interval, width, columns, rows, jpegQuality int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if interval > 0 {
		g.Interval = interval
	}
	if width > 0 {
		g.Width = width
	}
	if columns > 0 {
		g.Columns = columns
	}
	if rows > 0 {
		g.Rows = rows
	}
	if jpegQuality > 0 {
		g.JPEGQuality = jpegQuality
	}
}

func (g *Generator) dimensions() (interval, width, cols, rows, qscale int) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	interval = g.Interval
	if interval <= 0 {
		interval = 10
	}
	width = g.Width
	if width <= 0 {
		width = 320
	}
	cols = g.Columns
	if cols <= 0 {
		cols = Columns
	}
	rows = g.Rows
	if rows <= 0 {
		rows = Rows
	}
	q := g.JPEGQuality
	if q <= 0 {
		q = 85
	}
	// Map 20..100 quality to ffmpeg -q:v 27..2 (85 -> 5).
	qscale = max(2, min(31, 30-(q*29)/100))
	return interval, width, cols, rows, qscale
}

// SetTranscoding updates the hardware acceleration mode and allowed GPU device IDs from flixer's transcoding settings.
func (g *Generator) SetTranscoding(hwAccel string, gpuDevices []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.hwAccel = strings.TrimSpace(hwAccel)
	g.gpuDevices = append([]string(nil), gpuDevices...)
}

func (g *Generator) transcodingConfig() (string, []string) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.hwAccel, append([]string(nil), g.gpuDevices...)
}

type Task struct {
	LibraryID     string `json:"libraryId"`
	Path          string `json:"path"`
	RootID        string `json:"rootId"`
	RelativePath  string `json:"relativePath"`
	TrackProgress bool   `json:"trackProgress,omitempty"`
	ScanID        string `json:"scanId,omitempty"`
}

type Index struct {
	Version          int    `json:"version"`
	IntervalMs       int    `json:"intervalMs"`
	ThumbWidth       int    `json:"thumbWidth"`
	ThumbHeight      int    `json:"thumbHeight"`
	Columns          int    `json:"columns"`
	Rows             int    `json:"rows"`
	Count            int    `json:"count"`
	Sheets           int    `json:"sheets"`
	SourceSize       int64  `json:"sourceSize"`
	SourceModifiedAt string `json:"sourceModifiedAt"`
}

func (g *Generator) NeedsGeneration(task Task) (bool, error) {
	if task.RootID == "" || task.RelativePath == "" || task.Path == "" {
		return false, errors.New("invalid trickplay task")
	}
	info, err := os.Stat(task.Path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect source: %w", err)
	}
	if !info.Mode().IsRegular() {
		return false, nil
	}
	if hasJellyfinTrickplay(task.Path) {
		return false, nil
	}
	current, err := g.hasCurrentIndex(task, info)
	return !current, err
}

func hasJellyfinTrickplay(videoPath string) bool {
	ext := filepath.Ext(videoPath)
	if ext == "" {
		return false
	}
	dir := strings.TrimSuffix(videoPath, ext) + ".trickplay"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	return len(entries) > 0
}

func Key(rootID, relativePath string) string {
	key, _ := mediaid.Key(rootID, relativePath)
	return key
}

func (g *Generator) hasCurrentIndex(task Task, info os.FileInfo) (bool, error) {
	current, err := os.ReadFile(filepath.Join(g.Directory, Key(task.RootID, task.RelativePath), "trickplay", "index.json"))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read trickplay index: %w", err)
	}
	var index Index
	if json.Unmarshal(current, &index) != nil {
		return false, nil
	}
	modified := info.ModTime().UTC().Format(time.RFC3339)
	return index.SourceSize == info.Size() && index.SourceModifiedAt == modified, nil
}

func (g *Generator) Generate(ctx context.Context, task Task) error {
	if task.RootID == "" || task.RelativePath == "" || task.Path == "" {
		return errors.New("invalid trickplay task")
	}
	info, err := os.Stat(task.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect source: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	if hasJellyfinTrickplay(task.Path) {
		return nil
	}
	modified := info.ModTime().UTC().Format(time.RFC3339)
	key := Key(task.RootID, task.RelativePath)
	itemDir := filepath.Join(g.Directory, key)
	destination := filepath.Join(itemDir, "trickplay")
	current, err := g.hasCurrentIndex(task, info)
	if err != nil {
		return fmt.Errorf("inspect existing trickplay index: %w", err)
	}
	if current {
		return nil
	}

	var duration float64
	durationKnown := false
	if g.Prober != nil {
		if result, probeErr := g.Prober.Probe(ctx, task.Path); probeErr == nil && result != nil {
			technical := result.Technical
			if technical.VideoCodec == "" || technical.Width <= 0 || technical.Height <= 0 {
				return nil
			}
			duration = technical.Duration
			durationKnown = duration > 0 && !math.IsInf(duration, 0) && !math.IsNaN(duration)
		}
	}
	if durationKnown && duration < 30 {
		return nil
	}
	if g.Interval < 2 || g.Interval > 60 || g.Width < 80 || g.Width > 640 {
		return errors.New("invalid trickplay settings")
	}
	if err := os.MkdirAll(itemDir, 0o755); err != nil {
		return fmt.Errorf("create trickplay directory: %w", err)
	}
	if err := os.Chmod(itemDir, 0o755); err != nil {
		return fmt.Errorf("set trickplay directory permissions: %w", err)
	}
	workDir, err := os.MkdirTemp(itemDir, ".trickplay.tmp-")
	if err != nil {
		return fmt.Errorf("create temporary trickplay directory: %w", err)
	}
	defer os.RemoveAll(workDir)
	if err := os.Chmod(workDir, 0o755); err != nil {
		return fmt.Errorf("set trickplay directory permissions: %w", err)
	}

	pattern := filepath.Join(workDir, "%d.jpg")
	counter := &frameCounter{sink: outputSink(ctx)}
	timeout := generationTimeout(duration)
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	interval, width, cols, rows, qscale := g.dimensions()
	hwAccel, allowedGPUs := g.transcodingConfig()
	gpuDevice, releaseGPU := g.gpus.acquire(hwAccel, allowedGPUs)
	args := ffmpegArgsWithConfig(task.Path, pattern, interval, width, cols, rows, qscale, hwAccel, gpuDevice)
	runErr := g.runFFmpeg(runCtx, args, counter)
	releaseGPU()
	if runErr != nil && runCtx.Err() == nil && hwAccel != "" && hwAccel != "none" {
		// Fall back to software decode if hardware decoding rejects an unusual stream profile.
		counter = &frameCounter{sink: outputSink(ctx)}
		runErr = g.runFFmpeg(runCtx, ffmpegArgsWithConfig(task.Path, pattern, interval, width, cols, rows, qscale, "none", ""), counter)
	}
	counter.flush()
	if runErr != nil {
		if runCtx.Err() != nil {
			return errors.New("ffmpeg timed out while generating trickplay")
		}
		return errors.New("ffmpeg failed while generating trickplay")
	}

	sheets, err := sheetFiles(workDir)
	if err != nil {
		return fmt.Errorf("inspect generated trickplay sheets: %w", err)
	}
	if len(sheets) == 0 {
		return nil
	}
	sheet, err := os.Open(filepath.Join(workDir, sheets[0]))
	if err != nil {
		return errors.New("generated trickplay sheet is not readable")
	}
	config, decodeErr := jpeg.DecodeConfig(sheet)
	_ = sheet.Close()
	if decodeErr != nil {
		return errors.New("generated trickplay sheet is not a valid JPEG")
	}
	count := counter.count
	maxCount := len(sheets) * cols * rows
	if count <= 0 {
		return nil
	}
	if count > maxCount {
		count = maxCount
	}
	idx := Index{
		Version: 1, IntervalMs: interval * 1000,
		ThumbWidth: width, ThumbHeight: config.Height / rows,
		Columns: cols, Rows: rows, Count: count, Sheets: len(sheets),
		SourceSize: info.Size(), SourceModifiedAt: modified,
	}
	indexBytes, err := json.Marshal(idx)
	if err != nil {
		return fmt.Errorf("encode trickplay index: %w", err)
	}
	for _, name := range sheets {
		if err := os.Chmod(filepath.Join(workDir, name), 0o644); err != nil {
			return fmt.Errorf("set trickplay sheet permissions: %w", err)
		}
	}
	if err := os.WriteFile(filepath.Join(workDir, "index.json"), indexBytes, 0o644); err != nil {
		return fmt.Errorf("write trickplay index: %w", err)
	}
	if err := os.Chmod(filepath.Join(workDir, "index.json"), 0o644); err != nil {
		return fmt.Errorf("set trickplay index permissions: %w", err)
	}

	if err := os.RemoveAll(destination); err != nil {
		return fmt.Errorf("replace old trickplay sheets: %w", err)
	}
	if err := os.Rename(workDir, destination); err != nil {
		return fmt.Errorf("publish trickplay sheets: %w", err)
	}
	return nil
}

func (g *Generator) runFFmpeg(ctx context.Context, args []string, counter *frameCounter) error {
	if g.Runner != nil {
		return g.Runner(ctx, g.FFmpeg, args, counter)
	}
	bin := g.FFmpeg
	cmdArgs := args
	if niceBin, err := exec.LookPath("nice"); err == nil {
		cmdArgs = append([]string{"-n", "15", bin}, cmdArgs...)
		bin = niceBin
	}
	if ioniceBin, err := exec.LookPath("ionice"); err == nil {
		cmdArgs = append([]string{"-c", "3", bin}, cmdArgs...)
		bin = ioniceBin
	}
	cmd := exec.CommandContext(ctx, bin, cmdArgs...)
	cmd.Stdout = nil
	cmd.Stderr = counter
	return cmd.Run()
}

func ffmpegArgs(input, output string, interval, width int) []string {
	return ffmpegArgsWithHardware(input, output, interval, width, "none", "")
}

func ffmpegArgsWithHardware(input, output string, interval, width int, hwAccel, gpuDevice string) []string {
	return ffmpegArgsWithConfig(input, output, interval, width, Columns, Rows, 5, hwAccel, gpuDevice)
}

func ffmpegArgsWithConfig(input, output string, interval, width, cols, rows, qscale int, hwAccel, gpuDevice string) []string {
	filter := fmt.Sprintf("fps=1/%d,scale=%d:-2,showinfo,tile=%dx%d", interval, width, cols, rows)
	args := []string{"-hide_banner", "-loglevel", "info", "-nostats", "-nostdin", "-skip_frame", "nokey"}
	switch hwAccel {
	case "nvenc":
		args = append(args, "-hwaccel", "cuda")
		if gpuDevice != "" {
			args = append(args, "-hwaccel_device", gpuDevice)
		}
	case "vaapi":
		if gpuDevice != "" {
			args = append(args, "-hwaccel", "vaapi", "-vaapi_device", gpuDevice)
		} else {
			args = append(args, "-hwaccel", "vaapi")
		}
	case "qsv":
		args = append(args, "-hwaccel", "qsv")
	}
	args = append(args, "-i", input, "-map", "0:v:0", "-an", "-sn", "-vf", filter, "-q:v", strconv.Itoa(qscale), "-threads", "1", "-start_number", "0", "-f", "image2", output)
	return args
}

func generationTimeout(duration float64) time.Duration {
	if duration > float64((3*time.Hour-10*time.Minute)/(2*time.Second)) {
		return 3 * time.Hour
	}
	if duration <= 0 || math.IsNaN(duration) || math.IsInf(duration, 0) {
		return 10 * time.Minute
	}
	return 10*time.Minute + time.Duration(duration*2)*time.Second
}

var sheetName = regexp.MustCompile(`^(0|[1-9][0-9]*)\.jpg$`)

func sheetFiles(directory string) ([]string, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil, err
	}
	files := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !sheetName.MatchString(entry.Name()) {
			continue
		}
		files = append(files, entry.Name())
	}
	sort.Slice(files, func(i, j int) bool {
		left, _ := strconv.Atoi(strings.TrimSuffix(files[i], ".jpg"))
		right, _ := strconv.Atoi(strings.TrimSuffix(files[j], ".jpg"))
		return left < right
	})
	for i, name := range files {
		if name != strconv.Itoa(i)+".jpg" {
			return nil, errors.New("sheet numbering is not contiguous")
		}
	}
	return files, nil
}

type outputKey struct{}

// WithOutput makes Generate pass ffmpeg's output to sink line by line, so callers can show it.
func WithOutput(ctx context.Context, sink func(line string)) context.Context {
	return context.WithValue(ctx, outputKey{}, sink)
}

func outputSink(ctx context.Context) func(string) {
	sink, _ := ctx.Value(outputKey{}).(func(string))
	return sink
}

// progressEvery is how many extracted frames pass between progress lines.
const progressEvery = 50

// frameCounter counts the frames ffmpeg reports. Every other line goes to sink; the
// per-frame showinfo lines would flood it, so only a periodic frame count is sent for them.
type frameCounter struct {
	count int
	line  []byte
	sink  func(string)
}

func (c *frameCounter) Write(data []byte) (int, error) {
	for _, b := range data {
		if b == '\n' || b == '\r' {
			c.endLine()
		} else if len(c.line) < 4096 {
			c.line = append(c.line, b)
		}
	}
	return len(data), nil
}

func (c *frameCounter) endLine() {
	line := strings.TrimSpace(string(c.line))
	c.line = c.line[:0]
	if line == "" {
		return
	}
	if strings.Contains(line, "] n:") {
		c.count++
		if c.sink != nil && c.count%progressEvery == 0 {
			c.sink(fmt.Sprintf("extracted %d frames", c.count))
		}
		return
	}
	if c.sink != nil && !strings.Contains(line, "Parsed_showinfo") {
		c.sink(line)
	}
}

func (c *frameCounter) flush() {
	c.endLine()
	if c.sink != nil && c.count%progressEvery != 0 {
		c.sink(fmt.Sprintf("extracted %d frames", c.count))
	}
}
