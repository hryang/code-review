package ctxpack

type sourceFileState struct {
	diff        diffFile
	goInfo      *goFileInfo
	lines       []string
	readFailed  bool
	parseFailed bool
	generated   bool
	isGo        bool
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
	FullBody    string
	WindowBody  string
	WindowForm  string
}

type generatedScopeSummary struct {
	Path      string
	Symbol    string
	StartLine int
	EndLine   int
	Body      string
}
