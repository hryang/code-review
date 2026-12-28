package ctxpack

import (
	"io/fs"
	"strings"
)

// CallSite is one 1-hop reference to a changed exported symbol, with a
// rendered source slice around the reference.
type CallSite struct {
	Path         string
	PkgDir       string
	Function     string
	StartLine    int
	EndLine      int
	Body         string
	InShard      bool
	IsTest       bool
	Dist         int
	CrossPackage bool
}

// CallEdge connects a wave contract-changed exported symbol definition to its
// filtered 1-hop caller sites. Same-name references in files that neither share
// the definition package nor import it are excluded.
type CallEdge struct {
	DefPath    string
	DefDir     string
	Symbol     string
	SearchName string
	ChangeKind string
	IsMethod   bool
	IsField    bool
	Contract   bool
	Risk       int
	Sites      []CallSite
}

// CrossPackageSites returns only caller sites outside the definition package.
func (e *CallEdge) CrossPackageSites() []CallSite {
	if e == nil {
		return nil
	}
	out := make([]CallSite, 0, len(e.Sites))
	for _, site := range e.Sites {
		if site.CrossPackage {
			out = append(out, site)
		}
	}
	return out
}

// WaveCallEdges finds deterministic cross-package 1-hop definition-caller edges
// and call-site slices for all wave contract-changed exported symbols, reusing
// the same Go import/package filtering rules as the shard context pack.
func WaveCallEdges(src fs.FS, netDiff string) []CallEdge {
	states := buildWaveSourceStates(src, netDiff)
	changes := analyzeContractChanges(states, src)
	out := make([]CallEdge, 0, len(changes))
	for _, ch := range changes {
		edge := CallEdge{
			DefPath:    ch.Path,
			DefDir:     ch.DefDir,
			Symbol:     ch.Symbol,
			SearchName: ch.SearchName,
			ChangeKind: ch.ChangeKind,
			IsMethod:   ch.IsMethod,
			IsField:    ch.IsField,
			Contract:   ch.Contract,
			Risk:       ch.Risk,
			Sites:      make([]CallSite, 0, len(ch.Sites)),
		}
		for _, site := range ch.Sites {
			edge.Sites = append(edge.Sites, CallSite{
				Path:         site.Path,
				PkgDir:       site.PkgDir,
				Function:     site.Function,
				StartLine:    site.StartLine,
				EndLine:      site.EndLine,
				Body:         site.Body,
				InShard:      site.InShard,
				IsTest:       site.IsTest,
				Dist:         site.Dist,
				CrossPackage: !isSamePackageDir(site.PkgDir, ch.DefDir),
			})
		}
		out = append(out, edge)
	}
	return out
}

func buildWaveSourceStates(src fs.FS, netDiff string) []*sourceFileState {
	files := parseDiffFiles(netDiff)
	states := make([]*sourceFileState, 0, len(files))
	for i := range files {
		f := &files[i]
		if isLockfileFile(f) {
			continue
		}
		states = append(states, buildWaveSourceState(src, f))
	}
	return states
}

func buildWaveSourceState(src fs.FS, f *diffFile) *sourceFileState {
	st := &sourceFileState{diff: *f, isGo: strings.HasSuffix(f.Path, ".go")}
	switch f.Status {
	case "A":
		return st
	case "D":
		oldSrc := deletedGoSource(f)
		st.lines = splitSourceLines(oldSrc)
		if st.isGo {
			if info, err := parseGoFile(f.Path, []byte(oldSrc)); err == nil {
				st.goInfo = info
				st.generated = info.Generated
			}
		}
		return st
	default:
		data, err := readSnapshotFile(src, f.Path)
		if err != nil {
			st.readFailed = true
			return st
		}
		st.lines = splitSourceLines(string(data))
		if st.isGo {
			if info, err := parseGoFile(f.Path, data); err == nil {
				st.goInfo = info
				st.generated = info.Generated
			}
		}
		return st
	}
}
