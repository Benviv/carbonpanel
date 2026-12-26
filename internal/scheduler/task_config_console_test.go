// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package scheduler

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/athNdev/carbon-panel/internal/webhook"
)

// consoleTaskConfigFile holds the console's unshownKeyTypes table. When the
// task editor saves a task, it sends back the stored config keys it has no field
// for. The table names, for each task type, the keys among them that the
// scheduler reads, and the Go type of each, so that a stored value the scheduler
// cannot decode is dropped and not sent back.
const consoleTaskConfigFile = "web/carbon-panel/src/lib/components/server-tasks-config.ts"

// consoleTaskConfigs pairs each task type the editor saves a config for with
// the struct the scheduler decodes that config into.
//
// formWrites are the keys of the struct that the table leaves out on purpose:
// buildTaskConfig and buildWebhookConfig in server-tasks.svelte write them on
// every save, so the form's value replaces the stored one and no stored value
// is sent back. This test does not read the form. Move a key from here to the
// table when the form stops writing it.
var consoleTaskConfigs = []struct {
	taskType   string // the member of the console's TaskType enum
	config     any
	formWrites []string
}{
	{"COMMAND", CommandTaskConfig{}, []string{"command"}},
	{"SCRIPT", ScriptTaskConfig{}, []string{"script_path", "args"}},
	{"BACKUP", BackupTaskConfig{}, []string{
		"backup_name", "paths", "compress", "retention_days", "max_backups", "min_backups",
	}},
	// The form writes secret only when one is typed or stored, so the table has it.
	{"WEBHOOK", webhook.Config{}, []string{
		"url", "payload_template", "max_retries", "retry_delay_ms", "timeout_ms",
	}},
	{"MODPACK_UPDATE", ModpackUpdateTaskConfig{}, []string{
		"git_url", "branch", "target_subfolder", "restart_immediately", "stage_into_batch", "auth_token",
	}},
	// The form has no fields for this type.
	{"CHUNKY_PREGEN", ChunkyPregenTaskConfig{}, nil},
}

// consoleTypeName is the name the console's readableAs gives the Go type of a
// config field. A type that is not listed here has no name in the console yet.
func consoleTypeName(t reflect.Type) (string, bool) {
	switch t.Kind() {
	case reflect.String:
		return "string", true
	case reflect.Bool:
		return "bool", true
	case reflect.Int:
		return "int", true
	case reflect.Slice:
		return "strings", t.Elem().Kind() == reflect.String
	case reflect.Map:
		return "stringMap", t.Key().Kind() == reflect.String && t.Elem().Kind() == reflect.String
	default:
		return "", false
	}
}

var (
	consoleTableStart = regexp.MustCompile(`(?m)^const unshownKeyTypes\b[^=\n]*= \{$`)
	consoleTableEntry = regexp.MustCompile(`\[TaskType\.([A-Z_]+)\]: \{([^{}]*)\}`)
	consoleTableKey   = regexp.MustCompile(`^([a-z0-9_]+): '([A-Za-z]+)'$`)
)

// parseConsoleTaskConfigTable reads unshownKeyTypes as text: entries of the form
// `[TaskType.NAME]: { key: 'type', ... }`, with `//` comments on lines of their
// own. It returns an error for anything else, and for a table or an entry with
// no keys, so that a table it can no longer read does not pass as an empty one.
func parseConsoleTaskConfigTable(source string) (map[string]map[string]string, error) {
	source = strings.ReplaceAll(source, "\r\n", "\n")
	start := consoleTableStart.FindStringIndex(source)
	if start == nil {
		return nil, fmt.Errorf("no `const unshownKeyTypes ... = {` declaration")
	}
	body, _, closed := strings.Cut(source[start[1]:], "\n};\n")
	if !closed {
		return nil, fmt.Errorf("unshownKeyTypes does not end with a `};` line")
	}
	var lines []string
	for line := range strings.SplitSeq(body, "\n") {
		if line = strings.TrimSpace(line); !strings.HasPrefix(line, "//") {
			lines = append(lines, line)
		}
	}
	body = strings.Join(lines, " ")
	if rest := strings.Trim(consoleTableEntry.ReplaceAllString(body, ""), ", "); rest != "" {
		return nil, fmt.Errorf("unshownKeyTypes has text this test cannot read: %q", rest)
	}

	table := map[string]map[string]string{}
	for _, entry := range consoleTableEntry.FindAllStringSubmatch(body, -1) {
		taskType, keys := entry[1], map[string]string{}
		if table[taskType] != nil {
			return nil, fmt.Errorf("unshownKeyTypes lists TaskType.%s twice", taskType)
		}
		for pair := range strings.SplitSeq(strings.TrimSuffix(strings.TrimSpace(entry[2]), ","), ",") {
			key := consoleTableKey.FindStringSubmatch(strings.TrimSpace(pair))
			if key == nil {
				return nil, fmt.Errorf("TaskType.%s: cannot read %q as `key: 'type'`", taskType, strings.TrimSpace(pair))
			}
			if keys[key[1]] != "" {
				return nil, fmt.Errorf("TaskType.%s lists %q twice", taskType, key[1])
			}
			keys[key[1]] = key[2]
		}
		table[taskType] = keys
	}
	if len(table) == 0 {
		return nil, fmt.Errorf("unshownKeyTypes has no entries")
	}
	return table, nil
}

// TestConsoleTaskConfigTableMatchesTheConfigStructs fails when a config struct
// and the console's copy of its keys disagree. A field the copy lacks is the
// case that matters most: the editor would send a stored value for it back
// whatever its type, and a value of the wrong type fails every run of the task.
func TestConsoleTaskConfigTableMatchesTheConfigStructs(t *testing.T) {
	source, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(consoleTaskConfigFile)))
	if err != nil {
		t.Fatalf("read the console's table: %v", err)
	}
	table, err := parseConsoleTaskConfigTable(string(source))
	if err != nil {
		t.Fatalf("%s: %v", consoleTaskConfigFile, err)
	}

	for _, tc := range consoleTaskConfigs {
		structType := reflect.TypeOf(tc.config)
		where := fmt.Sprintf("TaskType.%s and %s", tc.taskType, structType)
		listed := table[tc.taskType]
		delete(table, tc.taskType)

		fields := map[string]bool{}
		for i := range structType.NumField() {
			field := structType.Field(i)
			if field.Anonymous {
				t.Fatalf("%s: this test does not read the embedded field %s", where, field.Name)
			}
			// The decoder reads neither of these.
			if !field.IsExported() || field.Tag.Get("json") == "-" {
				continue
			}
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if name == "" {
				name = field.Name
			}
			// The console looks a stored key up in lower case, as the decoder
			// matches a key with a field without regard to case.
			key := strings.ToLower(name)
			fields[key] = true
			goType, known := consoleTypeName(field.Type)
			if !known {
				t.Errorf("%s: the field %s (key %q) has the Go type %s, which has no type name in the console's readableAs; add one there and to consoleTypeName",
					where, field.Name, key, field.Type)
				continue
			}
			tableType, inTable := listed[key]
			switch {
			case inTable && tableType != goType:
				t.Errorf("%s: type mismatch for the key %q: the table says '%s', and the field %s is a Go %s, which is '%s'",
					where, key, tableType, field.Name, field.Type, goType)
			case !inTable && !slices.Contains(tc.formWrites, key):
				t.Errorf("%s: missing key %q: the field %s is not in the table; add `%s: '%s'` to %s, or to formWrites in this test if the form writes it on every save",
					where, key, field.Name, key, goType, consoleTaskConfigFile)
			}
		}
		for _, key := range slices.Sorted(maps.Keys(listed)) {
			if !fields[key] {
				t.Errorf("%s: extra key %q: the table lists it as '%s', and the struct has no field with that JSON name",
					where, key, listed[key])
			}
		}
		for _, key := range tc.formWrites {
			if _, inTable := listed[key]; inTable || !fields[key] {
				t.Errorf("%s: formWrites in this test lists %q, which must be a key of the struct that the table does not list",
					where, key)
			}
		}
	}
	for _, taskType := range slices.Sorted(maps.Keys(table)) {
		t.Errorf("the table has an entry for TaskType.%s, and consoleTaskConfigs in this test names no struct for it", taskType)
	}
}
