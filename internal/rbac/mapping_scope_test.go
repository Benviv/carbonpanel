// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package rbac

import "testing"

// TestListModulesIsScopedToServer pins the object-scoping of ListModules.
//
// ListModules takes an OPTIONAL server_id filter. Without an ObjectIDField the
// interceptor enforced modules:read against "*", which is wrong in both
// directions:
//
//   - a role scoped to a single server could not list even its own modules
//     (a server-scoped grant does not satisfy "*"), and
//   - the scoping intent was invisible, so any future role granted
//     modules:read on "*" would silently read every server's modules.
//
// With ObjectIDField "server_id", extractObjectID returns the supplied server
// id, or "*" when the filter is omitted - so a scoped role is checked against
// the server it asked for, and an omitted filter falls back to the global
// check rather than bypassing it.
func TestListModulesIsScopedToServer(t *testing.T) {
	perm, ok := ProcedurePermissions["/carbonpanel.v1.ModuleService/ListModules"]
	if !ok {
		t.Fatal("ListModules has no permission mapping")
	}
	if perm.ObjectIDField != "server_id" {
		t.Fatalf("ListModules ObjectIDField = %q, want %q", perm.ObjectIDField, "server_id")
	}
	if perm.Resource != ResourceModules || perm.Action != ActionRead {
		t.Fatalf("ListModules mapping = %s/%s, want modules/read", perm.Resource, perm.Action)
	}
}

// TestModBrowseProceduresAreScopedToServer pins the OSS-337 fix: the three
// generated ModBrowseService procedures authorize mods/read or mods/create on
// the server_id they carry, exactly like the retired REST adapter authorized
// the server in its path. A regression to the global "*" object would let a
// per-server subuser grant read or install on every server, so this test names
// each procedure and its expected action.
func TestModBrowseProceduresAreScopedToServer(t *testing.T) {
	want := map[string]string{
		"/carbonpanel.v1.ModBrowseService/SearchMods":     ActionRead,
		"/carbonpanel.v1.ModBrowseService/GetModVersions": ActionRead,
		"/carbonpanel.v1.ModBrowseService/InstallMods":    ActionCreate,
	}
	for proc, action := range want {
		perm, ok := ProcedurePermissions[proc]
		if !ok {
			t.Errorf("%s has no permission mapping", proc)
			continue
		}
		if perm.Resource != ResourceMods || perm.Action != action {
			t.Errorf("%s mapping = %s/%s, want %s/%s", proc, perm.Resource, perm.Action, ResourceMods, action)
		}
		if perm.ObjectIDField != "server_id" {
			t.Errorf("%s ObjectIDField = %q, want server_id", proc, perm.ObjectIDField)
		}
	}
}

// TestObjectScopedProceduresUseServerID guards the procedures that take a
// server_id directly. These are the ones where a missing ObjectIDField would
// mean a cross-server read or write.
func TestObjectScopedProceduresUseServerID(t *testing.T) {
	want := []string{
		"/carbonpanel.v1.ModuleService/CreateModule",
		"/carbonpanel.v1.TaskService/ListTasks",
		"/carbonpanel.v1.TaskService/CreateTask",
		"/carbonpanel.v1.TaskService/ListServerExecutions",
		"/carbonpanel.v1.BackupService/ListBackups",
		"/carbonpanel.v1.FileService/ListFiles",
		"/carbonpanel.v1.FileService/GetFile",
		"/carbonpanel.v1.SubuserService/ListSubusers",
		"/carbonpanel.v1.SubuserService/SetSubuser",
		"/carbonpanel.v1.SubuserService/RemoveSubuser",
		"/carbonpanel.v1.ActivityService/ListActivityLogs",
	}
	for _, proc := range want {
		perm, ok := ProcedurePermissions[proc]
		if !ok {
			t.Errorf("%s has no permission mapping", proc)
			continue
		}
		if perm.ObjectIDField != "server_id" {
			t.Errorf("%s ObjectIDField = %q, want server_id", proc, perm.ObjectIDField)
		}
	}
}

// TestRecordIDProceduresCannotUseServerIDField documents WHY the backup and
// task-by-id procedures cannot simply be given ObjectIDField "server_id":
// their requests carry the RECORD's id, not a server id, so the interceptor
// would compare a server-scoped grant against an unrelated identifier.
//
// This is a real (fail-closed) limitation, not a hole: a role scoped to
// srv-A holding tasks:update is checked against a task UUID, which does not
// match, so the request is denied. Those procedures are authorized at the
// service layer instead - see BackupService.authorizeServerBackup.
func TestRecordIDProceduresCannotUseServerIDField(t *testing.T) {
	recordIDProcedures := []string{
		"/carbonpanel.v1.TaskService/UpdateTask",
		"/carbonpanel.v1.TaskService/DeleteTask",
		"/carbonpanel.v1.ModuleService/GetModule",
		"/carbonpanel.v1.ModuleService/DeleteModule",
	}
	for _, proc := range recordIDProcedures {
		perm, ok := ProcedurePermissions[proc]
		if !ok {
			t.Errorf("%s has no permission mapping", proc)
			continue
		}
		if perm.ObjectIDField == "server_id" {
			t.Errorf("%s must not claim server_id; its request carries a record id", proc)
		}
	}

	// The three backup procedures are authorized in the service layer because
	// of exactly this reason.
	for _, proc := range []string{
		"/carbonpanel.v1.BackupService/DeleteBackup",
		"/carbonpanel.v1.BackupService/RestoreBackup",
		"/carbonpanel.v1.BackupService/SetBackupLocked",
	} {
		perm, ok := ProcedurePermissions[proc]
		if !ok {
			t.Errorf("%s has no permission mapping", proc)
			continue
		}
		if perm.ObjectIDField != "" {
			t.Errorf("%s ObjectIDField = %q; expected empty (service-layer enforcement)", proc, perm.ObjectIDField)
		}
	}
}

func TestStopServerRemainsObjectScoped(t *testing.T) {
	// Stop-from-deepsleep adds no new RPC: StopServer keeps its fail-closed
	// servers/stop mapping scoped to the server id, so a scoped role can stop
	// its own deepsleep server without gaining cross-server stop.
	perm, ok := ProcedurePermissions["/carbonpanel.v1.ServerService/StopServer"]
	if !ok {
		t.Fatal("StopServer has no permission mapping")
	}
	if perm.Resource != ResourceServers || perm.Action != ActionStop {
		t.Fatalf("StopServer mapping = %s/%s, want servers/stop", perm.Resource, perm.Action)
	}
	if perm.ObjectIDField != "id" {
		t.Fatalf("StopServer ObjectIDField = %q, want %q", perm.ObjectIDField, "id")
	}
}

// TestPowerModeProceduresRemainObjectScoped proves the manual freeze and deep
// sleep RPCs stay inside the servers/stop permission and are scoped to the
// server id: a scoped role may park its own server without gaining the power
// to park any other server.
func TestPowerModeProceduresRemainObjectScoped(t *testing.T) {
	for _, proc := range []string{
		"/carbonpanel.v1.ServerService/PauseServer",
		"/carbonpanel.v1.ServerService/DeepSleepServer",
	} {
		perm, ok := ProcedurePermissions[proc]
		if !ok {
			t.Fatalf("%s has no permission mapping", proc)
		}
		if perm.Resource != ResourceServers || perm.Action != ActionStop {
			t.Fatalf("%s mapping = %s/%s, want servers/stop", proc, perm.Resource, perm.Action)
		}
		if perm.ObjectIDField != "id" {
			t.Fatalf("%s ObjectIDField = %q, want %q", proc, perm.ObjectIDField, "id")
		}
	}
}
