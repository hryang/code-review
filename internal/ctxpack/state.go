package ctxpack

type fileDependencyCategory int

const (
	categoryASTSource fileDependencyCategory = iota
	categorySelfContained
	categoryNonASTSource
)

type sourceFileState struct {
	diff        diffFile
	goInfo      *goFileInfo
	lines       []string
	readFailed  bool
	parseFailed bool
	generated   bool
	isGo        bool
	category    fileDependencyCategory
}

type scopeCandidate struct {
	Path        string
	Symbol      string
	Risk        int
	ChangeKind  string
	Contract    bool
	StartLine   int
	EndLine     int
	WindowStart int
	WindowEnd   int
	Windows     []scopeWindowRange
	FullBody    string
	WindowBody  string
	WindowForm  string
}

type scopeWindowRange struct {
	Start int
	End   int
}

type generatedScopeSummary struct {
	Path      string
	Symbol    string
	StartLine int
	EndLine   int
	Body      string
}
