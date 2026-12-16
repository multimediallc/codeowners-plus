package git

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/multimediallc/codeowners-plus/pkg/codeowners"
	"github.com/sourcegraph/go-diff/diff"
)

const fetchTimeout = 60 * time.Second

// git spawns a transport helper which inherits the pipe and outlives the kill.
const transportHelperGrace = 2 * time.Second

// gitCommandExecutor defines the interface for executing git commands
type gitCommandExecutor interface {
	execute(command string, args ...string) ([]byte, error)
}

type timeoutExecutor interface {
	executeWithTimeout(timeout time.Duration, command string, args ...string) ([]byte, error)
}

// realGitExecutor implements GitCommandExecutor using os/exec
type realGitExecutor struct {
	dir string
}

func newRealGitExecutor(dir string) *realGitExecutor {
	return &realGitExecutor{dir: dir}
}

func (e *realGitExecutor) execute(command string, args ...string) ([]byte, error) {
	cmd := exec.Command(command, args...)
	cmd.Dir = e.dir
	return cmd.CombinedOutput()
}

func (e *realGitExecutor) executeWithTimeout(timeout time.Duration, command string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Dir = e.dir
	cmd.WaitDelay = transportHelperGrace
	output, err := cmd.CombinedOutput()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return output, fmt.Errorf("%s timed out after %s", command, timeout)
	}
	return output, err
}

type Diff interface {
	AllChanges() []codeowners.DiffFile
	ChangesSince(ref string) ([]codeowners.DiffFile, error)
	Context() DiffContext
}

type GitDiff struct {
	context           DiffContext
	diff              []*diff.FileDiff
	files             []codeowners.DiffFile
	executor          gitCommandExecutor
	fetchOrphanedRefs bool
	hunkFilter        HunkFilter
}

type HunkText struct {
	Name          string
	HeadHunks     []string
	ApprovalHunks []string
}

// HunkFilter reports already-reviewed hunks as indexes into each file's HeadHunks; an unrecognised file, an out-of-range index or any error leaves every hunk in place.
type HunkFilter func(ref string, files []HunkText) (map[string][]int, error)

// DiffOption configures optional GitDiff behavior.
type DiffOption func(*GitDiff)

// WithFetchOrphanedRefs makes ChangesSince fetch a ref git cannot resolve locally and retry once.
func WithFetchOrphanedRefs() DiffOption {
	return func(gd *GitDiff) {
		gd.fetchOrphanedRefs = true
	}
}

// WithHunkFilter routes surviving hunks through filter before they reach an approval.
func WithHunkFilter(filter HunkFilter) DiffOption {
	return func(gd *GitDiff) {
		gd.hunkFilter = filter
	}
}

func NewDiff(context DiffContext, opts ...DiffOption) (Diff, error) {
	executor := newRealGitExecutor(context.Dir)
	return NewDiffWithExecutor(context, executor, opts...)
}

func NewDiffWithExecutor(context DiffContext, executor gitCommandExecutor, opts ...DiffOption) (Diff, error) {
	gitDiff, err := getGitDiff(context, executor)
	if err != nil {
		return nil, err
	}
	diffFiles, err := toDiffFiles(gitDiff)
	if err != nil {
		return nil, err
	}

	gd := &GitDiff{
		context:  context,
		diff:     gitDiff,
		files:    diffFiles,
		executor: executor,
	}
	for _, opt := range opts {
		opt(gd)
	}
	return gd, nil
}

func (gd *GitDiff) AllChanges() []codeowners.DiffFile {
	return gd.files
}

func (gd *GitDiff) ChangesSince(ref string) ([]codeowners.DiffFile, error) {
	olderDiffContext := DiffContext{
		Base:       gd.context.Base,
		Head:       ref,
		Dir:        gd.context.Dir,
		IgnoreDirs: gd.context.IgnoreDirs,
	}
	olderDiff, err := getGitDiff(olderDiffContext, gd.executor)
	if err != nil && gd.fetchOrphanedRefs && looksLikeObjectName(ref) && !gd.refResolvesLocally(ref) {
		if fetchErr := gd.fetchRef(ref); fetchErr != nil {
			err = fmt.Errorf("%w (fetching orphaned ref failed: %v)", err, fetchErr)
		} else if retryDiff, retryErr := getGitDiff(olderDiffContext, gd.executor); retryErr != nil {
			err = fmt.Errorf("%w (retry after fetching orphaned ref failed: %v)", err, retryErr)
		} else {
			olderDiff, err = retryDiff, nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get older diff: %w", err)
	}
	changesContext := changesSinceContext{
		newerDiff: gd.diff,
		olderDiff: olderDiff,
		ref:       ref,
		filter:    gd.hunkFilter,
	}
	diffFiles, err := changesSince(changesContext)
	if err != nil {
		return nil, fmt.Errorf("failed to compute changes since: %w", err)
	}
	return diffFiles, nil
}

func looksLikeObjectName(ref string) bool {
	if len(ref) < 7 || len(ref) > 64 {
		return false
	}
	for i := 0; i < len(ref); i++ {
		if c := ref[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Only an unresolvable ref is worth a fetch; any other diff failure is not.
func (gd *GitDiff) refResolvesLocally(ref string) bool {
	_, err := gd.executor.execute("git", "cat-file", "-e", ref+"^{commit}")
	return err == nil
}

// `git fetch` accepts --upload-pack, which names a command to run, so the ref goes after a `--`.
func (gd *GitDiff) fetchRef(ref string) error {
	args := []string{"fetch", "--no-tags", "origin", "--", ref}
	run := gd.executor.execute
	if executor, ok := gd.executor.(timeoutExecutor); ok {
		run = func(command string, args ...string) ([]byte, error) {
			return executor.executeWithTimeout(fetchTimeout, command, args...)
		}
	}
	// git puts the reason on stderr; the exit status alone says nothing useful.
	if output, err := run("git", args...); err != nil {
		return fmt.Errorf("%s\n%s", err, output)
	}
	return nil
}

func (gd *GitDiff) Context() DiffContext {
	return gd.context
}

type DiffContext struct {
	Base       string
	Head       string
	Dir        string
	IgnoreDirs []string
}

type changesSinceContext struct {
	newerDiff []*diff.FileDiff
	olderDiff []*diff.FileDiff
	ref       string
	filter    HunkFilter
}

func diffToFilename(d *diff.FileDiff) string {
	// For regular diffs, NewName/OrigName come from the "--- a/<path>" /
	// "+++ b/<path>" headers and carry an "a/"/"b/" prefix to strip. For
	// deleted files NewName is "/dev/null". For binary files git emits no
	// "---"/"+++" lines (only "Binary files a/<path> and b/<path> differ"),
	// leaving both fields empty — recover the path from the "diff --git"
	// extended header instead.
	if len(d.NewName) > 2 && d.NewName != "/dev/null" {
		return d.NewName[2:]
	}
	if len(d.OrigName) > 2 && d.OrigName != "/dev/null" {
		return d.OrigName[2:]
	}
	return filenameFromExtendedHeader(d.Extended)
}

func filenameFromExtendedHeader(headers []string) string {
	for _, h := range headers {
		rest, ok := strings.CutPrefix(h, "diff --git ")
		if !ok {
			continue
		}
		// Quoted form: "a/<path>" "b/<path>" (paths needing escaping).
		if idx := strings.LastIndex(rest, ` "b/`); idx >= 0 {
			return strings.TrimSuffix(rest[idx+len(` "b/`):], `"`)
		}
		// Unquoted form: a/<path> b/<path>
		if idx := strings.LastIndex(rest, " b/"); idx >= 0 {
			return rest[idx+len(" b/"):]
		}
	}
	return ""
}

// Parse the diff output to get the file names and hunks
func toDiffFiles(fileDiffs []*diff.FileDiff) ([]codeowners.DiffFile, error) {
	diffFiles := make([]codeowners.DiffFile, 0, len(fileDiffs))

	for _, d := range fileDiffs {
		fileName := diffToFilename(d)

		newDiffFile := codeowners.DiffFile{
			FileName: fileName,
			Hunks:    make([]codeowners.HunkRange, 0, len(d.Hunks)),
		}
		for _, hunk := range d.Hunks {
			newHunkRange := codeowners.HunkRange{
				Start: int(hunk.NewStartLine),
				End:   int(hunk.NewStartLine + hunk.NewLines - 1),
			}
			newDiffFile.Hunks = append(newDiffFile.Hunks, newHunkRange)
		}
		diffFiles = append(diffFiles, newDiffFile)
	}
	return diffFiles, nil
}

// Get Changes between two diffs
func changesSince(context changesSinceContext) ([]codeowners.DiffFile, error) {
	// Get hash of hunks in both diffs
	// For each file, filter out hunks that are in oldDiff
	// if len(hunks) > 0, add to diffFiles
	oldHunkHashes := make(map[[32]byte]bool)
	for _, d := range context.olderDiff {
		for _, h := range d.Hunks {
			oldHunkHashes[hunkHash(h)] = true
		}
	}

	survivors := make([]survivingHunks, 0, len(context.newerDiff))

	for _, d := range context.newerDiff {
		file := survivingHunks{name: diffToFilename(d)}
		for _, hunk := range d.Hunks {
			if !oldHunkHashes[hunkHash(hunk)] {
				file.hunks = append(file.hunks, survivingHunk{
					rng: codeowners.HunkRange{
						Start: int(hunk.NewStartLine),
						End:   int(hunk.NewStartLine + hunk.NewLines - 1),
					},
					body: string(hunk.Body),
				})
			}
		}
		survivors = append(survivors, file)
	}

	if context.filter != nil {
		survivors = applyHunkFilter(context, survivors)
	}

	diffFiles := make([]codeowners.DiffFile, 0, len(survivors))
	for _, file := range survivors {
		// Binary files have no hunks; staleness is intentionally not tracked
		// for them (there is no hunk content to hash against the older diff).
		if len(file.hunks) == 0 {
			continue
		}
		diffFiles = append(diffFiles, codeowners.DiffFile{
			FileName: file.name,
			Hunks:    file.ranges(),
		})
	}
	return diffFiles, nil
}

type survivingHunk struct {
	rng  codeowners.HunkRange
	body string
}

type survivingHunks struct {
	name  string
	hunks []survivingHunk
}

func (f survivingHunks) bodies() []string {
	out := make([]string, 0, len(f.hunks))
	for _, h := range f.hunks {
		out = append(out, h.body)
	}
	return out
}

func (f survivingHunks) ranges() []codeowners.HunkRange {
	out := make([]codeowners.HunkRange, 0, len(f.hunks))
	for _, h := range f.hunks {
		out = append(out, h.rng)
	}
	return out
}

// A path a filter cannot address is a path it must not be asked about: a
// typechange gives one path two entries and the answer is keyed by name.
func addressableNames(survivors []survivingHunks) map[string]bool {
	count := make(map[string]int, len(survivors))
	for _, file := range survivors {
		count[file.name]++
	}
	names := make(map[string]bool, len(survivors))
	for _, file := range survivors {
		if len(file.hunks) > 0 && count[file.name] == 1 {
			names[file.name] = true
		}
	}
	return names
}

// applyHunkFilter drops the hunks the filter reports as already reviewed; any error, or any answer about something unasked, changes nothing.
func applyHunkFilter(context changesSinceContext, survivors []survivingHunks) []survivingHunks {
	survivorNames := addressableNames(survivors)
	if len(survivorNames) == 0 {
		return survivors
	}

	// Only the surviving files can be asked about, and olderDiff covers the whole PR.
	approvalBodies := make(map[string][]string, len(survivorNames))
	for _, d := range context.olderDiff {
		name := diffToFilename(d)
		if !survivorNames[name] {
			continue
		}
		for _, hunk := range d.Hunks {
			approvalBodies[name] = append(approvalBodies[name], string(hunk.Body))
		}
	}

	files := make([]HunkText, 0, len(survivorNames))
	for _, file := range survivors {
		if !survivorNames[file.name] {
			continue
		}
		files = append(files, HunkText{
			Name:          file.name,
			HeadHunks:     file.bodies(),
			ApprovalHunks: approvalBodies[file.name],
		})
	}

	reviewed, err := context.filter(context.ref, files)
	if err != nil || len(reviewed) == 0 {
		return survivors
	}

	filtered := make([]survivingHunks, 0, len(survivors))
	for _, file := range survivors {
		indexes, ok := reviewed[file.name]
		if !ok || len(indexes) == 0 || !survivorNames[file.name] {
			filtered = append(filtered, file)
			continue
		}
		drop := make(map[int]bool, len(indexes))
		for _, index := range indexes {
			if index < 0 || index >= len(file.hunks) {
				// An answer about an unsent hunk voids the answer for this file.
				drop = nil
				break
			}
			drop[index] = true
		}
		if drop == nil {
			filtered = append(filtered, file)
			continue
		}
		kept := survivingHunks{name: file.name}
		for i, hunk := range file.hunks {
			if !drop[i] {
				kept.hunks = append(kept.hunks, hunk)
			}
		}
		filtered = append(filtered, kept)
	}
	return filtered
}

func getGitDiff(data DiffContext, executor gitCommandExecutor) ([]*diff.FileDiff, error) {
	cmdOutput, err := executor.execute("git", "diff", "-U0", fmt.Sprintf("%s...%s", data.Base, data.Head))
	if err != nil {
		return nil, fmt.Errorf("diff Error: %s\n%s", err, cmdOutput)
	}
	gitDiff, err := diff.ParseMultiFileDiff(cmdOutput)
	if err != nil {
		return nil, err
	}
	gitDiff = slices.DeleteFunc(gitDiff, func(d *diff.FileDiff) bool {
		return isIgnored(diffToFilename(d), data.IgnoreDirs)
	})
	return gitDiff, nil
}

// CleanIgnorePatterns prepares the `ignore` config entries for matching against
// diff paths. Surrounding whitespace is trimmed, any leading `/` or `./` is
// stripped (diff paths are relative to the repository root) and repeated `/` are
// collapsed; each change is reported to warn, as are invalid glob patterns. An
// invalid pattern is kept: it can still match as a path prefix.
func CleanIgnorePatterns(ignore []string, warn io.Writer) []string {
	cleaned := make([]string, 0, len(ignore))
	for _, pattern := range ignore {
		trimmed := pattern
		for {
			next := stripLeadingRoot(strings.TrimSpace(trimmed))
			if next == trimmed {
				break
			}
			trimmed = next
		}
		for strings.Contains(trimmed, "//") {
			trimmed = strings.ReplaceAll(trimmed, "//", "/")
		}
		if trimmed != pattern {
			_, _ = fmt.Fprintf(warn, "WARNING: `ignore` entry %q cleaned to %q (surrounding whitespace, leading `/` or `./`, and repeated `/` are not used)\n", pattern, trimmed)
		}
		if trimmed == "" {
			continue
		}
		if !doublestar.ValidatePattern(trimmed) {
			_, _ = fmt.Fprintf(warn, "WARNING: Invalid glob pattern in `ignore` entry (only prefix matching applies): %s\n", trimmed)
		}
		cleaned = append(cleaned, trimmed)
	}
	return cleaned
}

// stripLeadingRoot removes every leading `/` and `./` from pattern.
func stripLeadingRoot(pattern string) string {
	for {
		switch {
		case strings.HasPrefix(pattern, "/"):
			pattern = pattern[1:]
		case strings.HasPrefix(pattern, "./"):
			pattern = pattern[2:]
		default:
			return pattern
		}
	}
}

// isIgnored reports whether fileName matches an ignore entry, either as a path
// prefix or as a doublestar glob pattern. Invalid patterns never match as globs.
func isIgnored(fileName string, ignore []string) bool {
	for _, pattern := range ignore {
		if strings.HasPrefix(fileName, pattern) {
			return true
		}
		if match, _ := doublestar.Match(pattern, fileName); match {
			return true
		}
	}
	return false
}

const (
	addedLine      = '+'
	removedLine    = '-'
	noNewlineAtEOF = '\\'
)

func splitLine(data []byte) (line, rest []byte) {
	i := bytes.IndexByte(data, '\n')
	if i < 0 {
		return data, nil
	}
	return bytes.TrimSuffix(data[:i], []byte("\r")), data[i+1:]
}

func hunkHash(hunk *diff.Hunk) [32]byte {
	sum := sha256.New()
	var line []byte

	for data := hunk.Body; len(data) > 0; {
		line, data = splitLine(data)
		if len(line) == 0 {
			continue
		}
		switch line[0] {
		case addedLine, removedLine, noNewlineAtEOF:
			_, _ = sum.Write(line)
			_, _ = sum.Write([]byte{'\n'})
		}
	}
	return [32]byte(sum.Sum(nil))
}
