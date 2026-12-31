package reviewer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/hryang/code-review/internal/config"
	"github.com/hryang/code-review/internal/memory"
	"github.com/hryang/code-review/internal/protocol"
	"github.com/hryang/code-review/internal/statefs"
)

const (
	waveCheckpointDirName   = "wave_checkpoint"
	waveCheckpointManifestF = "manifest.json"
	// promptSchemaVersion invalidates cached wave reports whenever the Review
	// Lens prompt contract changes (bumped to 4 for Spec 22 standards
	// pre-inlined <cr_authority_docs> and Complete=true zero-tool locking).
	promptSchemaVersion = 5
)

type waveCheckpointManifest struct {
	SchemaVersion       int    `json:"schema_version"`
	PromptSchemaVersion int    `json:"prompt_schema_version"`
	WholeRepoTreeSHA    string `json:"whole_repo_tree_sha"`
	BaseTreeSHA         string `json:"base_tree_sha"`
	PrecedentsSHA       string `json:"precedents_sha"`
	ConfigSHA           string `json:"config_sha"`
}

type cachedWaveTask struct {
	Report  LensReport              `json:"report"`
	Summary protocol.LensRunSummary `json:"summary"`
}

type waveCheckpoint struct {
	stateRoot *statefs.RepoRoot
	dirRel    string
	manifest  waveCheckpointManifest
}

func openWaveCheckpoint(
	stateRoot *statefs.RepoRoot,
	treeSHA, baseTreeSHA string,
	allPrecedents []memory.Precedent,
	cfg *config.Config,
	noCache bool,
) *waveCheckpoint {
	if stateRoot == nil || strings.TrimSpace(treeSHA) == "" {
		return nil
	}
	want := waveCheckpointManifest{
		SchemaVersion:       protocol.SchemaVersion,
		PromptSchemaVersion: promptSchemaVersion,
		WholeRepoTreeSHA:    treeSHA,
		BaseTreeSHA:         baseTreeSHA,
		PrecedentsSHA:       hashPrecedents(allPrecedents),
		ConfigSHA:           hashConfig(cfg),
	}
	dirRel := stateRoot.WorktreeRel(waveCheckpointDirName)
	manifestRel := path.Join(dirRel, waveCheckpointManifestF)

	if !noCache {
		if existing, ok := readCheckpointManifest(stateRoot, manifestRel); ok && existing == want {
			return &waveCheckpoint{
				stateRoot: stateRoot,
				dirRel:    dirRel,
				manifest:  want,
			}
		}
	}

	_ = stateRoot.RemoveAll(dirRel)
	if err := stateRoot.MkdirAll(dirRel, 0o700); err != nil {
		return nil
	}
	data, err := json.MarshalIndent(want, "", "  ")
	if err != nil {
		return nil
	}
	data = append(data, '\n')
	if err := stateRoot.WriteFileAtomic(manifestRel, data, 0o600); err != nil {
		return nil
	}
	return &waveCheckpoint{
		stateRoot: stateRoot,
		dirRel:    dirRel,
		manifest:  want,
	}
}

func readCheckpointManifest(stateRoot *statefs.RepoRoot, manifestRel string) (waveCheckpointManifest, bool) {
	data, err := stateRoot.ReadFile(manifestRel)
	if err != nil {
		return waveCheckpointManifest{}, false
	}
	var m waveCheckpointManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return waveCheckpointManifest{}, false
	}
	return m, true
}

func (c *waveCheckpoint) taskFingerprint(task *waveTask, specPaths []string) string {
	h := sha256.New()
	writePart := func(s string) {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	writePart(strconv.Itoa(c.manifest.PromptSchemaVersion))
	writePart(c.manifest.WholeRepoTreeSHA)
	writePart(c.manifest.BaseTreeSHA)
	writePart(c.manifest.PrecedentsSHA)
	writePart(c.manifest.ConfigSHA)
	writePart(task.lens.ID)
	writePart(task.lens.Runner)
	writePart(task.lens.Model)
	writePart(string(task.lens.ResolvedSource))
	writePart(task.lens.SkillContent)
	writePart(task.lens.Tier)
	writePart(strings.Join(task.lens.AbsorbedLenses, ","))
	writePart(strconv.FormatBool(task.lens.ZeroTool))
	writePart(strconv.FormatBool(task.lens.HeavyHost))
	if task.repoCtx != nil {
		writePart(strings.Join(task.repoCtx.ShardFiles, "\n"))
		writePart(sha256Hex([]byte(task.repoCtx.NetDiff)))
		writePart(task.repoCtx.StaticDiagnosticsDigest)
	}
	sortedSpecs := slices.Clone(specPaths)
	slices.Sort(sortedSpecs)
	writePart(strings.Join(sortedSpecs, "\n"))
	return hex.EncodeToString(h.Sum(nil))
}

func (c *waveCheckpoint) load(fingerprint string) (lensExecResult, bool) {
	rel := path.Join(c.dirRel, fingerprint+".json")
	data, err := c.stateRoot.ReadFile(rel)
	if err != nil {
		return lensExecResult{}, false
	}
	var entry cachedWaveTask
	if err := json.Unmarshal(data, &entry); err != nil {
		return lensExecResult{}, false
	}
	if entry.Summary.Status != "ok" || strings.TrimSpace(entry.Report.Report) == "" {
		return lensExecResult{}, false
	}
	entry.Summary.DurationMs = 0
	return lensExecResult{
		report:  &entry.Report,
		summary: entry.Summary,
	}, true
}

func (c *waveCheckpoint) store(fingerprint string, res *lensExecResult) {
	if c == nil || res == nil || res.report == nil || res.summary.Status != "ok" || strings.TrimSpace(res.report.Report) == "" {
		return
	}
	entry := cachedWaveTask{
		Report:  *res.report,
		Summary: res.summary,
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return
	}
	rel := path.Join(c.dirRel, fingerprint+".json")
	_ = c.stateRoot.WriteFileAtomic(rel, data, 0o600)
}

func hashPrecedents(all []memory.Precedent) string {
	data, err := json.Marshal(all)
	if err != nil {
		return ""
	}
	return sha256Hex(data)
}

func hashConfig(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return ""
	}
	return sha256Hex(data)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
