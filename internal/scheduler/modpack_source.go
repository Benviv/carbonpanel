// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/athNdev/carbon-panel/pkg/files"
)

// Validation for user-supplied modpack source coordinates.
//
// A scheduled modpack-update task lets a user supply a git URL, a branch and a
// subfolder. Those values reach `exec.CommandContext("git", ...)`, which makes
// two distinct classes of bug reachable:
//
//  1. Argument injection. git parses any argument beginning with "-" as an
//     OPTION, not a value. `git fetch origin <branch>` therefore executes an
//     arbitrary program when branch is
//     `--upload-pack=touch /tmp/pwned`. Verified against real git: the injected
//     command runs. Passing `--` before the positional arguments closes this,
//     and the branch allowlist below rejects it a second time.
//  2. Transport abuse. git's `ext::` transport runs a shell command, and
//     `file://` reaches the local filesystem. Only https:// is accepted.
//
// The subfolder is a path component, so `..` in it escapes the clone cache and
// lets a task rsync arbitrary host files into (or out of) a server directory.

var (
	// ErrInvalidModpackSource is returned for any rejected source coordinate.
	ErrInvalidModpackSource = errors.New("invalid modpack source")

	// gitRefPattern is a conservative allowlist for a branch name: it must
	// start with an alphanumeric (so it can never begin with "-") and may
	// then contain alphanumerics, dot, underscore, slash and hyphen.
	gitRefPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)

	// modpackSourceAllowedSchemes is the set of URL schemes a modpack may be
	// fetched from. https only: the field is documented as an
	// https://github.com/... URL in the proto and the UI renders an HTTPS
	// placeholder, so http:// buys no legitimate use while allowing
	// man-in-the-middle substitution of the modpack contents.
	modpackSourceAllowedSchemes = map[string]bool{
		"https": true,
	}
)

// validateGitBranch rejects any branch that git could reinterpret as an
// option or that contains a traversal sequence.
func validateGitBranch(branch string) error {
	if branch == "" {
		return fmt.Errorf("%w: branch is empty", ErrInvalidModpackSource)
	}
	// Explicit, belt-and-braces: gitRefPattern already forbids a leading "-"
	// but the reason matters enough to state.
	if strings.HasPrefix(branch, "-") {
		return fmt.Errorf("%w: branch %q must not start with '-'", ErrInvalidModpackSource, branch)
	}
	if strings.Contains(branch, "..") {
		return fmt.Errorf("%w: branch %q must not contain '..'", ErrInvalidModpackSource, branch)
	}
	if strings.ContainsAny(branch, "\x00\n\r\t ") {
		return fmt.Errorf("%w: branch %q contains illegal whitespace", ErrInvalidModpackSource, branch)
	}
	if !gitRefPattern.MatchString(branch) {
		return fmt.Errorf("%w: branch %q contains unsupported characters", ErrInvalidModpackSource, branch)
	}
	// git refuses a ref ending in ".lock"; reject it up front for a clearer
	// error than the one git would emit mid-task.
	if strings.HasSuffix(branch, ".lock") {
		return fmt.Errorf("%w: branch %q must not end with '.lock'", ErrInvalidModpackSource, branch)
	}
	return nil
}

// validateGitURL rejects any modpack URL that is not a plain https URL, which
// excludes the `ext::` (shell execution), `file://` (local filesystem) and
// `-`-prefixed (argument injection) forms.
func validateGitURL(raw string) error {
	if raw == "" {
		return fmt.Errorf("%w: git url is empty", ErrInvalidModpackSource)
	}
	if strings.ContainsAny(raw, "\x00\n\r") {
		return fmt.Errorf("%w: git url contains illegal characters", ErrInvalidModpackSource)
	}
	if strings.HasPrefix(raw, "-") {
		return fmt.Errorf("%w: git url must not start with '-'", ErrInvalidModpackSource)
	}
	// A URL with no scheme is parsed by git as a local path. Require a scheme.
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: git url is not a valid URL: %v", ErrInvalidModpackSource, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if !modpackSourceAllowedSchemes[scheme] {
		return fmt.Errorf("%w: git url scheme %q is not allowed (allowed: https)", ErrInvalidModpackSource, u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("%w: git url has no host", ErrInvalidModpackSource)
	}
	return nil
}

// resolveModpackSourceDir resolves the subfolder against the clone cache and
// guarantees the result stays inside it.
//
// It deliberately does NOT use filepath.Join alone: Join cleans "..", which is
// exactly what turns a malicious subfolder into an escape. The cleaned path is
// then re-checked against the cache root with files.Within, which is
// filepath.Rel based and so rejects both ".." escapes and prefix confusion
// (a sibling directory named "<cache>-evil" is not inside "<cache>").
func resolveModpackSourceDir(cacheDir, subfolder string) (string, error) {
	if cacheDir == "" {
		return "", fmt.Errorf("%w: empty cache directory", ErrInvalidModpackSource)
	}
	if filepath.IsAbs(subfolder) || strings.HasPrefix(subfolder, "/") || strings.HasPrefix(subfolder, "\\") || isWindowsAbsolutePath(subfolder) {
		return "", fmt.Errorf("%w: target subfolder %q must be relative", ErrInvalidModpackSource, subfolder)
	}
	// Reject a traversal segment outright rather than relying on confinement
	// alone, so the error message names the actual cause.
	for _, seg := range strings.FieldsFunc(subfolder, func(r rune) bool { return r == '/' || r == '\\' || r == os.PathSeparator }) {
		if seg == ".." {
			return "", fmt.Errorf("%w: target subfolder %q must not contain '..'", ErrInvalidModpackSource, subfolder)
		}
	}

	srcDir := cacheDir
	if subfolder != "" && subfolder != "." {
		srcDir = filepath.Join(cacheDir, subfolder)
	}

	if !files.Within(cacheDir, srcDir) {
		return "", fmt.Errorf("%w: target subfolder %q escapes the modpack cache", ErrInvalidModpackSource, subfolder)
	}
	return srcDir, nil
}

func isWindowsAbsolutePath(value string) bool {
	return len(value) >= 3 && ((value[0] >= 'a' && value[0] <= 'z') || (value[0] >= 'A' && value[0] <= 'Z')) && value[1] == ':' && (value[2] == '/' || value[2] == '\\')
}

// cloneFn is the single point at which the scheduler shells out to
// `git clone` for a user-supplied URL, and fetchFn the equivalent for
// `git fetch`. They are package-level variables so a test can substitute a
// local repository for a remote HTTPS one. Keeping them as narrow function
// seams - rather than opening up the URL allowlist - means the integration
// test can still exercise clone/stage/sync end to end without production
// ever accepting a local path (which would be a host-read primitive).
//
// Every other git invocation in the modpack flow (rev-parse, diff, reset and the
// ref commands below) takes no user-controlled argument, so it needs no seam.
var (
	cloneFn = defaultGitClone
	fetchFn = defaultGitFetch
)

func defaultGitClone(ctx context.Context, url, branch, dir string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", modpackCloneArgs(url, branch, dir)...)
	cmd.Env = hardenedGitEnv(os.Environ())
	return cmd.CombinedOutput()
}

// modpackRecordsKey is a mark that every new clone gets. Git writes it before it
// fetches anything, so a clone that was interrupted has it too. A commit without
// a record in a marked clone is treated as not delivered.
const modpackRecordsKey = "carbon-panel.deliveryrecords"

func modpackCloneArgs(url, branch, dir string) []string {
	return []string{"clone", "--depth", "1", "-c", modpackRecordsKey + "=true", "-b", branch, "--", url, dir}
}

func defaultGitFetch(ctx context.Context, dir, branch string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "fetch", "origin", "--", branch)
	cmd.Env = hardenedGitEnv(os.Environ())
	return cmd.CombinedOutput()
}

// takeModpackCloneTurn waits until no other run uses the clone in cacheDir, and
// returns what ends the turn of this run. The clone's FETCH_HEAD, HEAD and work
// tree are those of the run that wrote them last, so a run that shared them could
// stage or copy the commit of another task. The wait ends when ctx does.
func (s *Scheduler) takeModpackCloneTurn(ctx context.Context, cacheDir string) (func(), error) {
	loaded, _ := s.modpackCloneTurns.LoadOrStore(cacheDir, make(chan struct{}, 1))
	turn := loaded.(chan struct{})
	ended := func() error {
		return fmt.Errorf("wait for a turn on the modpack clone, which the modpack tasks of a server use one at a time: %w", ctx.Err())
	}
	select {
	case turn <- struct{}{}:
		// When the turn is free and ctx has ended, both cases are ready and
		// select takes either. A run whose time has ended does not start.
		if ctx.Err() != nil {
			<-turn
			return nil, ended()
		}
		return sync.OnceFunc(func() { <-turn }), nil
	case <-ctx.Done():
		return nil, ended()
	}
}

// deliveredModpackRef names the commit that a task last staged into the batch or
// synced into the live tree. The clone's HEAD moves to a commit before its files
// are delivered, so HEAD alone cannot tell a later run that staging was refused
// or that the panel stopped in between. The ref is removed before a delivery and
// written after it, so for a task that stages, a stop at any point before that
// leaves the commit due. Tasks of one server share the clone and may use
// different subfolders, so each task has its own ref.
func deliveredModpackRef(taskID string) string {
	return "refs/carbon-panel/delivered/" + taskID
}

// legacyModpackDir holds one file for each modpack task that existed when a legacy
// clone was first used. The file names the commit of the clone at that time and
// stands in for the ref until the task delivers something.
func legacyModpackDir(cacheDir string) string {
	return filepath.Join(cacheDir, ".git", "carbon-panel-legacy-delivered")
}

// writeLegacyModpackFile syncs the file before it appears, so that a power loss
// cannot leave an empty one. It is a variable so that a test can make it fail.
var writeLegacyModpackFile = func(path, commit string) error {
	w, err := files.NewAtomicWriter(path, int64(len(commit)))
	if err != nil {
		return err
	}
	if _, err := w.Write([]byte(commit)); err != nil {
		return errors.Join(err, w.Abort())
	}
	return w.Close()
}

var fullCommit = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// keepLegacyModpackCommit returns the commit that a legacy clone had when it was
// first used, until that commit is counted as delivered. It returns "" for every
// other clone.
//
// A legacy clone has neither the mark nor a trace of delivery records, so nothing
// says what was delivered from it. A clone that was made before the mark has a
// trace once a delivery was started in it, and is treated like a marked one.
//
// The caller reads head first and moves the clone only after this returned no
// error, so whichever run is first, the commit it keeps is the old one.
func (s *Scheduler) keepLegacyModpackCommit(ctx context.Context, cacheDir, head string) (string, error) {
	mark, err := exec.CommandContext(ctx, "git", "-C", cacheDir, "config", "--local", "--default", "", "--get", modpackRecordsKey).Output()
	if err != nil {
		return "", fmt.Errorf("read the settings of the modpack clone: %w", err)
	}
	if strings.TrimSpace(string(mark)) != "" {
		return "", nil
	}
	if _, err := os.Stat(legacyModpackDir(cacheDir)); err == nil {
		return "", nil
	}

	// On Windows, two runs that write and read the file together can fail.
	lock, _ := s.legacyModpackLocks.LoadOrStore(cacheDir, &sync.Mutex{})
	lock.(*sync.Mutex).Lock()
	defer lock.(*sync.Mutex).Unlock()

	// The kept commit comes before the trace, which this version leaves as well.
	path := filepath.Join(cacheDir, ".git", "carbon-panel-legacy-commit")
	kept, err := os.ReadFile(path)
	if err == nil && !fullCommit.Match(kept) {
		// The clone may have moved since, so its commit now could be a new one that
		// is still due. Staging the old one again is the smaller fault.
		s.log.Warn("%s names no commit, so a modpack task without a delivery record counts as not delivered", path)
		return "", nil
	}
	if err == nil {
		return string(kept), nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read the kept commit of the modpack clone: %w", err)
	}
	if used, err := modpackRecordsUsed(ctx, cacheDir); used || err != nil {
		return "", err
	}
	if head == "HEAD" { // Git's answer when the first fetch never finished
		head = strings.Repeat("0", 40)
	}
	if !fullCommit.MatchString(head) {
		return "", fmt.Errorf("the commit of the modpack clone cannot be read: %q", head)
	}
	if err := writeLegacyModpackFile(path, head); err != nil {
		return "", fmt.Errorf("keep the commit of the modpack clone: %w", err)
	}
	return head, nil
}

// modpackRecordsUsed reports whether delivery records were ever used in the
// clone. Git leaves the directory behind when it removes the last one, also if
// there was none. Packed records are only in the list.
func modpackRecordsUsed(ctx context.Context, cacheDir string) (bool, error) {
	if _, err := os.Stat(filepath.Join(cacheDir, ".git", "refs", "carbon-panel")); err == nil {
		return true, nil
	}
	out, err := exec.CommandContext(ctx, "git", "-C", cacheDir, "for-each-ref", "refs/carbon-panel/").Output()
	if err != nil {
		return false, fmt.Errorf("list the delivery records of the modpack clone: %w", err)
	}
	return len(out) > 0, nil
}

// countLegacyModpackCommit counts the commit of a legacy clone as delivered by
// every modpack task that the server has now. Nothing says whether it was, and
// staging it again could replace local edits. The directory appears complete, in
// one rename, so this happens once.
func (s *Scheduler) countLegacyModpackCommit(ctx context.Context, cacheDir, serverID, commit string) error {
	tasks, err := s.store.ListScheduledTasks(ctx, serverID)
	if err != nil {
		return fmt.Errorf("list the tasks that use the modpack clone: %w", err)
	}
	dir := legacyModpackDir(cacheDir)
	tmp, err := os.MkdirTemp(filepath.Dir(dir), filepath.Base(dir)+"-")
	if err != nil {
		return fmt.Errorf("record the commit of a legacy modpack clone: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	for _, task := range tasks {
		if task.TaskType != storage.TaskTypeModpackUpdate {
			continue
		}
		if err := writeLegacyModpackFile(filepath.Join(tmp, task.ID), commit); err != nil {
			return fmt.Errorf("record the commit of a legacy modpack clone: %w", err)
		}
	}
	if err := os.Rename(tmp, dir); err != nil {
		// Another run may have been first. It has written the same commit.
		if _, statErr := os.Stat(dir); statErr != nil {
			return fmt.Errorf("record the commit of a legacy modpack clone: %w", err)
		}
	}
	return nil
}

// deliveredModpackCommit returns "" when the task has no record of a delivery.
func deliveredModpackCommit(ctx context.Context, cacheDir, taskID string) (string, error) {
	out, err := exec.CommandContext(ctx, "git", "-C", cacheDir, "for-each-ref", "--format=%(objectname)", deliveredModpackRef(taskID)).Output()
	if err != nil {
		return "", fmt.Errorf("read the delivered modpack commit: %w", err)
	}
	if commit := strings.TrimSpace(string(out)); commit != "" {
		return commit, nil
	}
	legacy, err := os.ReadFile(filepath.Join(legacyModpackDir(cacheDir), taskID))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read the delivered modpack commit: %w", err)
	}
	return string(legacy), nil
}

func recordDeliveredModpack(ctx context.Context, cacheDir, taskID, commit string) error {
	out, err := exec.CommandContext(ctx, "git", "-C", cacheDir, "update-ref", deliveredModpackRef(taskID), commit).CombinedOutput()
	if err != nil {
		return fmt.Errorf("record the delivered modpack commit: %w: %s", err, out)
	}
	return nil
}

func forgetDeliveredModpack(ctx context.Context, cacheDir, taskID string) error {
	if err := os.Remove(filepath.Join(legacyModpackDir(cacheDir), taskID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove the old record of the delivered modpack commit: %w", err)
	}
	out, err := exec.CommandContext(ctx, "git", "-C", cacheDir, "update-ref", "-d", deliveredModpackRef(taskID)).CombinedOutput()
	if err != nil {
		return fmt.Errorf("remove the old record of the delivered modpack commit: %w: %s", err, out)
	}
	return nil
}

// refusedModpackFile names the commit that a run of the task fetched and whose
// copy into the live tree was refused or failed. The clone is at that commit by
// then, so the task's next run would find nothing new. Only a run of that task
// that copies reads the record.
//
// It is a file and no ref, overwritten in place at one length and never removed:
// a backup archives the clone and fails when a file that it has listed is gone,
// and Git stops at a ref whose commit a restore did not bring back.
func refusedModpackFile(cacheDir, taskID string) (string, error) {
	if !filepath.IsLocal(taskID) || taskID == "." || strings.ContainsAny(taskID, `/\`) {
		return "", fmt.Errorf("modpack task id %q is no file name", taskID)
	}
	return filepath.Join(cacheDir, ".git", "carbon-panel-refused", taskID), nil
}

// refusedModpackCommit returns "" when the task has no record, and when the
// record is cleared or is no commit id. A file that is there and cannot be read
// is an error: it may name a copy that is owed.
func refusedModpackCommit(cacheDir, taskID string) (string, error) {
	path, err := refusedModpackFile(cacheDir, taskID)
	if err != nil {
		return "", nil
	}
	record, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read the record of the modpack commit that was not copied: %w", err)
	}
	if !fullCommit.Match(record) || strings.Trim(string(record), "0") == "" {
		return "", nil
	}
	return string(record), nil
}

// overwriteModpackFile syncs, so that a record that is cleared before a copy
// stays cleared. It is a variable so that a test can make it fail.
var overwriteModpackFile = func(path, value string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteAt([]byte(value), 0)
	return errors.Join(err, f.Sync(), f.Close())
}

// writeRefusedModpack fails with os.ErrNotExist when a rollback has left no clone.
func writeRefusedModpack(cacheDir, taskID, value string) error {
	path, err := refusedModpackFile(cacheDir, taskID)
	if err == nil && !fullCommit.MatchString(value) {
		err = fmt.Errorf("%q is no commit id", value)
	}
	if err != nil {
		return err
	}
	_ = os.Mkdir(filepath.Dir(path), 0o750)
	return overwriteModpackFile(path, value)
}

// clearRefusedModpack does nothing for a task without a record. When it fails,
// the record is as it was: a write can fail after the zeros are in the file.
func clearRefusedModpack(cacheDir, taskID string) error {
	refused, err := refusedModpackCommit(cacheDir, taskID)
	if err != nil || refused == "" {
		return err
	}
	err = writeRefusedModpack(cacheDir, taskID, strings.Repeat("0", len(refused)))
	if err == nil {
		return nil
	}
	if back := writeRefusedModpack(cacheDir, taskID, refused); back != nil {
		err = fmt.Errorf("%w, and the record could not be written back: %v", err, back)
	}
	return fmt.Errorf("clear the record of the modpack commit that was not copied: %w", err)
}

// ValidateModpackUpdateConfigJSON parses a modpack-update task config JSON and
// validates its git source coordinates. Exported so the task RPC service can
// reject a hostile config at create/update time with a clear InvalidArgument,
// instead of letting it sit in the database and fail (or, before this fix,
// execute) hours later when the schedule first fires.
func ValidateModpackUpdateConfigJSON(raw string) error {
	var cfg ModpackUpdateTaskConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return fmt.Errorf("invalid modpack update config: %w", err)
	}
	// An empty git_url is reported by the executor with a clearer message
	// ("git_url is required for modpack update task"); do not shadow it.
	if cfg.GitURL == "" {
		return nil
	}
	return validateModpackSource(cfg)
}

// hardenedGitEnv returns a copy of env for a git child process with the
// transports that can execute code or reach the local filesystem disabled.
// This is defence in depth: the URL allowlist already rejects `ext::` and
// `file://`, but the task config is user data and a second barrier is cheap.
func hardenedGitEnv(env []string) []string {
	out := make([]string, 0, len(env)+2)
	// Strip any inherited value first so we cannot append a duplicate that
	// git reads ambiguously.
	filtered := out[:0]
	for _, kv := range env {
		if strings.HasPrefix(kv, "GIT_ALLOW_PROTOCOL=") || strings.HasPrefix(kv, "GIT_PROTOCOL_FROM_USER=") {
			continue
		}
		filtered = append(filtered, kv)
	}
	out = append(filtered,
		"GIT_ALLOW_PROTOCOL=https",
		"GIT_PROTOCOL_FROM_USER=0",
	)
	return out
}

// validateModpackSource validates every user-supplied source coordinate in one
// call. It is called both when a task is created/updated (so the user gets an
// InvalidArgument error instead of a failed run hours later) and again
// immediately before the git commands execute (so a task row written before
// this fix, or by any other writer, is still safe).
func validateModpackSource(cfg ModpackUpdateTaskConfig) error {
	if err := validateGitURL(cfg.GitURL); err != nil {
		return err
	}
	if err := validateGitBranch(cfg.Branch); err != nil {
		return err
	}
	return nil
}
