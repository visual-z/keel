package keel

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	defaultCacheMaxAgeDays = 14
	defaultCacheMaxSizeMB  = 10240 // 10 GiB
	cacheGCStamp           = ".last-gc"
	cacheActiveGrace       = 10 * time.Minute
)

var cacheGCInterval = time.Hour

type cacheEntry struct {
	name   string
	path   string
	size   int64
	newest time.Time
	kept   bool
}

func cacheDirOf(root string) string {
	return filepath.Join(root, ".keel", "cache")
}

// scanCache measures every top-level entry in .keel/cache without following
// symlinks. Recency uses the newest mtime inside each entry so actively built
// subdirectories stay warm even on APFS relatime mounts.
func scanCache(cacheDir string, keep []string) []cacheEntry {
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return nil
	}
	keepSet := map[string]bool{}
	for _, k := range keep {
		k = strings.TrimSpace(strings.Trim(k, "/"))
		if k != "" {
			keepSet[k] = true
		}
	}
	var out []cacheEntry
	for _, e := range entries {
		name := e.Name()
		if name == cacheGCStamp {
			continue
		}
		p := filepath.Join(cacheDir, name)
		fi, err := os.Lstat(p)
		if err != nil {
			continue
		}
		ce := cacheEntry{
			name:   name,
			path:   p,
			newest: fi.ModTime(),
			kept:   keepSet[name],
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			ce.size = fi.Size()
		} else {
			_ = filepath.WalkDir(p, func(wp string, d fs.DirEntry, werr error) error {
				if werr != nil {
					return nil
				}
				info, err := os.Lstat(wp)
				if err != nil {
					return nil
				}
				if info.ModTime().After(ce.newest) {
					ce.newest = info.ModTime()
				}
				if !info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
					ce.size += info.Size()
				}
				return nil
			})
		}
		out = append(out, ce)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].size != out[j].size {
			return out[i].size > out[j].size
		}
		return out[i].name < out[j].name
	})
	return out
}

type cachePlan struct {
	remove  []cacheEntry
	keep    []cacheEntry
	reasons map[string]string
	freed   int64
}

// planCachePrune decides which cache entries to evict: first entries older
// than maxAgeDays, then oldest-mtime entries until total size fits within
// maxSizeMB. Entries listed in keep or modified after activeCutoff are never
// auto-evicted (unless all=true on an explicit manual clean).
func planCachePrune(entries []cacheEntry, maxAgeDays, maxSizeMB int, now, activeCutoff time.Time, all bool) cachePlan {
	plan := cachePlan{reasons: map[string]string{}}
	if all {
		for _, e := range entries {
			plan.remove = append(plan.remove, e)
			plan.reasons[e.name] = "all"
			plan.freed += e.size
		}
		return plan
	}
	marked := map[string]bool{}
	var remaining []cacheEntry
	for _, e := range entries {
		if e.kept {
			plan.keep = append(plan.keep, e)
			plan.reasons[e.name] = "protected by cache.keep"
			continue
		}
		if !activeCutoff.IsZero() && e.newest.After(activeCutoff) {
			plan.keep = append(plan.keep, e)
			plan.reasons[e.name] = "recently active"
			continue
		}
		if maxAgeDays > 0 && now.Sub(e.newest) > time.Duration(maxAgeDays)*24*time.Hour {
			marked[e.name] = true
			plan.remove = append(plan.remove, e)
			plan.reasons[e.name] = fmt.Sprintf("older than %dd", maxAgeDays)
			plan.freed += e.size
			continue
		}
		remaining = append(remaining, e)
	}
	if maxSizeMB > 0 {
		limit := int64(maxSizeMB) * 1024 * 1024
		var total int64
		for _, e := range plan.keep {
			total += e.size
		}
		for _, e := range remaining {
			total += e.size
		}
		if total > limit {
			// Evict oldest-modified entries first until under the size budget.
			byAge := append([]cacheEntry{}, remaining...)
			sort.Slice(byAge, func(i, j int) bool {
				if !byAge[i].newest.Equal(byAge[j].newest) {
					return byAge[i].newest.Before(byAge[j].newest)
				}
				return byAge[i].size > byAge[j].size
			})
			for _, e := range byAge {
				if total <= limit {
					break
				}
				marked[e.name] = true
				plan.remove = append(plan.remove, e)
				plan.reasons[e.name] = fmt.Sprintf("over %s budget", formatBytes(limit))
				plan.freed += e.size
				total -= e.size
			}
		}
	}
	for _, e := range remaining {
		if !marked[e.name] {
			plan.keep = append(plan.keep, e)
		}
	}
	return plan
}

// autoPruneCache enforces [cache] age and size limits at most once per
// cacheGCInterval, leaving entries modified within cacheActiveGrace untouched
// so concurrent worktree builds are never disrupted.
func autoPruneCache(root string, cfg *Config, w io.Writer) {
	if cfg.Cache.MaxAgeDays <= 0 && cfg.Cache.MaxSizeMB <= 0 {
		return
	}
	dir := cacheDirOf(root)
	if !exists(dir) {
		return
	}
	now := time.Now()
	stamp := filepath.Join(dir, cacheGCStamp)
	if cacheGCInterval > 0 {
		if fi, err := os.Stat(stamp); err == nil && now.Sub(fi.ModTime()) < cacheGCInterval {
			return
		}
	}
	entries := scanCache(dir, cfg.Cache.Keep)
	plan := planCachePrune(entries, cfg.Cache.MaxAgeDays, cfg.Cache.MaxSizeMB, now, now.Add(-cacheActiveGrace), false)
	removed := 0
	var freed int64
	for _, e := range plan.remove {
		if os.RemoveAll(e.path) == nil {
			removed++
			freed += e.size
		}
	}
	_ = os.WriteFile(stamp, []byte(now.UTC().Format(time.RFC3339)+"\n"), 0o644)
	if removed > 0 && w != nil {
		fmt.Fprintf(w, "cache: pruned %d stale entry(ies), freed %s\n", removed, formatBytes(freed))
	}
}

func formatBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func formatAge(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d >= 24*time.Hour:
		return fmt.Sprintf("%dd", int(d/(24*time.Hour)))
	case d >= time.Hour:
		return fmt.Sprintf("%dh", int(d/time.Hour))
	case d >= time.Minute:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	default:
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
}

func CacheStatus(root string, cfg *Config, w io.Writer) error {
	dir := cacheDirOf(root)
	entries := scanCache(dir, cfg.Cache.Keep)
	var total int64
	for _, e := range entries {
		total += e.size
	}
	budget := cacheBudgetDesc(cfg.Cache.MaxAgeDays, cfg.Cache.MaxSizeMB)
	if len(entries) == 0 {
		fmt.Fprintf(w, "cache: empty (%s; policy: %s)\n", rel(root, dir), budget)
		return nil
	}
	now := time.Now()
	fmt.Fprintf(w, "cache: %d entry(ies), %s total (policy: %s)\n", len(entries), formatBytes(total), budget)
	for _, e := range entries {
		tag := ""
		if e.kept {
			tag = " [keep]"
		}
		fmt.Fprintf(w, "  %-28s %10s  age %4s%s\n", e.name, formatBytes(e.size), formatAge(now.Sub(e.newest)), tag)
	}
	return nil
}

type cacheCleanOpts struct {
	apply      bool
	all        bool
	maxAgeDays int
	maxSizeMB  int
	hasMaxAge  bool
	hasMaxSize bool
}

// CacheClean previews (or with --apply deletes) stale or over-budget entries
// in .keel/cache. Follows the same dry-run-by-default contract as worktree clean.
func CacheClean(root string, cfg *Config, o cacheCleanOpts, w io.Writer) error {
	dir := cacheDirOf(root)
	entries := scanCache(dir, cfg.Cache.Keep)
	maxAge := cfg.Cache.MaxAgeDays
	if o.hasMaxAge {
		maxAge = o.maxAgeDays
	}
	maxSize := cfg.Cache.MaxSizeMB
	if o.hasMaxSize {
		maxSize = o.maxSizeMB
	}
	plan := planCachePrune(entries, maxAge, maxSize, time.Now(), time.Time{}, o.all)
	if len(plan.remove) == 0 {
		fmt.Fprintln(w, "cache: nothing to clean")
		for _, e := range plan.keep {
			if reason := plan.reasons[e.name]; reason != "" {
				fmt.Fprintf(w, "keep          %s (%s, %s)\n", e.name, formatBytes(e.size), reason)
			}
		}
		return nil
	}
	if !o.apply {
		for _, e := range plan.remove {
			fmt.Fprintf(w, "would remove  %s (%s, %s)\n", e.name, formatBytes(e.size), plan.reasons[e.name])
		}
		for _, e := range plan.keep {
			extra := formatBytes(e.size)
			if r := plan.reasons[e.name]; r != "" {
				extra += ", " + r
			}
			fmt.Fprintf(w, "keep          %s (%s)\n", e.name, extra)
		}
		cmd := "keel cache clean --apply"
		if o.all {
			cmd += " --all"
		}
		fmt.Fprintf(w, "dry run — would free %s; run `%s` to apply\n", formatBytes(plan.freed), cmd)
		return nil
	}
	var errs []string
	var freed int64
	for _, e := range plan.remove {
		if err := os.RemoveAll(e.path); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", e.name, err))
			continue
		}
		freed += e.size
		fmt.Fprintf(w, "removed       %s (%s)\n", e.name, formatBytes(e.size))
	}
	_ = os.WriteFile(filepath.Join(dir, cacheGCStamp), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644)
	fmt.Fprintf(w, "cache: freed %s\n", formatBytes(freed))
	if len(errs) > 0 {
		return failf("cache clean: %s", strings.Join(errs, "; "))
	}
	return nil
}

func cacheBudgetDesc(maxAgeDays, maxSizeMB int) string {
	var parts []string
	if maxAgeDays > 0 {
		parts = append(parts, fmt.Sprintf("max_age=%dd", maxAgeDays))
	} else {
		parts = append(parts, "max_age=unlimited")
	}
	if maxSizeMB > 0 {
		parts = append(parts, fmt.Sprintf("max_size=%s", formatBytes(int64(maxSizeMB)*1024*1024)))
	} else {
		parts = append(parts, "max_size=unlimited")
	}
	return strings.Join(parts, ", ")
}
