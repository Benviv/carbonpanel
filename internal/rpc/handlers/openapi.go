// SPDX-License-Identifier: MIT AND MPL-2.0
// This file includes DiscoPanel material under the MIT License,
// Copyright (c) 2025 Nicholas W. Heyer. The MIT license text is in LICENSE
// and still applies to that inherited material.
// Maintainer changes are licensed under the Mozilla Public License, v. 2.0.
// If a copy of the MPL was not distributed with this file, You can obtain
// one at https://mozilla.org/MPL/2.0/.


package handlers

import (
	"io/fs"
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/athNdev/carbon-panel/internal/rbac"
	"github.com/athNdev/carbon-panel/pkg/logger"
	web "github.com/athNdev/carbon-panel/web/carbon-panel"
	"gopkg.in/yaml.v3"
)

const openapiComponentRefPrefix = "#/components/"

type componentRef struct {
	section string
	name    string
}

// jsonPointerUnescaper decodes RFC 6901 JSON Pointer escape sequences (~1
// before ~0 so "~01" becomes "~1", not "/").
var jsonPointerUnescaper = strings.NewReplacer("~1", "/", "~0", "~")

func parseComponentRef(raw string) (componentRef, bool) {
	if !strings.HasPrefix(raw, openapiComponentRefPrefix) {
		return componentRef{}, false
	}
	rest := strings.TrimPrefix(raw, openapiComponentRefPrefix)
	section, name, ok := strings.Cut(rest, "/")
	if !ok || section == "" || name == "" {
		return componentRef{}, false
	}
	if slash := strings.IndexByte(name, '/'); slash >= 0 {
		name = name[:slash]
	}
	return componentRef{
		section: jsonPointerUnescaper.Replace(section),
		name:    jsonPointerUnescaper.Replace(name),
	}, true
}

// unmountedPanelServices lists carbonpanel.v1 services present in the proto
// package that are never mounted on the main panel Connect RPC mux (for
// example NodeControlService, which is served exclusively on an opt-in
// dedicated TLS 1.3 / mTLS listener). Mirrors generatedServiceDescriptorExceptions
// in internal/rbac/mapping_test.go so /api/v1/openapi.yaml does not advertise
// unreachable RPCs.
var unmountedPanelServices = map[string]bool{
	"carbonpanel.v1.NodeControlService": true,
}

func isUnmountedProcedure(procedure string) bool {
	service, _, ok := strings.Cut(strings.TrimPrefix(procedure, "/"), "/")
	if !ok {
		return false
	}
	return unmountedPanelServices[service]
}

// sanitizeOpenAPIDoc removes unmounted panel services (paths, tags, and
// schemas reachable only from those paths), strips Connect protocol header
// noise, and marks public operations as no-auth.
func sanitizeOpenAPIDoc(doc map[string]any) {
	var removedPathItems []any
	var keptPathItems []any

	if paths, ok := doc["paths"].(map[string]any); ok {
		for path, pathItem := range paths {
			procedure := "/" + strings.TrimPrefix(path, "/")
			if isUnmountedProcedure(procedure) {
				removedPathItems = append(removedPathItems, pathItem)
				delete(paths, path)
				continue
			}
			keptPathItems = append(keptPathItems, pathItem)

			methods, ok := pathItem.(map[string]any)
			if !ok {
				continue
			}
			for _, methodVal := range methods {
				op, ok := methodVal.(map[string]any)
				if !ok {
					continue
				}
				// Strip Connect-* header parameters
				if params, ok := op["parameters"].([]any); ok {
					filtered := make([]any, 0, len(params))
					for _, p := range params {
						pm, ok := p.(map[string]any)
						if !ok {
							filtered = append(filtered, p)
							continue
						}
						name, _ := pm["name"].(string)
						if name == "Connect-Protocol-Version" || name == "Connect-Timeout-Ms" {
							continue
						}
						filtered = append(filtered, p)
					}
					if len(filtered) == 0 {
						delete(op, "parameters")
					} else {
						op["parameters"] = filtered
					}
				}
				// Mark public operations as no-auth
				if rbac.PublicProcedures[procedure] {
					op["security"] = []any{}
				}
			}
		}
	}

	// Remove tags belonging to unmounted services (supporting both string and object entries)
	if tags, ok := doc["tags"].([]any); ok {
		filtered := make([]any, 0, len(tags))
		for _, tag := range tags {
			switch tm := tag.(type) {
			case string:
				if unmountedPanelServices[tm] {
					continue
				}
			case map[string]any:
				if name, _ := tm["name"].(string); unmountedPanelServices[name] {
					continue
				}
			}
			filtered = append(filtered, tag)
		}
		if len(filtered) == 0 {
			delete(doc, "tags")
		} else {
			doc["tags"] = filtered
		}
	}

	// Remove Connect-* schema definitions and schemas reachable only from
	// removed unmounted-service paths. Traverse #/components/<section>/<name>
	// dynamically so shared schemas reached via responses/parameters/
	// requestBodies/headers/callbacks on kept paths are preserved without
	// keeping unreferenced schemas via components as a root.
	if components, ok := doc["components"].(map[string]any); ok {
		if schemas, ok := components["schemas"].(map[string]any); ok {
			delete(schemas, "connect-protocol-version")
			delete(schemas, "connect-timeout-header")
			if len(removedPathItems) > 0 {
				removedRefs := reachableComponentRefs(removedPathItems, components)
				keptRoots := make([]any, 0, len(keptPathItems)+len(doc))
				keptRoots = append(keptRoots, keptPathItems...)
				for k, v := range doc {
					if k == "paths" || k == "components" {
						continue
					}
					keptRoots = append(keptRoots, v)
				}
				keptRefs := reachableComponentRefs(keptRoots, components)
				for ref := range removedRefs {
					if ref.section == "schemas" && !keptRefs[ref] {
						delete(schemas, ref.name)
					}
				}
			}
		}
	}
}

func reachableComponentRefs(roots []any, components map[string]any) map[componentRef]bool {
	visited := make(map[componentRef]bool)
	var stack []componentRef
	enqueue := func(ref componentRef) {
		if !visited[ref] {
			stack = append(stack, ref)
		}
	}
	collectComponentRefs(roots, enqueue)
	for len(stack) > 0 {
		ref := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if visited[ref] {
			continue
		}
		visited[ref] = true
		sectionMap, ok := components[ref.section].(map[string]any)
		if !ok {
			continue
		}
		entry, ok := sectionMap[ref.name]
		if !ok {
			continue
		}
		collectComponentRefs(entry, enqueue)
	}
	return visited
}

func collectComponentRefs(node any, visit func(componentRef)) {
	switch v := node.(type) {
	case map[string]any:
		for k, child := range v {
			if k == "$ref" {
				if raw, ok := child.(string); ok {
					if ref, ok := parseComponentRef(raw); ok {
						visit(ref)
					}
				}
			}
			// Keep traversing siblings: OpenAPI 3.1 allows sibling keywords alongside $ref.
			collectComponentRefs(child, visit)
		}
	case []any:
		for _, item := range v {
			collectComponentRefs(item, visit)
		}
	}
}

// NewOpenAPIHandler returns an http.HandlerFunc that serves the OpenAPI spec.
// Strips unmounted panel services and Connect protocol noise, and injects
// per-operation security overrides.
// When isAuthEnabled returns false, security schemes are removed entirely.
func NewOpenAPIHandler(log *logger.Logger, isAuthEnabled func() bool) http.HandlerFunc {
	var (
		once         sync.Once
		authEnabled  []byte
		authDisabled []byte
	)

	return func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() {
			var raw []byte
			if buildFS, err := web.BuildFS(); err == nil {
				raw, _ = fs.ReadFile(buildFS, "schemav1.yaml")
			}
			if len(raw) == 0 {
				for _, fallbackPath := range []string{
					"web/carbon-panel/static/schemav1.yaml",
					"static/schemav1.yaml",
					"/workspace/carbon-panel/web/carbon-panel/static/schemav1.yaml",
				} {
					if data, err := os.ReadFile(fallbackPath); err == nil && len(data) > 0 {
						raw = data
						break
					}
				}
			}
			if len(raw) == 0 {
				log.Error("Failed to read OpenAPI spec from build or static directory")
				return
			}

			var doc map[string]any
			if err := yaml.Unmarshal(raw, &doc); err != nil {
				log.Error("Failed to parse OpenAPI spec: %v", err)
				authEnabled = raw
				authDisabled = raw
				return
			}

			sanitizeOpenAPIDoc(doc)

			enabled, err := yaml.Marshal(doc)
			if err != nil {
				log.Error("Failed to marshal auth-enabled OpenAPI spec: %v", err)
				authEnabled = raw
			} else {
				authEnabled = enabled
			}

			// Build auth-disabled variant: strip all security fields
			delete(doc, "security")

			if components, ok := doc["components"].(map[string]any); ok {
				delete(components, "securitySchemes")
			}

			if paths, ok := doc["paths"].(map[string]any); ok {
				for _, pathItem := range paths {
					if methods, ok := pathItem.(map[string]any); ok {
						for _, methodVal := range methods {
							if op, ok := methodVal.(map[string]any); ok {
								delete(op, "security")
							}
						}
					}
				}
			}

			stripped, err := yaml.Marshal(doc)
			if err != nil {
				log.Error("Failed to marshal stripped OpenAPI spec: %v", err)
				authDisabled = raw
			} else {
				authDisabled = stripped
			}
		})

		var spec []byte
		if isAuthEnabled() {
			spec = authEnabled
		} else {
			spec = authDisabled
		}

		if spec == nil {
			// The spec is missing (no embedded build and no static fallback).
			// Report it as not-found rather than a 500 so probes and clients can
			// distinguish "not deployed" from "server error".
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			http.Error(w, "OpenAPI spec is not available in this build", http.StatusNotFound)
			return
		}

		w.Header().Set("Content-Type", "application/yaml")
		w.Header().Set("Cache-Control", "no-cache")
		w.Write(spec)
	}
}
