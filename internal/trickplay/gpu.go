package trickplay

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type gpuScheduler struct {
	mu       sync.Mutex
	active   map[string]int
	cursor   int
	discover func(hwAccel string) []string
}

func (g *gpuScheduler) acquire(hwAccel string, allowedGPUs []string) (device string, release func()) {
	if hwAccel != "nvenc" && hwAccel != "vaapi" {
		return "", func() {}
	}
	discover := g.discover
	if discover == nil {
		discover = discoverGPUCandidates
	}
	candidates := discover(hwAccel)
	if len(candidates) == 0 {
		return "", func() {}
	}
	if len(allowedGPUs) > 0 {
		allowed := make(map[string]struct{}, len(allowedGPUs))
		for _, id := range allowedGPUs {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				allowed[trimmed] = struct{}{}
			}
		}
		var filtered []string
		for _, c := range candidates {
			if _, ok := allowed[c]; ok {
				filtered = append(filtered, c)
			}
		}
		if len(filtered) > 0 {
			candidates = filtered
		}
	}

	g.mu.Lock()
	if g.active == nil {
		g.active = make(map[string]int)
	}
	bestIdx := 0
	bestCount := -1
	n := len(candidates)
	start := g.cursor % n
	for offset := 0; offset < n; offset++ {
		i := (start + offset) % n
		count := g.active[hwAccel+":"+candidates[i]]
		if bestCount == -1 || count < bestCount {
			bestCount = count
			bestIdx = i
		}
	}
	g.cursor = (bestIdx + 1) % n
	chosen := candidates[bestIdx]
	g.active[hwAccel+":"+chosen]++
	g.mu.Unlock()

	return chosen, func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.active != nil && g.active[hwAccel+":"+chosen] > 0 {
			g.active[hwAccel+":"+chosen]--
		}
	}
}

func discoverGPUCandidates(hwAccel string) []string {
	switch hwAccel {
	case "nvenc":
		if smiPath, err := exec.LookPath("nvidia-smi"); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			out, err := exec.CommandContext(ctx, smiPath, "--query-gpu=index", "--format=csv,noheader,nounits").Output()
			cancel()
			if err == nil {
				var indices []string
				for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
					trimmed := strings.TrimSpace(line)
					if _, err := strconv.Atoi(trimmed); err == nil {
						indices = append(indices, trimmed)
					}
				}
				if len(indices) > 0 {
					return indices
				}
			}
		}
		matches, err := filepath.Glob("/dev/nvidia[0-9]*")
		if err != nil || len(matches) == 0 {
			return nil
		}
		var nums []int
		for _, m := range matches {
			if n, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(m), "nvidia")); err == nil {
				nums = append(nums, n)
			}
		}
		sort.Ints(nums)
		out := make([]string, 0, len(nums))
		for _, n := range nums {
			out = append(out, strconv.Itoa(n))
		}
		return out
	case "vaapi":
		if configured := strings.TrimSpace(os.Getenv("VAAPI_DEVICE")); configured != "" {
			return []string{configured}
		}
		matches, err := filepath.Glob("/dev/dri/renderD*")
		if err != nil || len(matches) == 0 {
			return nil
		}
		sort.Strings(matches)
		var readable []string
		for _, dev := range matches {
			f, err := os.OpenFile(dev, os.O_RDWR, 0)
			if err != nil {
				f, err = os.Open(dev)
			}
			if err == nil {
				_ = f.Close()
				readable = append(readable, dev)
			}
		}
		return readable
	default:
		return nil
	}
}
