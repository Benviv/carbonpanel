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

const openapiSchemaRefPrefix = "#/components/schemas/"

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

	// Remove tags belonging to unmounted services
	if tags, ok := doc["tags"].([]any); ok {
		filtered := make([]any, 0, len(tags))
		for _, tag := range tags {
			if tm, ok := tag.(map[string]any); ok {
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
	// removed unmounted-service paths.
	if components, ok := doc["components"].(map[string]any); ok {
		if schemas, ok := components["schemas"].(map[string]any); ok {
			delete(schemas, "connect-protocol-version")
			delete(schemas, "connect-timeout-header")
			if len(removedPathItems) > 0 {
				removedRefs := reachableSchemaRefs(removedPathItems, schemas)
				keptRoots := make([]any, 0, len(keptPathItems)+len(doc))
				keptRoots = append(keptRoots, keptPathItems...)
				for k, v := range doc {
					if k == "paths" || k == "components" {
						continue
					}
					keptRoots = append(keptRoots, v)
				}
				keptRefs := reachableSchemaRefs(keptRoots, schemas)
				for name := range removedRefs {
					if !keptRefs[name] {
						delete(schemas, name)
					}
				}
			}
		}
	}
}

func reachableSchemaRefs(roots []any, schemas map[string]any) map[string]bool {
	visited := make(map[string]bool)
	var stack []string
	collectSchemaRefs(roots, func(name string) {
		if !visited[name] {
			stack = append(stack, name)
		}
	})
	for len(stack) > 0 {
		name := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if visited[name] {
			continue
		}
		visited[name] = true
		schema, ok := schemas[name]
		if !ok {
			continue
		}
		collectSchemaRefs(schema, func(ref string) {
			if !visited[ref] {
				stack = append(stack, ref)
			}
		})
	}
	return visited
}

func collectSchemaRefs(node any, visit func(string)) {
	switch v := node.(type) {
	case map[string]any:
		for k, child := range v {
			if k == "$ref" {
				if ref, ok := child.(string); ok && strings.HasPrefix(ref, openapiSchemaRefPrefix) {
					visit(strings.TrimPrefix(ref, openapiSchemaRefPrefix))
				}
				continue
			}
			collectSchemaRefs(child, visit)
		}
	case []any:
		for _, item := range v {
			collectSchemaRefs(item, visit)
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
