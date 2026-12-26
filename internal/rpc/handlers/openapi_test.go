// SPDX-License-Identifier: MPL-2.0
package handlers

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/athNdev/carbon-panel/pkg/logger"
	"gopkg.in/yaml.v3"
)

const testOpenAPIFixture = `openapi: 3.1.0
info:
  title: Carbon Panel API
  version: 2.0.0
security:
  - BearerAuth: []
tags:
  - name: carbonpanel.v1.AuthService
    description: Sessions and authentication
  - name: carbonpanel.v1.ServerService
    description: Server lifecycle
  - name: carbonpanel.v1.ModBrowseService
    description: Mod search and install
  - name: carbonpanel.v1.NodeService
    description: Docker nodes
  - name: carbonpanel.v1.NodeControlService
    description: Unmounted managed-node control-plane contract
paths:
  /carbonpanel.v1.AuthService/Login:
    post:
      tags:
        - carbonpanel.v1.AuthService
      parameters:
        - name: Connect-Protocol-Version
          in: header
          schema:
            $ref: "#/components/schemas/connect-protocol-version"
        - name: Connect-Timeout-Ms
          in: header
          schema:
            $ref: "#/components/schemas/connect-timeout-header"
        - name: X-Custom-Header
          in: header
          schema:
            type: string
      responses:
        "200":
          description: Success
          content:
            application/json:
              schema:
                $ref: "#/components/schemas/connect.error"
  /carbonpanel.v1.ServerService/ListServers:
    post:
      tags:
        - carbonpanel.v1.ServerService
      responses:
        "200":
          description: Success
          content:
            application/json:
              schema:
                $ref: "#/components/schemas/google.protobuf.Timestamp"
        default:
          $ref: "#/components/responses/SharedError"
  /carbonpanel.v1.ModBrowseService/SearchMods:
    post:
      tags:
        - carbonpanel.v1.ModBrowseService
      responses:
        "200":
          description: Success
          content:
            application/json:
              schema:
                $ref: "#/components/schemas/connect.error"
                allOf:
                  - $ref: "#/components/schemas/carbonpanel.v1.SiblingShared"
                properties:
                  escaped:
                    $ref: "#/components/schemas/carbonpanel.v1.With~1Slash~0Tilde"
  /carbonpanel.v1.NodeService/ListNodes:
    post:
      tags:
        - carbonpanel.v1.NodeService
      responses:
        "200":
          description: Success
  /carbonpanel.v1.NodeControlService/CreateEnrollment:
    post:
      tags:
        - carbonpanel.v1.NodeControlService
      requestBody:
        $ref: "#/components/requestBodies/EnrollmentBody"
      responses:
        "200":
          description: Success
          content:
            application/json:
              schema:
                $ref: "#/components/schemas/carbonpanel.v1.CreateEnrollmentResponse"
        default:
          description: Error
          content:
            application/json:
              schema:
                $ref: "#/components/schemas/connect.error"
        "400":
          description: Shared error body referenced directly
          content:
            application/json:
              schema:
                $ref: "#/components/schemas/carbonpanel.v1.SharedErrorBody"
        "409":
          description: Sibling shared and escaped refs also referenced here
          content:
            application/json:
              schema:
                $ref: "#/components/schemas/carbonpanel.v1.SiblingShared"
        "422":
          description: Escaped ref also referenced here
          content:
            application/json:
              schema:
                $ref: "#/components/schemas/carbonpanel.v1.With~1Slash~0Tilde"
components:
  securitySchemes:
    BearerAuth:
      type: http
      scheme: bearer
  responses:
    SharedError:
      description: Shared error response
      content:
        application/json:
          schema:
            $ref: "#/components/schemas/carbonpanel.v1.SharedErrorBody"
  requestBodies:
    EnrollmentBody:
      content:
        application/json:
          schema:
            $ref: "#/components/schemas/carbonpanel.v1.CreateEnrollmentRequest"
  schemas:
    connect-protocol-version:
      type: string
    connect-timeout-header:
      type: string
    connect.error:
      type: object
    google.protobuf.Timestamp:
      type: string
    google.protobuf.Duration:
      type: string
    carbonpanel.v1.SharedErrorBody:
      type: object
    carbonpanel.v1.SiblingShared:
      type: object
    carbonpanel.v1.With/Slash~Tilde:
      type: object
    carbonpanel.v1.NodeCapability:
      type: string
    carbonpanel.v1.CycleA:
      type: object
      properties:
        b:
          $ref: "#/components/schemas/carbonpanel.v1.CycleB"
    carbonpanel.v1.CycleB:
      type: object
      properties:
        a:
          $ref: "#/components/schemas/carbonpanel.v1.CycleA"
    carbonpanel.v1.CreateEnrollmentRequest:
      type: object
      properties:
        ttl:
          $ref: "#/components/schemas/google.protobuf.Duration"
        cap:
          $ref: "#/components/schemas/carbonpanel.v1.NodeCapability"
        cycle:
          $ref: "#/components/schemas/carbonpanel.v1.CycleA"
    carbonpanel.v1.CreateEnrollmentResponse:
      type: object
      properties:
        expiresAt:
          $ref: "#/components/schemas/google.protobuf.Timestamp"
`

func serveOpenAPIFromYAML(t *testing.T, fixture string, authEnabled bool) []byte {
	t.Helper()
	dir := t.TempDir()
	staticDir := filepath.Join(dir, "static")
	if err := os.MkdirAll(staticDir, 0o755); err != nil {
		t.Fatalf("mkdir static dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(staticDir, "schemav1.yaml"), []byte(fixture), 0o600); err != nil {
		t.Fatalf("write fixture schemav1.yaml: %v", err)
	}
	t.Chdir(dir)

	handler := NewOpenAPIHandler(logger.New(), func() bool { return authEnabled })
	req := httptest.NewRequest(http.MethodGet, "/api/v1/openapi.yaml", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	res := rec.Result()
	t.Cleanup(func() {
		if err := res.Body.Close(); err != nil {
			t.Errorf("close response body: %v", err)
		}
	})
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %q", res.StatusCode, body)
	}
	return body
}

func serveOpenAPIFromFixture(t *testing.T, authEnabled bool) []byte {
	t.Helper()
	return serveOpenAPIFromYAML(t, testOpenAPIFixture, authEnabled)
}

func assertNoUnmountedNodeControl(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := yaml.Unmarshal(body, &doc); err != nil {
		t.Fatalf("parse served OpenAPI YAML: %v", err)
	}
	paths, ok := doc["paths"].(map[string]any)
	if !ok {
		t.Fatalf("paths missing or not a map: %T", doc["paths"])
	}
	for path := range paths {
		if strings.HasPrefix("/"+strings.TrimPrefix(path, "/"), "/carbonpanel.v1.NodeControlService/") {
			t.Errorf("served OpenAPI must not advertise unmounted path %q", path)
		}
	}
	if tags, ok := doc["tags"].([]any); ok {
		for _, tag := range tags {
			switch tm := tag.(type) {
			case string:
				if tm == "carbonpanel.v1.NodeControlService" {
					t.Errorf("served OpenAPI must not advertise unmounted string tag %q", tm)
				}
			case map[string]any:
				if name, _ := tm["name"].(string); name == "carbonpanel.v1.NodeControlService" {
					t.Errorf("served OpenAPI must not advertise unmounted tag %q", name)
				}
			}
		}
	}
	return doc
}

func TestOpenAPIHandlerFiltersUnmountedNodeControlService(t *testing.T) {
	body := serveOpenAPIFromFixture(t, true)
	doc := assertNoUnmountedNodeControl(t, body)

	info, ok := doc["info"].(map[string]any)
	if !ok || info["version"] != "2.0.0" {
		t.Fatalf("info.version = %v, want 2.0.0", info["version"])
	}

	paths := doc["paths"].(map[string]any)
	for _, mounted := range []string{
		"/carbonpanel.v1.AuthService/Login",
		"/carbonpanel.v1.ServerService/ListServers",
		"/carbonpanel.v1.ModBrowseService/SearchMods",
		"/carbonpanel.v1.NodeService/ListNodes",
	} {
		if _, ok := paths[mounted]; !ok {
			t.Errorf("expected mounted path %q to remain in served OpenAPI", mounted)
		}
	}

	// Verify public-procedure security override and Connect-* header stripping.
	loginPost := paths["/carbonpanel.v1.AuthService/Login"].(map[string]any)["post"].(map[string]any)
	if sec, ok := loginPost["security"].([]any); !ok || len(sec) != 0 {
		t.Errorf("public procedure Login security = %#v, want empty slice", loginPost["security"])
	}
	params, ok := loginPost["parameters"].([]any)
	if !ok || len(params) != 1 {
		t.Fatalf("Login parameters = %#v, want only X-Custom-Header", loginPost["parameters"])
	}
	if got := params[0].(map[string]any)["name"]; got != "X-Custom-Header" {
		t.Errorf("remaining Login parameter = %v, want X-Custom-Header", got)
	}

	// Verify orphaned NodeControlService and Connect-* schemas are removed
	// while shared schemas referenced by mounted paths remain.
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	for _, removed := range []string{
		"connect-protocol-version",
		"connect-timeout-header",
		"google.protobuf.Duration",
		"carbonpanel.v1.NodeCapability",
		"carbonpanel.v1.CycleA",
		"carbonpanel.v1.CycleB",
		"carbonpanel.v1.CreateEnrollmentRequest",
		"carbonpanel.v1.CreateEnrollmentResponse",
	} {
		if _, exists := schemas[removed]; exists {
			t.Errorf("expected schema %q to be pruned from served OpenAPI", removed)
		}
	}
	for _, kept := range []string{
		"connect.error",
		"google.protobuf.Timestamp",
		"carbonpanel.v1.SharedErrorBody",
		"carbonpanel.v1.SiblingShared",
		"carbonpanel.v1.With/Slash~Tilde",
	} {
		if _, exists := schemas[kept]; !exists {
			t.Errorf("expected shared schema %q to remain in served OpenAPI", kept)
		}
	}

	// Verify NodeService tag remains while NodeControlService tag was stripped.
	hasNodeServiceTag := false
	for _, tag := range doc["tags"].([]any) {
		if tag.(map[string]any)["name"] == "carbonpanel.v1.NodeService" {
			hasNodeServiceTag = true
		}
	}
	if !hasNodeServiceTag {
		t.Error("expected carbonpanel.v1.NodeService tag to remain in served OpenAPI")
	}
}

func TestOpenAPIHandlerAuthDisabledAlsoFiltersNodeControlService(t *testing.T) {
	body := serveOpenAPIFromFixture(t, false)
	doc := assertNoUnmountedNodeControl(t, body)

	if _, exists := doc["security"]; exists {
		t.Errorf("auth-disabled OpenAPI must strip top-level security, got %#v", doc["security"])
	}
	if components, ok := doc["components"].(map[string]any); ok {
		if _, exists := components["securitySchemes"]; exists {
			t.Errorf("auth-disabled OpenAPI must strip securitySchemes, got %#v", components["securitySchemes"])
		}
	}
	loginPost := doc["paths"].(map[string]any)["/carbonpanel.v1.AuthService/Login"].(map[string]any)["post"].(map[string]any)
	if _, exists := loginPost["security"]; exists {
		t.Errorf("auth-disabled OpenAPI must strip per-operation security on Login, got %#v", loginPost["security"])
	}
}

func TestOpenAPIHandlerStringTagsAndEmptyTagsDeletion(t *testing.T) {
	t.Run("drops unmounted string tag and keeps mounted string tags", func(t *testing.T) {
		const fixture = `openapi: 3.1.0
info:
  title: Carbon Panel API
  version: 2.0.0
tags:
  - carbonpanel.v1.NodeService
  - carbonpanel.v1.NodeControlService
paths:
  /carbonpanel.v1.NodeService/ListNodes:
    post:
      responses:
        "200":
          description: Success
  /carbonpanel.v1.NodeControlService/AckOperation:
    post:
      responses:
        "200":
          description: Success
`
		doc := assertNoUnmountedNodeControl(t, serveOpenAPIFromYAML(t, fixture, true))
		tags, ok := doc["tags"].([]any)
		if !ok || len(tags) != 1 || tags[0] != "carbonpanel.v1.NodeService" {
			t.Fatalf("tags = %#v, want [carbonpanel.v1.NodeService]", doc["tags"])
		}
	})

	t.Run("deletes tags key when all tags belong to unmounted services", func(t *testing.T) {
		const fixture = `openapi: 3.1.0
info:
  title: Carbon Panel API
  version: 2.0.0
tags:
  - carbonpanel.v1.NodeControlService
  - name: carbonpanel.v1.NodeControlService
    description: Unmounted
paths:
  /carbonpanel.v1.ServerService/ListServers:
    post:
      responses:
        "200":
          description: Success
  /carbonpanel.v1.NodeControlService/AckOperation:
    post:
      responses:
        "200":
          description: Success
`
		doc := assertNoUnmountedNodeControl(t, serveOpenAPIFromYAML(t, fixture, true))
		if _, exists := doc["tags"]; exists {
			t.Fatalf("expected tags key to be deleted when empty, got %#v", doc["tags"])
		}
	})
}
