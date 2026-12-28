package replay

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/statefs"
)

var (
	roundDirRE   = regexp.MustCompile(`^round-(\d+)$`)
	leadInputRE  = regexp.MustCompile(`^lead-input(?:-(.+))?\.txt$`)
	leadOutputRE = regexp.MustCompile(`^lead-output(?:-(.+))?\.json$`)
)

// LoadBundle is the read-only offline replay entry point. It loads all captured
// raw lens reports, candidate cluster snapshots, and Lead Reviewer exchanges for
// a session without invoking any runners or models.
func LoadBundle(root *statefs.RepoRoot, sessionID string) (*Bundle, error) {
	if root == nil {
		return nil, ErrCaptureNotFound
	}
	replayRel := path.Join(root.WorktreeRel(sessionsDirName, sessionID), DirName)
	return LoadFromFS(rootFS{root: root}, replayRel)
}

// Load is an alias for LoadBundle.
func Load(root *statefs.RepoRoot, sessionID string) (*Bundle, error) {
	return LoadBundle(root, sessionID)
}

// LoadFromFS loads a replay capture from any fs.FS directory for pure offline replay.
func LoadFromFS(fsys fs.FS, replayDir string) (*Bundle, error) {
	if fsys == nil {
		return nil, ErrCaptureNotFound
	}
	entries, err := fs.ReadDir(fsys, replayDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrCaptureNotFound
		}
		return nil, fmt.Errorf("read replay directory: %w", err)
	}
	type roundEntry struct {
		round int
		name  string
	}
	var rounds []roundEntry
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		match := roundDirRE.FindStringSubmatch(entry.Name())
		if match == nil {
			continue
		}
		round, convErr := strconv.Atoi(match[1])
		if convErr != nil || round <= 0 {
			continue
		}
		rounds = append(rounds, roundEntry{round: round, name: entry.Name()})
	}
	sort.Slice(rounds, func(i, j int) bool { return rounds[i].round < rounds[j].round })
	if len(rounds) == 0 {
		return nil, ErrRoundNotFound
	}

	sessionID := path.Base(path.Dir(replayDir))
	bundle := &Bundle{SchemaVersion: protocol.SchemaVersion, SessionID: sessionID, Rounds: make([]RoundBundle, 0, len(rounds))}
	for _, r := range rounds {
		rb, readErr := loadRoundFS(fsys, path.Join(replayDir, r.name), r.round)
		if readErr != nil {
			return nil, readErr
		}
		bundle.Rounds = append(bundle.Rounds, rb)
	}
	return bundle, nil
}

// LoadLensReports loads only the captured raw lens reports for one session round.
func LoadLensReports(root *statefs.RepoRoot, sessionID string, round int) ([]LensReport, error) {
	if root == nil {
		return nil, ErrCaptureNotFound
	}
	replayRel := path.Join(root.WorktreeRel(sessionsDirName, sessionID), DirName)
	roundRel := path.Join(replayRel, fmt.Sprintf("round-%d", round))
	entries, err := fs.ReadDir(rootFS{root: root}, roundRel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrRoundNotFound
		}
		return nil, fmt.Errorf("read replay round %d: %w", round, err)
	}
	return loadLensReportsFS(rootFS{root: root}, roundRel, entries)
}

// LoadRound loads all captured artifacts for a single session round.
func LoadRound(root *statefs.RepoRoot, sessionID string, round int) (*RoundBundle, error) {
	if root == nil {
		return nil, ErrCaptureNotFound
	}
	replayRel := path.Join(root.WorktreeRel(sessionsDirName, sessionID), DirName)
	roundRel := path.Join(replayRel, fmt.Sprintf("round-%d", round))
	rb, err := loadRoundFS(rootFS{root: root}, roundRel, round)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, ErrRoundNotFound
		}
		return nil, fmt.Errorf("read replay round %d: %w", round, err)
	}
	return &rb, nil
}

func loadRoundFS(fsys fs.FS, roundDir string, round int) (RoundBundle, error) {
	entries, err := fs.ReadDir(fsys, roundDir)
	if err != nil {
		return RoundBundle{}, err
	}
	rb := RoundBundle{Round: round, LensReports: []LensReport{}, LeadExchanges: []LeadExchange{}}
	reports, err := loadLensReportsFS(fsys, roundDir, entries)
	if err != nil {
		return RoundBundle{}, err
	}
	rb.LensReports = reports

	inputs := make(map[string]string)
	outputs := make(map[string]string)
	labels := make(map[string]bool)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		switch {
		case name == "candidate-clusters.json":
			data, readErr := fs.ReadFile(fsys, path.Join(roundDir, name))
			if readErr != nil {
				return RoundBundle{}, fmt.Errorf("read %s: %w", name, readErr)
			}
			rb.CandidateClusters = append(json.RawMessage(nil), data...)
		case leadInputRE.MatchString(name):
			match := leadInputRE.FindStringSubmatch(name)
			data, readErr := fs.ReadFile(fsys, path.Join(roundDir, name))
			if readErr != nil {
				return RoundBundle{}, fmt.Errorf("read %s: %w", name, readErr)
			}
			inputs[match[1]] = string(data)
			labels[match[1]] = true
		case leadOutputRE.MatchString(name):
			match := leadOutputRE.FindStringSubmatch(name)
			data, readErr := fs.ReadFile(fsys, path.Join(roundDir, name))
			if readErr != nil {
				return RoundBundle{}, fmt.Errorf("read %s: %w", name, readErr)
			}
			outputs[match[1]] = string(data)
			labels[match[1]] = true
		}
	}
	orderedLabels := make([]string, 0, len(labels))
	for label := range labels {
		orderedLabels = append(orderedLabels, label)
	}
	sort.Slice(orderedLabels, func(i, j int) bool {
		if orderedLabels[i] == "" {
			return true
		}
		if orderedLabels[j] == "" {
			return false
		}
		return orderedLabels[i] < orderedLabels[j]
	})
	for _, label := range orderedLabels {
		rb.LeadExchanges = append(rb.LeadExchanges, LeadExchange{
			Label:  label,
			Input:  inputs[label],
			Output: outputs[label],
		})
	}
	return rb, nil
}

func loadLensReportsFS(fsys fs.FS, roundDir string, entries []fs.DirEntry) ([]LensReport, error) {
	names := make([]string, 0)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, "lens-report-") && strings.HasSuffix(name, ".json") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	reports := make([]LensReport, 0, len(names))
	for _, name := range names {
		data, err := fs.ReadFile(fsys, path.Join(roundDir, name))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		var report LensReport
		if err := json.Unmarshal(data, &report); err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		if report.SchemaVersion <= 0 {
			report.SchemaVersion = protocol.SchemaVersion
		}
		reports = append(reports, report)
	}
	return reports, nil
}

type rootFS struct {
	root *statefs.RepoRoot
}

func (r rootFS) Open(name string) (fs.File, error) {
	f, err := r.root.Open(name)
	if err != nil {
		return nil, err
	}
	if f == nil {
		return nil, os.ErrNotExist
	}
	return f, nil
}
