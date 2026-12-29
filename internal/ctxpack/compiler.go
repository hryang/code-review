package ctxpack

import (
	"io/fs"
	"strings"
)

// CompileStats records deterministic single-pass compilation counters for one
// Compiler instance. The planner reuses one Compiler across every shard compile
// so snapshot files are read and parsed at most once across the whole planning
// session; tests assert these counts stay linear instead of comparing noisy
// wall-clock durations.
type CompileStats struct {
	CompileCalls             int
	ChangedFilesAnalyzed     int
	ChangedSnapshotReads     int
	ChangedSnapshotBytesRead int
	ChangedFileASTParses     int
	SnapshotGoFiles          int
	SnapshotIndexFilesRead   int
	SnapshotIndexBytesRead   int
	SnapshotIndexFilesParsed int
	CallerSymbolScans        int
	CallerFilesMatched       int
	CallerCacheHits          int
}

// Compiler is a reusable single-pass context-pack compiler. It caches snapshot
// file reads/AST parses, changed-file analyses, and caller-site lookups across
// Compile calls so a shard planner does not recompile the same snapshot content
// for every shard.
type Compiler struct {
	src      fs.FS
	snapshot *snapshotIndex
	files    map[string]*cachedSourceAnalysis
	stats    CompileStats
}

// NewCompiler creates a reusable compiler over src. src may be nil.
func NewCompiler(src fs.FS) *Compiler {
	idx := newSnapshotIndex(src)
	c := &Compiler{
		src:      src,
		snapshot: idx,
		files:    make(map[string]*cachedSourceAnalysis),
	}
	return c
}

// Stats returns the deterministic compilation counters accumulated so far.
func (c *Compiler) Stats() CompileStats {
	if c == nil {
		return CompileStats{}
	}
	stats := c.stats
	if c.snapshot != nil {
		stats.SnapshotGoFiles = len(c.snapshot.goFiles)
		stats.SnapshotIndexFilesRead = c.snapshot.filesRead
		stats.SnapshotIndexBytesRead = c.snapshot.bytesRead
		stats.SnapshotIndexFilesParsed = c.snapshot.filesParsed
		stats.CallerSymbolScans += c.snapshot.symbolScans
		stats.CallerFilesMatched += c.snapshot.filesMatched
		stats.CallerCacheHits += c.snapshot.cacheHits
	}
	return stats
}

// Compile deterministically builds the budget-bounded Shard Context Pack for
// netDiff using this compiler's read-only snapshot filesystem.
func (c *Compiler) Compile(netDiff string, budget int) Pack {
	if c == nil {
		return compileWithCompiler(NewCompiler(nil), netDiff, budget)
	}
	c.stats.CompileCalls++
	return compileWithCompiler(c, netDiff, budget)
}

func compileWithCompiler(c *Compiler, netDiff string, budget int) Pack {
	cs := buildCompileStateWithCompiler(c, netDiff, budget)
	if cs.budget = max(0, budget); cs.budget == 0 && strings.TrimSpace(cs.diffContent) != "" {
		return fallbackPack(cs, 0)
	}
	return finishCompileState(cs)
}

type cachedSourceAnalysis struct {
	lines       []string
	goInfo      *goFileInfo
	generated   bool
	isGo        bool
	parseFailed bool
	readFailed  bool
}

func (c *Compiler) analyzeSourceFile(f *diffFile) *cachedSourceAnalysis {
	isGo := strings.HasSuffix(f.Path, ".go")
	key := f.Path + "\x00" + f.Status
	var oldSrc string
	if f.Status == "D" {
		oldSrc = deletedGoSource(f)
		key = f.Path + "\x00" + f.Status + "\x00" + oldSrc
	}
	if cached, ok := c.files[key]; ok {
		return cached
	}
	analysis := &cachedSourceAnalysis{isGo: isGo}
	if f.Status == "D" {
		c.populateDeletedAnalysis(analysis, f, oldSrc)
	} else {
		c.populateSnapshotAnalysis(analysis, f)
	}
	c.files[key] = analysis
	return analysis
}

func (c *Compiler) populateSnapshotAnalysis(analysis *cachedSourceAnalysis, f *diffFile) {
	data, err := readSnapshotFile(c.src, f.Path)
	c.stats.ChangedSnapshotReads++
	if err != nil {
		analysis.readFailed = true
		return
	}
	c.stats.ChangedSnapshotBytesRead += len(data)
	analysis.lines = splitSourceLines(string(data))
	if !analysis.isGo {
		return
	}
	c.stats.ChangedFileASTParses++
	info, parseErr := parseGoFile(f.Path, data)
	if parseErr != nil {
		analysis.parseFailed = true
		return
	}
	analysis.goInfo = info
	analysis.generated = info.Generated
}

func (c *Compiler) populateDeletedAnalysis(analysis *cachedSourceAnalysis, f *diffFile, oldSrc string) {
	_ = f
	analysis.lines = splitSourceLines(oldSrc)
	if !analysis.isGo {
		return
	}
	c.stats.ChangedFileASTParses++
	info, parseErr := parseGoFile(analysisPath(f), []byte(oldSrc))
	if parseErr != nil {
		analysis.parseFailed = true
		return
	}
	analysis.goInfo = info
	analysis.generated = info.Generated
}

func analysisPath(f *diffFile) string {
	if f == nil {
		return ""
	}
	return f.Path
}
