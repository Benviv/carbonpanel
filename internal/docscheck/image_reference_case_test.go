// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package docscheck

import (
	"path"
	"regexp"
	"strings"
	"testing"
)

// refText matches one character of a reference, or a whole brace list such as
// {a,b}, so that the comma in the list does not end the reference.
const refText = `(?:\{[^{}\s]*\}|[^\s"',])`

// Docker refuses a repository name with an uppercase letter, but the GitHub
// owner and product names may have them, so a rename can write a reference that
// fails only when an image is built, pushed or pulled. These patterns find the
// common forms a reference is written in, not all of them; the same text is
// legal elsewhere, for example in a GitHub URL. Values computed at run time are
// out of reach.
var imageRefPatterns = []*regexp.Regexp{
	// image: owner/name:tag. A Python annotation such as "image: Path" has
	// neither a slash nor a colon after it.
	regexp.MustCompile(`^\s*(?:-\s+)?image:\s+["']?([^\s"']*[/:][^\s"']+)`),
	// IMAGE=, FULL_IMAGE_NAME=, REGISTRY=, BUF_IMAGE ?=, GHCR_IMAGE: and
	// DOCKER_HUB_PREFIX:. With spaces around "=" the value must be quoted, or a
	// Python expression such as HERO_IMAGE = ROOT / "hero.png" would match.
	regexp.MustCompile(`\b(?:[A-Z_]*_)?(?:IMAGE|IMAGE_NAME|REGISTRY|DOCKER_HUB_PREFIX)` +
		`(?:=|\s*[?:]=\s*|:\s+|\s*=\s*["'])["']?([^\s"']+)`),
	// --tag owner/name:tag, -t owner/name:tag, tags: and images: on one line.
	// The slash or colon keeps out other uses of these words, such as Git tag
	// filters. The first one is taken (*?), so a list after it is read whole.
	// The first alternative is a list of whole names, {owner/a,owner/b}.
	regexp.MustCompile(`(?:--tag[ =]|\s-t |^\s*(?:images|tags):\s+)["']?(\{[^{}\s]*/[^{}\s]*\}` + refText + `*|` + refText + `*?[/:]` + refText + `+)`),
	// docker push owner/name:tag, docker tag source owner/name:tag. A slash or
	// colon keeps out messages such as "docker push FAILED".
	regexp.MustCompile(`\bdocker (?:push|pull|tag\s+\S+)\s+(?:--platform\s+\S+\s+|-\S+\s+)*["']?([^\s"']*[/:][^\s"']+)`),
	// ghcr.io/owner/name:tag, wherever it is written
	regexp.MustCompile(`\b((?:ghcr|docker|quay)\.io/` + refText + `+)`),
}

var (
	// images: | or tags: | starts a block with one reference on each line. An
	// indentation digit may stand before or after the + or -. YAML asks for a
	// space before a comment, but some parsers accept one without it.
	// findImageRefs has already trimmed spaces and tabs from the end of the line.
	imageBlock = regexp.MustCompile(`^(\s*)(?:images|tags):\s*[|>](?:[1-9]?[+-]?|[+-][1-9])(?:\s*#.*)?$`)

	// A Makefile recipe writes the dollar twice.
	shellDefault = regexp.MustCompile(`\$\$?\{\w+:?-([^{}]*)\}`)
	// The last two forms are Python expressions. A comma with no space or call
	// is a shell brace list, whose names are literal, so it stays.
	expansion = regexp.MustCompile(`\$\{\{.*?\}\}|\$\$?\{[^{}]*\}|\$\([^()]*\)|\$\$?(?:\w+|[*@])|\{[^{},]*\}|\{[^{}]*[\s(][^{}]*\}`)
)

// writesImageRefs selects the tracked workflows, Compose files, Makefile and
// build scripts. Files named test* are left out: they may hold invalid input.
func writesImageRefs(rel string) bool {
	base, ext := path.Base(rel), path.Ext(rel)
	switch ext {
	case ".yml", ".yaml":
		return strings.HasPrefix(rel, ".github/workflows/") || strings.Contains(base, "compose")
	case ".sh", ".py":
		return (strings.HasPrefix(rel, "scripts/") || strings.HasPrefix(rel, "packaging/")) &&
			!strings.HasPrefix(base, "test")
	}
	return rel == "Makefile"
}

// listedTag is the tag or digest of one name in a brace list. A colon with a
// slash after it is a registry port.
var listedTag = regexp.MustCompile(`[:@][^/,{}]*([,}])`)

// imageRepository drops the tag and digest, which may have uppercase letters.
func imageRepository(ref string) string {
	ref = listedTag.ReplaceAllString(ref, "$1")
	ref, _, _ = strings.Cut(ref, "@")
	if colon := strings.LastIndex(ref, ":"); colon > strings.LastIndex(ref, "/") {
		ref = ref[:colon]
	}
	return ref
}

type imageRef struct {
	line       int
	repository string
}

func findImageRefs(source string) []imageRef {
	var refs []imageRef
	block := -1 // indentation of the open images: or tags: block
	for i, line := range strings.Split(source, "\n") {
		line = strings.TrimRight(line, " \t\r")
		trimmed := strings.TrimLeft(line, " \t")
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		// Keep a literal default and replace every other expansion with a
		// lowercase stand-in, so variable names are not read as part of a name.
		// Defaults go first on each pass, because they can be nested.
		for previous := ""; previous != line; {
			previous = line
			for shellDefault.MatchString(line) {
				line = shellDefault.ReplaceAllString(line, "$1")
			}
			line = expansion.ReplaceAllString(line, "x")
		}

		if block >= 0 && len(line)-len(strings.TrimLeft(line, " ")) > block {
			if ref := strings.TrimSpace(line); strings.ContainsAny(ref, "/:") {
				refs = append(refs, imageRef{i + 1, imageRepository(ref)})
			}
			continue
		}
		block = -1
		if open := imageBlock.FindStringSubmatch(line); open != nil {
			block = len(open[1])
			continue
		}
		for _, pattern := range imageRefPatterns {
			for _, match := range pattern.FindAllStringSubmatch(line, -1) {
				refs = append(refs, imageRef{i + 1, imageRepository(match[1])})
			}
		}
	}
	return refs
}

func TestImageReferencesAreLowercase(t *testing.T) {
	root := repoRoot(t)
	found := map[string]int{}
	for _, rel := range trackedFiles(t, root) {
		if !writesImageRefs(rel) {
			continue
		}
		for _, ref := range findImageRefs(readRepoFile(t, root, rel)) {
			found[rel]++
			if ref.repository != strings.ToLower(ref.repository) {
				t.Errorf("%s:%d: image repository %q has an uppercase letter, which Docker refuses",
					rel, ref.line, ref.repository)
			}
		}
	}
	// A scan that stops finding references would otherwise pass.
	for _, rel := range []string{"docker-compose.yml", "Makefile", "scripts/build.sh", ".github/workflows/modules.yml", ".github/workflows/release.yml"} {
		if found[rel] == 0 {
			t.Errorf("found no image reference in %s; update the patterns or this list", rel)
		}
	}
}

func TestFindImageRefs(t *testing.T) {
	// The first group has the lines that review of #7 reported.
	refused := map[string]string{
		"workflow tag":         `              TAGS="--tag athNdev/mineserver-$name:latest"`,
		"workflow version tag": `                TAGS="$TAGS --tag athNdev/mineserver-$name:$VERSION"`,
		"metadata images":      "          images: |\n            athNdev/mineserver",
		"make build":           "\t@docker build -t \"athNdev/mineserver-$*:latest\" -f \"docker/Dockerfile.$*\" .",
		"make push":            "\t\t\tdocker push \"athNdev/mineserver-$$name:latest\"; \\",
		"compose image":        "    image: athNdev/mineserver:dev",
		"script registry":      `REGISTRY="athNdev"`,

		"registry default":  `REGISTRY="${DOCKER_REGISTRY:-athNdev}"`,
		"nested default":    `REGISTRY="${HUB_USER:-${HUB_NAME:-athNdev}}"`,
		"workflow variable": "      DOCKER_HUB_PREFIX: athNdev/carbonpanel-",
		"build action tags": "          tags: athNdev/carbonpanel:latest",
		"second in block":   "          tags: |\n            athndev/a:1\n            athNdev/b:1",
		"make variable":     "BUF_IMAGE ?= bufBuild/buf:1.50.0",
		"Python constant":   `DOCKER_HUB_IMAGE = "athNdev/carbonpanel"`,
		"images on a line":  "          images: athNdev/carbonpanel",
		"registry port":     "    image: localhost:5000/athNdev/carbonpanel",
		"pull a platform":   `docker pull -q --platform "linux/$platform" "athNdev/x@${child}"`,
		"docker tag":        `docker tag "$built" "athNdev/carbonpanel:dev"`,
		"registry host":     `echo ghcr.io/athNdev/carbonpanel@$DIGEST`,
		"local build tag":   "          tags: Carbonpanel-release:candidate",
		"local -t":          `docker build -t Carbonpanel:dev .`,
		"local --tag":       `docker buildx build --tag="Carbonpanel:dev" .`,
		"local in block":    "          tags: |\n            Carbonpanel-release:candidate",
		"brace list":        `docker push athndev/{Mine,mine}server:latest`,
		"registry list":     `for image in ghcr.io/athndev/{mine,Mine}server; do`,
		"brace list, last":  `docker buildx build --tag=athndev/{mine,Mine}server:latest .`,
		"list, tag first":   `docker build --tag=athndev/{one:dev,Two:dev} .`,
		"list with digest":  `for image in ghcr.io/athndev/{one@sha256:abc,Two}; do`,
		"list with ports":   `docker push {localhost:5000/Mine,localhost:5000/mine}`,
		"whole names":       `docker build --tag={athndev/one,athNdev/two} .`,
		"names and suffix":  `docker build --tag={athndev/one,athndev/two}Server .`,
		"images comment":    "          images: | # names\n            athNdev/carbonpanel",
		"tags comment":      "          tags: | # names\n            athNdev/carbonpanel:dev",
		"make default":      "\t\tdocker push \"$${IMAGE:-athNdev/app}:latest\"",
		"space at the end":  "    images: | \n      athNdev/carbonpanel",
		"tab at the end":    "    tags: |\t\n      athNdev/carbonpanel:dev",
		"comment and space": "    images: | # names \n      athNdev/carbonpanel",
		"comment, no space": "    images: |# names\n      athNdev/carbonpanel",
		"strip header":      "    images: |- \n      athNdev/carbonpanel",
		"keep header":       "    images: |+ \n      athNdev/carbonpanel",
		"folded header":     "    images: > \n      athNdev/carbonpanel",
		"indent header":     "    images: |4\n        athNdev/carbonpanel",
		"indent and strip":  "    images: |2- \n      athNdev/carbonpanel",
		"strip and indent":  "    images: |-2 # names\n      athNdev/carbonpanel",
	}
	for name, source := range refused {
		t.Run(name, func(t *testing.T) {
			for _, ref := range findImageRefs(source) {
				if ref.repository != strings.ToLower(ref.repository) {
					return
				}
			}
			t.Errorf("no uppercase repository found in %q", source)
		})
	}

	allowed := map[string]string{
		"uppercase tag":     "    image: athndev/carbonpanel:v1.0.0-RC1",
		"tag with a port":   "    image: localhost:5000/carbonpanel:RC1",
		"tag variable":      `IMAGE_TAG="${1:-RC1}"`,
		"lowercased owner":  `IMAGE="ghcr.io/${GITHUB_REPOSITORY,,}:nightly"`,
		"tag and digest":    "    image: athndev/carbonpanel:RC1@sha256:abc",
		"tags in a list":    `docker build --tag=athndev/{one:RC1,two:latest} .`,
		"tags on names":     `docker build --tag={athndev/one:RC1,athndev/two:RC2} .`,
		"registry tag list": `for image in ghcr.io/athndev/{one:RC1,two:latest}; do`,
		"expression":        "      GHCR_IMAGE: ghcr.io/${{env.OWNER}}/carbonpanel",
		"Python expansion":  `f"ghcr.io/{REPOSITORY.lower()}"`,
		"variable default":  `IMAGE="${IMAGE:-${REGISTRY}/${IMAGE_NAME}}"`,
		"after the block":   "          images: |\n            athndev/a\n          labels: |\n            org.example.url=https://github.com/athNdev/a",
		"Git tag filter":    "    tags: Release-*",
		"GitHub repository": `REPOSITORY = "athNdev/carbonpanel"`,
		"Python expression": `HERO_IMAGE = ROOT / "hero.png"`,
		"Python annotation": "    image: Path",
		"Python name":       `f"ghcr.io/{REPOSITORY}"`,
		"Python call":       `f"ghcr.io/{REPOSITORY.replace('_', '-')}"`,
		"Git tags on lines": "    tags: |\n      Release-*",
		"metadata tag rule": "          tags: |\n            type=raw,value=RC1\n            type=schedule,pattern={{date 'HH:mm'}}",
		"message":           `echo "docker push FAILED for $x"`,
		"comment":           "# docker push athNdev/mineserver:dev",
	}
	for name, source := range allowed {
		t.Run(name, func(t *testing.T) {
			for _, ref := range findImageRefs(source) {
				if ref.repository != strings.ToLower(ref.repository) {
					t.Errorf("refused %q in %q", ref.repository, source)
				}
			}
		})
	}
}
