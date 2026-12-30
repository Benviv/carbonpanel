// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	storage "github.com/athNdev/carbon-panel/internal/db"
	"github.com/stretchr/testify/require"
)

// followedPack is a task that follows the ref "pack" of the fixture's remote,
// which is a branch, a lightweight tag or an annotated tag.
type followedPack struct {
	*modpackStageFixture
	kind string
	own  *storage.ScheduledTask
	// execution is the record of the last run.
	execution *storage.TaskExecution
}

var packRefKinds = []string{"branch", "lightweight tag", "annotated tag"}

func followPack(t *testing.T, kind string, cfg ModpackUpdateTaskConfig) *followedPack {
	t.Helper()
	p := &followedPack{modpackStageFixture: newModpackStageFixture(t), kind: kind}
	if kind == "branch" {
		p.git(p.remoteRepo, "checkout", "-b", "pack")
	}
	p.tag()
	cfg.GitURL, cfg.Branch = "https://example.invalid/modpack.git", "pack"
	body, err := json.Marshal(cfg)
	require.NoError(t, err)
	p.own = p.task("git-modpack-followed")
	p.own.Config = string(body)
	return p
}

// tag puts a tag on the newest commit. A branch is there already.
func (p *followedPack) tag() {
	p.t.Helper()
	switch p.kind {
	case "lightweight tag":
		p.git(p.remoteRepo, "tag", "-f", "pack")
	case "annotated tag":
		p.git(p.remoteRepo, "tag", "-f", "-a", "-m", "a release", "pack")
	}
}

// release moves the ref to a new commit.
func (p *followedPack) release(version string) {
	p.t.Helper()
	p.push(version)
	p.tag()
}

// runID matches the ids that differ from one run of a test to the next: those of
// commits, whole or cut short, and those of rows.
var runID = regexp.MustCompile(`\b[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}\b|\b[0-9a-f]{7,64}\b`)

// filesIn lists the files below root with their content. It leaves out the
// panel's own folders at the top of a data folder, and the folder of Git, which
// a copy without rsync brings along.
func (p *followedPack) filesIn(root string) []string {
	p.t.Helper()
	found := []string{}
	require.NoError(p.t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == root {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" || strings.HasPrefix(d.Name(), ".carbon-panel") && filepath.Dir(path) == root {
				return filepath.SkipDir
			}
			return nil
		}
		body, err := os.ReadFile(path)
		rel, _ := filepath.Rel(root, path)
		found = append(found, filepath.ToSlash(rel)+"="+string(body))
		return err
	}))
	return found
}

// run runs the task as the schedule does. It returns what the run said, without
// the ids, and what is pending and live afterwards.
func (p *followedPack) run() string {
	p.t.Helper()
	ctx := context.Background()
	execution, _ := p.s.executeTask(ctx, p.own, "scheduled", 0, nil)
	require.NotNil(p.t, execution)
	p.execution = execution
	rows, err := p.store.ListStagedContent(ctx, p.server.ID)
	require.NoError(p.t, err)
	pending := []string{}
	for _, row := range rows {
		pending = append(pending, fmt.Sprint(p.filesIn(filepath.Join(p.server.DataPath, filepath.FromSlash(row.StagePath)))))
	}
	said := strings.ReplaceAll(runID.ReplaceAllString(execution.Output+" | "+execution.Error, "<id>"), "\n", " / ")
	return fmt.Sprintf("%s: %s; pending %v; live %v", execution.Status, said, pending, p.filesIn(p.server.DataPath))
}

// An annotated tag is delivered once, as a branch and a lightweight tag are. For
// an annotated tag FETCH_HEAD names the tag object and the clone is at the commit,
// so the two never compared equal and every run delivered the commit again.
func TestModpackUpdate_TagIsDeliveredOnce(t *testing.T) {
	for _, kind := range packRefKinds {
		t.Run(kind+", staged", func(t *testing.T) {
			p := followPack(t, kind, ModpackUpdateTaskConfig{StageIntoBatch: true})
			require.Contains(t, p.run(), "Initial modpack clone successful")
			for range 2 {
				require.Contains(t, p.run(), `completed: Modpack is up to date at commit <id> (no updates) | ; pending [[config/modpack.json={"version": "1.0.0"}]];`)
			}
			p.release(`{"version": "1.1.0"}`)
			require.Contains(t, p.run(), "Updated modpack from commit <id> to <id>; staged into the open batch")
			commit := p.git(p.remoteRepo, "rev-parse", "pack^{commit}")
			require.Equal(t, commit, p.git(p.cacheDir, "rev-parse", deliveredModpackRef(p.own.ID)), "the delivery record")
			require.Contains(t, p.execution.Output, "to "+commit[:8]+";")
			require.Contains(t, p.run(), `up to date at commit <id> (no updates) | ; pending [[config/modpack.json={"version": "1.0.0"}] [config/modpack.json={"version": "1.1.0"}]];`)
		})
		t.Run(kind+", copied", func(t *testing.T) {
			p := followPack(t, kind, ModpackUpdateTaskConfig{})
			require.Contains(t, p.run(), `live [config/modpack.json={"version": "1.0.0"}]`)
			// A run that copies again would replace what the operator changed.
			require.NoError(t, os.WriteFile(filepath.Join(p.server.DataPath, "config", "modpack.json"), []byte("local edit"), 0o644))
			for range 2 {
				require.Contains(t, p.run(), "completed: Modpack is up to date at commit <id> (no updates) | ; pending []; live [config/modpack.json=local edit]")
			}
			p.release(`{"version": "1.1.0"}`)
			require.Contains(t, p.run(), `live [config/modpack.json={"version": "1.1.0"}]`)
		})
	}
}
