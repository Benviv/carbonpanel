// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package docscheck

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

var (
	skillItem    = regexp.MustCompile(`(?m)^- \[[^\]]*\]\(\.agents/skills/(?:.|\n  )*`)
	markdownLink = regexp.MustCompile(`(?m)(?:\]\(|^ *\[[^\]]+\]: +)([^)#\s]*)#?([^)\s]*)`)
	fencedBlock  = regexp.MustCompile("(?ms)^ *```.*?^ *```")
	headingLine  = regexp.MustCompile(`(?m)^#+ +(.+)$`)
	notInSlug    = regexp.MustCompile(`[^a-z0-9 _-]`)
)

// checkAgentSkills reports where the AGENTS.md list and the links inside each
// skill have drifted from the files they point to, and missing test prompts.
func checkAgentSkills(root string) []string {
	var problems []string
	read := func(path string) string {
		raw, err := os.ReadFile(path)
		if err != nil {
			problems = append(problems, "cannot read "+filepath.ToSlash(strings.TrimPrefix(path, root)))
		}
		return strings.ReplaceAll(string(raw), "\r\n", "\n")
	}

	guide := read(filepath.Join(root, "AGENTS.md"))
	listed := map[string]int{}
	for _, item := range skillItem.FindAllString(guide, -1) {
		listed[strings.Join(strings.Fields(item), " ")]++
	}
	dirs, err := filepath.Glob(filepath.Join(root, ".agents", "skills", "*"))
	if err != nil || len(dirs) == 0 {
		return append(problems, "no skills found")
	}
	if n := strings.Count(guide, ".agents/skills/"); n != len(dirs) {
		problems = append(problems, fmt.Sprintf("AGENTS.md mentions %d skills, but %d exist", n, len(dirs)))
	}
	for _, dir := range dirs {
		name, text := filepath.Base(dir), read(filepath.Join(dir, "SKILL.md"))
		var meta struct{ Name, Description string }
		front, _, _ := strings.Cut(strings.TrimPrefix(text, "---\n"), "\n---\n")
		err := yaml.Unmarshal([]byte(front), &meta)
		if err != nil || !strings.HasPrefix(text, "---\n") || meta.Name != name || meta.Description == "" {
			problems = append(problems, name+": frontmatter needs this name and a description")
		}
		want := fmt.Sprintf("- [%s](.agents/skills/%s/SKILL.md): %s", name, name, meta.Description)
		if listed[want] != 1 {
			problems = append(problems, "AGENTS.md must list once: "+want)
		}

		kinds := map[string]bool{}
		var prompts []struct{ Kind, Prompt, Pass string }
		if err := json.Unmarshal([]byte(read(filepath.Join(dir, "evals.json"))), &prompts); err != nil {
			problems = append(problems, fmt.Sprintf("%s: evals.json: %v", name, err))
		}
		for _, p := range prompts {
			kinds[p.Kind] = p.Prompt != "" && p.Pass != ""
		}
		if !kinds["should_trigger"] || !kinds["should_not_trigger"] || !kinds["past_task"] {
			problems = append(problems, name+": evals.json needs a complete prompt of each kind")
		}

		for _, link := range markdownLink.FindAllStringSubmatch(text, -1) {
			if strings.Contains(link[1], "://") {
				continue
			}
			target := text // a link that is only #heading
			if link[1] != "" {
				target = read(filepath.Join(dir, filepath.FromSlash(link[1])))
			}
			target = fencedBlock.ReplaceAllString(target, "")
			found := link[2] == ""
			for _, heading := range headingLine.FindAllStringSubmatch(target, -1) {
				slug := notInSlug.ReplaceAllString(strings.ToLower(heading[1]), "")
				found = found || strings.ReplaceAll(slug, " ", "-") == link[2]
			}
			if !found {
				problems = append(problems, fmt.Sprintf("%s: %s has no heading #%s", name, link[1], link[2]))
			}
		}
	}
	return problems
}

func TestAgentSkillsMatchTheirPointers(t *testing.T) {
	for _, problem := range checkAgentSkills(repoRoot(t)) {
		t.Error(problem)
	}
}

func TestAgentSkillsCheckCatchesDrift(t *testing.T) {
	const (
		skill = ".agents/skills/demo/SKILL.md"
		evals = ".agents/skills/demo/evals.json"
	)
	for _, tc := range []struct{ name, file, old, new, want string }{
		{"in step", "", "", "", ""},
		{"skill description changed", skill, "testing", "shipping", "must list once"},
		{"listing changed", "AGENTS.md", "itself", "alone", "must list once"},
		{"skill not listed", "AGENTS.md", "- [demo]", "[demo]", "must list once"},
		{"missing skill listed", "AGENTS.md", "- [demo]", "* [gone](./.agents/skills/gone/SKILL.md): Gone.\n- [demo]", "mentions 2 skills, but 1 exist"},
		{"listed twice", "AGENTS.md", "Other text.", "See .agents/skills/demo.", "mentions 2 skills"},
		{"skill renamed", skill, "name: demo", "name: other", "frontmatter needs"},
		{"no opening frontmatter line", skill, "---\nname", "name", "frontmatter needs"},
		{"no description", skill, "Use when testing the check itself.", "", "frontmatter needs"},
		{"linked file missing", skill, "../../../GUIDE.md", "GONE.md", "cannot read"},
		{"linked heading renamed", "GUIDE.md", "## The rules", "## Rules", "has no heading #the-rules"},
		{"broken link within the skill", skill, "../../../GUIDE.md#the-rules", "#gone", "has no heading #gone"},
		{"broken link with a title", skill, "GUIDE.md#the-rules", "GONE.md 'Rules'", "cannot read"},
		{"broken reference link", skill, "(../../../GUIDE.md#the-rules)", "[r]\n\n[r]: ../../../GONE.md", "cannot read"},
		{"heading only in a code block", "GUIDE.md", "## The rules", "```sh\n# The rules\n```", "has no heading #the-rules"},
		{"prompts not valid JSON", evals, "[", "", "demo: evals.json: "},
		{"prompt kind missing", evals, "past_task", "other", "needs a complete prompt"},
		{"prompt without a pass condition", evals, `"pass": "c"`, `"pass": ""`, "needs a complete prompt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{
				"AGENTS.md": "- [demo](.agents/skills/demo/SKILL.md): Use when testing the\n  check itself.\n\nOther text.\n",
				"GUIDE.md":  "# Guide\n\n## The rules\n",
				skill:       "---\nname: demo\ndescription: Use when testing the check itself.\n---\n\n[Rules](../../../GUIDE.md#the-rules)\n",
				evals: `[{"kind": "should_trigger", "prompt": "p", "pass": "a"},
					{"kind": "should_not_trigger", "prompt": "p", "pass": "b"},
					{"kind": "past_task", "prompt": "p", "pass": "c"}]`,
			}
			files[tc.file] = strings.Replace(files[tc.file], tc.old, tc.new, 1)
			root := t.TempDir()
			for rel, content := range files {
				path := filepath.Join(root, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if rel != "" {
					if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			got := strings.Join(checkAgentSkills(root), "\n")
			if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Fatalf("problems = %q, want %q", got, tc.want)
			}
		})
	}
}
