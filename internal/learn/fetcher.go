package learn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/hryang/code-review/internal/procgroup"
)

type ghPRListItem struct {
	Number   int         `json:"number"`
	Title    string      `json:"title"`
	Body     string      `json:"body"`
	MergedAt string      `json:"mergedAt"` //nolint:tagliatelle // matches gh pr list --json mergedAt field name
	Files    []ghPRFile  `json:"files"`
	Reviews  []ghReview  `json:"reviews"`
	Comments []ghComment `json:"comments"`
}

type ghPRFile struct {
	Path string `json:"path"`
}

type ghAuthor struct {
	Login string `json:"login"`
	IsBot bool   `json:"is_bot"`
	Type  string `json:"type"`
}

type ghReview struct {
	Author *ghAuthor `json:"author"`
	State  string    `json:"state"`
	Body   string    `json:"body"`
}

type ghComment struct {
	Author *ghAuthor `json:"author"`
	Body   string    `json:"body"`
}

type ghPullComment struct {
	User     *ghAuthor `json:"user"`
	Path     string    `json:"path"`
	DiffHunk string    `json:"diff_hunk"`
	Body     string    `json:"body"`
	HTMLURL  string    `json:"html_url"`
}

type prEnvelope struct {
	PRs []PRRecord `json:"prs"`
}

// FetchPRs retrieves merged PR discussions either from an offline --input JSON file
// or via read-only invocations of the local gh CLI.
func FetchPRs(ctx context.Context, opts *Options, limit int) ([]PRRecord, string, error) {
	if opts == nil {
		return nil, "", errors.New("learn options must not be nil")
	}
	if inputPath := strings.TrimSpace(opts.InputPath); inputPath != "" {
		prs, err := LoadPRsFromFile(inputPath)
		if err != nil {
			return nil, SourceModeInputFile, err
		}
		return prs, SourceModeInputFile, nil
	}

	prs, err := fetchPRsViaGH(ctx, opts, limit)
	if err != nil {
		return nil, SourceModeGH, err
	}
	return prs, SourceModeGH, nil
}

// LoadPRsFromFile reads and parses a JSON array of PRRecord items (or {"prs": [...]})
// from inputPath.
func LoadPRsFromFile(inputPath string) ([]PRRecord, error) {
	cleanPath := filepath.Clean(inputPath)
	raw, err := os.ReadFile(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("read input PR file %q: %w", inputPath, err)
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("input PR file %q is empty", inputPath)
	}

	if trimmed[0] == '{' {
		var env prEnvelope
		if decErr := json.Unmarshal(trimmed, &env); decErr != nil {
			return nil, fmt.Errorf("parse input PR file %q: %w", inputPath, decErr)
		}
		if env.PRs == nil {
			return nil, fmt.Errorf("parse input PR file %q: expected JSON array or object with \"prs\" field", inputPath)
		}
		return env.PRs, nil
	}

	var prs []PRRecord
	if unmarshalErr := json.Unmarshal(trimmed, &prs); unmarshalErr != nil {
		return nil, fmt.Errorf("parse input PR file %q: %w", inputPath, unmarshalErr)
	}
	return prs, nil
}

func fetchPRsViaGH(ctx context.Context, opts *Options, limit int) ([]PRRecord, error) {
	ghBin := strings.TrimSpace(opts.GHBin)
	if ghBin == "" {
		ghBin = DefaultGHBinary
	}

	runCmd := opts.RunCmd
	if runCmd == nil {
		if _, err := exec.LookPath(ghBin); err != nil {
			return nil, fmt.Errorf("gh CLI (%q) not found; install gh and run 'gh auth login', or pass --input <prs.json>: %w", ghBin, err)
		}
		runCmd = defaultRunCommand(opts.RepoRoot)
	}

	repoSlug, err := resolveRepoSlug(ctx, runCmd, ghBin, opts.Repo)
	if err != nil {
		return nil, err
	}

	listArgs := []string{
		"pr", "list",
		"--state", "merged",
		"--limit", strconv.Itoa(limit),
		"--json", "number,title,body,mergedAt,files,reviews,comments",
	}
	if repoSlug != "" {
		listArgs = append(listArgs, "--repo", repoSlug)
	}

	rawList, err := runCmd(ctx, ghBin, listArgs...)
	if err != nil {
		return nil, wrapGHError("list merged PRs", err)
	}

	var items []ghPRListItem
	if unmarshalErr := json.Unmarshal(bytes.TrimSpace(rawList), &items); unmarshalErr != nil {
		return nil, fmt.Errorf("parse gh pr list JSON: %w", unmarshalErr)
	}

	prs := make([]PRRecord, 0, len(items))
	for i := range items {
		item := &items[i]
		threads, threadErr := fetchPRThreads(ctx, runCmd, ghBin, repoSlug, item.Number)
		if threadErr != nil {
			return nil, threadErr
		}
		prs = append(prs, convertGHPRItem(item, threads))
	}
	return prs, nil
}

func resolveRepoSlug(ctx context.Context, runCmd func(context.Context, string, ...string) ([]byte, error), ghBin, explicit string) (string, error) {
	trimmed := strings.TrimSpace(explicit)
	if trimmed != "" {
		parts := strings.Split(trimmed, "/")
		if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
			return "", fmt.Errorf("invalid --repo %q: expected <owner>/<name>", explicit)
		}
		return strings.TrimSpace(parts[0]) + "/" + strings.TrimSpace(parts[1]), nil
	}

	out, err := runCmd(ctx, ghBin, "repo", "view", "--json", "nameWithOwner", "--jq", ".nameWithOwner")
	if err != nil {
		return "", wrapGHError("resolve repository nameWithOwner", err)
	}
	slug := strings.TrimSpace(string(out))
	if slug == "" || !strings.Contains(slug, "/") {
		return "", fmt.Errorf("unexpected repository slug %q from gh repo view; pass --repo <owner>/<name>", slug)
	}
	return slug, nil
}

func fetchPRThreads(ctx context.Context, runCmd func(context.Context, string, ...string) ([]byte, error), ghBin, repoSlug string, number int) ([]PRThread, error) {
	apiPath := fmt.Sprintf("repos/%s/pulls/%d/comments", repoSlug, number)
	raw, err := runCmd(ctx, ghBin, "api", apiPath)
	if err != nil {
		return nil, wrapGHError(fmt.Sprintf("fetch inline comments for PR #%d", number), err)
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return make([]PRThread, 0), nil
	}

	var comments []ghPullComment
	if unmarshalErr := json.Unmarshal(trimmed, &comments); unmarshalErr != nil {
		return nil, fmt.Errorf("parse gh api comments JSON for PR #%d: %w", number, unmarshalErr)
	}

	threads := make([]PRThread, 0, len(comments))
	for i := range comments {
		c := &comments[i]
		author, isBot := extractGHAuthor(c.User)
		threads = append(threads, PRThread{
			Author:   author,
			IsBot:    isBot,
			Path:     c.Path,
			DiffHunk: c.DiffHunk,
			Body:     c.Body,
			URL:      c.HTMLURL,
		})
	}
	return threads, nil
}

func convertGHPRItem(item *ghPRListItem, threads []PRThread) PRRecord {
	changedFiles := make([]string, 0, len(item.Files))
	for i := range item.Files {
		if p := strings.TrimSpace(item.Files[i].Path); p != "" {
			changedFiles = append(changedFiles, p)
		}
	}

	reviews := make([]PRReview, 0, len(item.Reviews))
	for i := range item.Reviews {
		author, isBot := extractGHAuthor(item.Reviews[i].Author)
		reviews = append(reviews, PRReview{
			Author: author,
			IsBot:  isBot,
			State:  item.Reviews[i].State,
			Body:   item.Reviews[i].Body,
		})
	}

	comments := make([]PRComment, 0, len(item.Comments))
	for i := range item.Comments {
		author, isBot := extractGHAuthor(item.Comments[i].Author)
		comments = append(comments, PRComment{
			Author: author,
			IsBot:  isBot,
			Body:   item.Comments[i].Body,
		})
	}

	return PRRecord{
		Number:       item.Number,
		Title:        item.Title,
		Body:         item.Body,
		MergedAt:     item.MergedAt,
		ChangedFiles: changedFiles,
		Reviews:      reviews,
		Comments:     comments,
		Threads:      threads,
	}
}

func extractGHAuthor(a *ghAuthor) (login string, isBot bool) {
	if a == nil {
		return "", false
	}
	bot := a.IsBot || strings.EqualFold(a.Type, "Bot")
	return strings.TrimSpace(a.Login), bot
}

func defaultRunCommand(dir string) func(ctx context.Context, name string, args ...string) ([]byte, error) {
	return func(ctx context.Context, name string, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, name, args...)
		procgroup.Configure(cmd, 0)
		if strings.TrimSpace(dir) != "" {
			cmd.Dir = dir
		}
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			detail := strings.TrimSpace(stderr.String())
			if detail == "" {
				detail = strings.TrimSpace(stdout.String())
			}
			if detail != "" {
				return nil, fmt.Errorf("%w: %s", err, detail)
			}
			return nil, err
		}
		return stdout.Bytes(), nil
	}
}

func wrapGHError(action string, err error) error {
	msg := strings.ToLower(err.Error())
	authKeywords := []string{
		"auth login",
		"not logged into",
		"http 401",
		"http 403",
		"bad credentials",
		"authentication",
		"gh_token",
		"github_token",
	}
	for _, kw := range authKeywords {
		if strings.Contains(msg, kw) {
			return fmt.Errorf("gh authentication required to %s; run 'gh auth login' or pass --input <prs.json>: %w", action, err)
		}
	}
	return fmt.Errorf("gh failed to %s (run 'gh auth login' or pass --input <prs.json>): %w", action, err)
}
