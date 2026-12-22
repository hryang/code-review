package pathglob

import (
	"errors"
	"testing"
)

func TestMatch(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		path    string
		want    bool
	}{
		{name: "exact root file", pattern: "go.mod", path: "go.mod", want: true},
		{name: "exact root file rejects nested", pattern: "go.mod", path: "sub/go.mod", want: false},
		{name: "exact nested file", pattern: "src/app/main.go", path: "src/app/main.go", want: true},
		{name: "single segment star matches file", pattern: "internal/*.go", path: "internal/foo.go", want: true},
		{name: "single segment star does not cross slash", pattern: "internal/*.go", path: "internal/sub/foo.go", want: false},
		{name: "question mark wildcard", pattern: "file?.txt", path: "file1.txt", want: true},
		{name: "question mark rejects two chars", pattern: "file?.txt", path: "file12.txt", want: false},
		{name: "character class match", pattern: "logs/[ab].log", path: "logs/a.log", want: true},
		{name: "character class reject", pattern: "logs/[ab].log", path: "logs/c.log", want: false},
		{name: "double star prefix subtree", pattern: "src/hot-path/**", path: "src/hot-path/query.go", want: true},
		{name: "double star prefix deep subtree", pattern: "src/hot-path/**", path: "src/hot-path/a/b/c.go", want: true},
		{name: "double star prefix rejects sibling", pattern: "src/hot-path/**", path: "src/other/query.go", want: false},
		{name: "double star prefix rejects prefix name collision", pattern: "src/hot-path/**", path: "src/hot-path2/query.go", want: false},
		{name: "double star middle zero segments", pattern: "**/auth/**", path: "auth/login.go", want: true},
		{name: "double star middle nested", pattern: "**/auth/**", path: "services/user/auth/jwt/verify.go", want: true},
		{name: "double star middle deep file only", pattern: "**/auth/**", path: "internal/auth/handler.go", want: true},
		{name: "double star middle rejects unrelated", pattern: "**/auth/**", path: "internal/author/handler.go", want: false},
		{name: "double star suffix extension", pattern: "**/*.go", path: "main.go", want: true},
		{name: "double star suffix deep extension", pattern: "**/*.go", path: "a/b/c/main.go", want: true},
		{name: "double star suffix rejects other extension", pattern: "**/*.go", path: "a/b/main.rs", want: false},
		{name: "double star alone matches any", pattern: "**", path: "a/b/c.go", want: true},
		{name: "consecutive double stars", pattern: "src/**/**/api/*.go", path: "src/v1/api/routes.go", want: true},
		{name: "dot slash normalization", pattern: "./src/hot-path/**", path: "src/hot-path/x.go", want: true},
		{name: "backslash normalization", pattern: `src\hot-path\**`, path: `src\hot-path\sub\x.go`, want: true},
		{name: "leading slash normalization", pattern: "/go.mod", path: "go.mod", want: true},
		{name: "empty pattern matches empty path", pattern: "", path: "", want: true},
		{name: "empty pattern rejects non-empty path", pattern: "", path: "a.go", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Match(tc.pattern, tc.path)
			if err != nil {
				t.Fatalf("Match(%q, %q) unexpected error: %v", tc.pattern, tc.path, err)
			}
			if got != tc.want {
				t.Fatalf("Match(%q, %q) = %v, want %v", tc.pattern, tc.path, got, tc.want)
			}
		})
	}
}

func TestMatchInvalidPattern(t *testing.T) {
	invalid := []string{
		"[abc",
		"src/[unclosed/file.go",
		"**/[bad/**",
	}
	for _, pat := range invalid {
		_, err := Match(pat, "src/file.go")
		if !errors.Is(err, ErrInvalidPattern) {
			t.Errorf("Match(%q) error = %v, want ErrInvalidPattern", pat, err)
		}
	}
}

func TestStaticPrefix(t *testing.T) {
	tests := []struct {
		pattern string
		want    string
	}{
		{pattern: "src/hot-path/**", want: "src/hot-path"},
		{pattern: "src/hot-path/sub/*.go", want: "src/hot-path/sub"},
		{pattern: "**/auth/**", want: ""},
		{pattern: "*.go", want: ""},
		{pattern: "go.mod", want: "go.mod"},
		{pattern: "./internal/pkg/[ab]/*.go", want: "internal/pkg"},
		{pattern: "a/b/c/file?.txt", want: "a/b/c"},
		{pattern: "", want: ""},
	}

	for _, tc := range tests {
		t.Run(tc.pattern, func(t *testing.T) {
			if got := StaticPrefix(tc.pattern); got != tc.want {
				t.Fatalf("StaticPrefix(%q) = %q, want %q", tc.pattern, got, tc.want)
			}
		})
	}
}
