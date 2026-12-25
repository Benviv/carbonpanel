// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package docker

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/athNdev/carbon-panel/pkg/files"
	v1 "github.com/athNdev/carbon-panel/pkg/proto/carbonpanel/v1"
	"github.com/athNdev/carbon-panel/pkg/runtimeprofile"
)

// ErrElevatedDockerPermissionRequired is returned by ValidateDockerOverrides
// when the caller requested a host-breakout-capable Docker override
// (Privileged mode, CapAdd, or a confinement-weakening SecurityOpt) without
// the elevated permission.
var ErrElevatedDockerPermissionRequired = errors.New("docker overrides request privileged mode, added capabilities, or a confinement-weakening security option; this requires the servers/manage_docker_privileged permission")

// ErrDockerMandatoryProtection is returned when an override tries to disable a
// protection Carbon Panel always applies, such as no-new-privileges. The
// override is refused instead of being silently replaced at create time.
var ErrDockerMandatoryProtection = errors.New("docker override would disable a mandatory container protection")

// dangerousSecurityOptKeys maps the "key" portion of a --security-opt value
// (split on "=" or the legacy ":") to the value(s) that weaken or disable
// container confinement. Any other key (e.g. "no-new-privileges", or a
// named/custom seccomp profile) is left alone as benign.
var dangerousSecurityOptValues = map[string]string{
	"apparmor": "unconfined",
	"seccomp":  "unconfined",
	"label":    "disable",
}

// isDangerousSecurityOpt reports whether a single --security-opt entry
// weakens or disables container confinement (AppArmor, seccomp, or SELinux
// labeling). Docker accepts both "key=value" and the legacy "key:value"
// separator, so both are handled here.
func isDangerousSecurityOpt(opt string) bool {
	key, value, found := splitSecurityOpt(opt)
	if !found {
		return false
	}
	dangerousValue, ok := dangerousSecurityOptValues[key]
	return ok && value == dangerousValue
}

// splitSecurityOpt normalizes a --security-opt entry into its lower-case key
// and value. Docker accepts both "key=value" and the legacy "key:value".
func splitSecurityOpt(opt string) (key, value string, found bool) {
	normalized := strings.ToLower(strings.TrimSpace(opt))
	key, value, found = strings.Cut(normalized, "=")
	if !found {
		key, value, found = strings.Cut(normalized, ":")
	}
	if !found {
		return "", "", false
	}
	return strings.TrimSpace(key), strings.TrimSpace(value), true
}

// ValidateDockerSecurityOpts refuses overrides that would turn off a
// protection the panel always applies. Carbon Panel keeps no-new-privileges on
// every managed container, so an operator cannot downgrade it.
func ValidateDockerSecurityOpts(opts []string) error {
	for _, opt := range opts {
		key, value, ok := splitSecurityOpt(opt)
		if ok && key == "no-new-privileges" && value == "false" {
			return fmt.Errorf("%w: security option %q; remove it, Carbon Panel always starts managed servers with no-new-privileges", ErrDockerMandatoryProtection, strings.TrimSpace(opt))
		}
	}
	return nil
}

// ValidateDockerServerProtections refuses overrides that would conflict with
// the protections applied after them, instead of letting the later default
// silently win.
func ValidateDockerServerProtections(overrides *v1.DockerOverrides) error {
	if overrides == nil {
		return nil
	}
	for key, value := range overrides.GetEnvironment() {
		if !strings.EqualFold(strings.TrimSpace(key), skipNsswitchConfEnv) {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "true":
			// Canonicalized to SKIP_NSSWITCH_CONF=TRUE after overrides.
		case "false":
			return fmt.Errorf("%w: %s=false would let the image rewrite /etc/nsswitch.conf on the read-only root; remove it, Carbon Panel always sets %s=TRUE", ErrDockerMandatoryProtection, skipNsswitchConfEnv, skipNsswitchConfEnv)
		default:
			return fmt.Errorf("%w: %s must be TRUE for a read-only root; Carbon Panel always sets %s=TRUE", ErrDockerMandatoryProtection, skipNsswitchConfEnv, skipNsswitchConfEnv)
		}
	}
	if overrides.GetReadOnly() && wantsWritableRootfs(overrides) {
		return fmt.Errorf("%w: read_only=true conflicts with %s=1; choose a read-only root or a writable one, not both", ErrDockerMandatoryProtection, writableRootfsEnv)
	}
	return nil
}

// mergeSecurityOpts keeps the default no-new-privileges and appends supported
// operator options such as a custom seccomp profile. The caller must validate
// first so a conflicting no-new-privileges value is reported rather than
// dropped.
func mergeSecurityOpts(defaults, overrides []string) []string {
	merged := append([]string(nil), defaults...)
	seen := make(map[string]bool, len(defaults)+len(overrides))
	for _, opt := range defaults {
		if key, _, ok := splitSecurityOpt(opt); ok {
			seen[key] = true
		}
	}
	for _, opt := range overrides {
		key, _, ok := splitSecurityOpt(opt)
		if ok && key == "no-new-privileges" {
			continue
		}
		if ok && seen[key] {
			continue
		}
		merged = append(merged, opt)
		if ok {
			seen[key] = true
		}
	}
	return merged
}

// writableRootfsEnv removes the default read-only root. It is not passed
// into the container. Images that write outside /data (unpacking into /opt
// or /usr, for example) need this, and it requires the elevated Docker
// permission because it weakens the default confinement.
const writableRootfsEnv = "CARBON_WRITABLE_ROOTFS"

// skipNsswitchConfEnv tells the itzg Minecraft image not to rewrite
// /etc/nsswitch.conf, which is part of Carbon Panel's read-only rootfs.
// The value is the public runtime-profile constant.
const skipNsswitchConfEnv = runtimeprofile.SkipNsswitchConf

func wantsWritableRootfs(overrides *v1.DockerOverrides) bool {
	if overrides == nil {
		return false
	}
	v := strings.TrimSpace(overrides.GetEnvironment()[writableRootfsEnv])
	return v == "1" || strings.EqualFold(v, "true")
}

// IsPrivilegedDockerOverride reports whether the given overrides request any
// genuinely dangerous, host-breakout-capable setting:
//   - full --privileged mode
//   - any added Linux capability (CapAdd)
//   - a confinement-weakening SecurityOpt (apparmor:unconfined,
//     seccomp:unconfined, label:disable, and their "=" spellings)
//   - CARBON_WRITABLE_ROOTFS, which turns off the read-only root
//
// Benign fields (PidsLimit, CpusetCpus, ReadOnly, CapDrop,
// "no-new-privileges:true", etc.) never make this return true.
func IsPrivilegedDockerOverride(overrides *v1.DockerOverrides) bool {
	if overrides == nil {
		return false
	}
	if overrides.GetPrivileged() {
		return true
	}
	if len(overrides.GetCapAdd()) > 0 {
		return true
	}
	if wantsWritableRootfs(overrides) {
		return true
	}
	for _, opt := range overrides.GetSecurityOpt() {
		if isDangerousSecurityOpt(opt) {
			return true
		}
	}
	return false
}

// PrivilegedOverrideFields extracts a structured map of requested privileged fields
// for immutable audit trail recording (SEC-3).
func PrivilegedOverrideFields(overrides *v1.DockerOverrides) map[string]any {
	fields := make(map[string]any)
	if overrides == nil {
		return fields
	}
	if overrides.GetPrivileged() {
		fields["privileged"] = true
	}
	if len(overrides.GetCapAdd()) > 0 {
		fields["cap_add"] = overrides.GetCapAdd()
	}
	var dangerousSecOpts []string
	for _, opt := range overrides.GetSecurityOpt() {
		if isDangerousSecurityOpt(opt) {
			dangerousSecOpts = append(dangerousSecOpts, opt)
		}
	}
	if len(dangerousSecOpts) > 0 {
		fields["security_opt"] = dangerousSecOpts
	}
	if wantsWritableRootfs(overrides) {
		fields["writable_rootfs"] = true
	}
	return fields
}

// ValidateDockerOverrides enforces that only callers holding the elevated
// Docker permission may request privileged-mode settings (see
// IsPrivilegedDockerOverride). It must be called with the caller's
// permission status BEFORE the overrides are persisted to a server record;
// once persisted, later container (re)creation trusts the stored value and
// does not re-check permission, since the caller at container-creation time
// (e.g. an operator starting an already-configured server) is not
// necessarily the same caller - or as privileged - as whoever originally
// set the overrides.
func ValidateDockerOverrides(overrides *v1.DockerOverrides, allowPrivileged bool) error {
	if allowPrivileged {
		return nil
	}
	if !IsPrivilegedDockerOverride(overrides) {
		return nil
	}
	return fmt.Errorf("%w", ErrElevatedDockerPermissionRequired)
}

// Confinement errors returned by the volume/device/network validators below.
// Unlike ErrElevatedDockerPermissionRequired these are NOT permission-gated:
// a host-path bind mount outside the caller's safe roots, a host device
// mapping, or host/none networking breaks container confinement for ANY
// caller, including holders of the elevated docker permission, so they are
// rejected outright (map to Connect CodeInvalidArgument at the RPC layer).
var (
	ErrDockerVolumeOutsideSafeRoot = errors.New("docker volume source is outside the allowed roots")
	ErrDockerDevicesNotAllowed     = errors.New("docker overrides must not request host device mappings")
	ErrDockerNetworkModeNotAllowed = errors.New("docker network mode is not allowed")
)

// reservedLabelPrefix is the label namespace Carbon Panel uses to identify
// the containers it manages.
const reservedLabelPrefix = "carbon-panel."

// ErrDockerLabelReserved is returned when an override sets a label key in
// the panel's own namespace.
var ErrDockerLabelReserved = errors.New("docker label keys cannot start with '" + reservedLabelPrefix + "', namespace reserved for internal management")

func isReservedLabelKey(key string) bool {
	return strings.HasPrefix(key, reservedLabelPrefix)
}

// ValidateDockerLabels rejects label keys in the panel's own namespace, for
// all callers. It is separate from ValidateDockerOverridesConfinement because
// that also runs at container creation, where a server stored with such a key
// must still get a container; ApplyOverrides leaves the key out instead.
func ValidateDockerLabels(labels map[string]string) error {
	for key := range labels {
		if isReservedLabelKey(key) {
			return ErrDockerLabelReserved
		}
	}
	return nil
}

// ServerOverrideSafeRoots returns the safe roots for per-server
// DockerOverrides volume sources: the server's own data path, plus its
// host-translated form for when the panel itself runs in a container
// (TranslateToHostPath is a no-op on host runs, so including both views is
// always safe).
func ServerOverrideSafeRoots(serverDataPath string) []string {
	return expandWithHostTranslation([]string{serverDataPath})
}

// ModuleSafeRoots returns the safe roots for module volume mounts: the
// owning server's data path (builtin templates mount
// {{server.data_path}}/...) and the global backup directory (native backups
// and restores stage archives under {{config.storage.backup_dir}}). Empty
// roots are dropped; with no safe roots every absolute bind source is
// rejected (fail closed).
func ModuleSafeRoots(serverDataPath, backupDir string) []string {
	return expandWithHostTranslation([]string{serverDataPath, backupDir})
}

func expandWithHostTranslation(roots []string) []string {
	var out []string
	seen := make(map[string]struct{})
	for _, r := range roots {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		for _, cand := range []string{r, TranslateToHostPath(r)} {
			if cand == "" {
				continue
			}
			if _, ok := seen[cand]; !ok {
				seen[cand] = struct{}{}
				out = append(out, cand)
			}
		}
	}
	return out
}

// ValidateVolumeSource enforces host-path confinement for a single mount
// source. Docker named volumes (explicit Type "volume", an empty source, or
// a non-absolute source name) reference daemon-managed storage rather than a
// host path and are always allowed. Anything else that names an absolute
// host path (a bind mount, the default when Type is empty) must resolve
// inside one of safeRoots, checked with files.Within so sibling-prefix
// (/data/srv-evil) and ".." escapes are rejected.
func ValidateVolumeSource(source, mountType string, safeRoots ...string) error {
	if strings.EqualFold(strings.TrimSpace(mountType), "volume") {
		return nil
	}
	src := strings.TrimSpace(source)
	if src == "" {
		return nil
	}
	if isWindowsAbsoluteHostPath(src) && !filepath.IsAbs(src) {
		// A controller on another OS cannot prove that a Windows daemon path is
		// inside its own safe roots. Do not reinterpret it as a named volume.
		return fmt.Errorf("%w: Windows bind-mount source %q cannot be verified against this host's roots", ErrDockerVolumeOutsideSafeRoot, source)
	}
	if !isAbsoluteHostPath(src) {
		return nil
	}
	for _, root := range safeRoots {
		if root == "" {
			continue
		}
		if files.Within(root, src) {
			return nil
		}
	}
	return fmt.Errorf("%w: bind-mount source %q is outside the allowed roots", ErrDockerVolumeOutsideSafeRoot, source)
}

// isAbsoluteHostPath recognizes paths from both native Windows and POSIX
// Docker hosts. Remote daemon bind paths are not interpreted by the
// controller's filepath package, so a POSIX absolute path must remain a host
// path even when the controller itself runs on Windows.
func isAbsoluteHostPath(src string) bool {
	if filepath.IsAbs(src) || strings.HasPrefix(src, "/") || strings.HasPrefix(src, `\\`) {
		return true
	}
	return isWindowsAbsoluteHostPath(src)
}

func isWindowsAbsoluteHostPath(src string) bool {
	return len(src) >= 3 && ((src[0] >= 'a' && src[0] <= 'z') || (src[0] >= 'A' && src[0] <= 'Z')) && src[1] == ':' && (src[2] == '/' || src[2] == '\\')
}

// ValidateDockerVolumeOverrides applies ValidateVolumeSource to every
// DockerOverrides volume entry (Path A: server overrides).
func ValidateDockerVolumeOverrides(volumes []*v1.VolumeMount, safeRoots ...string) error {
	for i, vol := range volumes {
		if vol == nil {
			continue
		}
		if err := ValidateVolumeSource(vol.GetSource(), vol.GetType(), safeRoots...); err != nil {
			return fmt.Errorf("volumes[%d]: %w", i, err)
		}
	}
	return nil
}

// ValidateModuleVolumeMounts applies ValidateVolumeSource to every module
// volume entry (Path B: module volumes, post alias-substitution).
func ValidateModuleVolumeMounts(volumes []ModuleVolumeMount, safeRoots ...string) error {
	for i, vol := range volumes {
		if err := ValidateVolumeSource(vol.Source, vol.Type, safeRoots...); err != nil {
			return fmt.Errorf("volumes[%d]: %w", i, err)
		}
	}
	return nil
}

// ValidateDockerDevices rejects any host device mapping. There is no
// legitimate panel flow that maps host devices into server containers.
func ValidateDockerDevices(devices []string) error {
	for _, d := range devices {
		if strings.TrimSpace(d) != "" {
			return fmt.Errorf("%w: %q", ErrDockerDevicesNotAllowed, d)
		}
	}
	return nil
}

// ValidateDockerNetworkMode rejects network modes that do not publish the
// host ports the panel leases. "host" and "none" do not publish port
// bindings. "container:<name>" joins another container's network stack and
// ignores this container's bindings. Bridge and named networks still publish
// the leased address, protocol, and port.
func ValidateDockerNetworkMode(mode string) error {
	trimmed := strings.TrimSpace(mode)
	lowered := strings.ToLower(trimmed)
	switch lowered {
	case "host", "none":
		return fmt.Errorf("%w: %q does not publish the leased host ports", ErrDockerNetworkModeNotAllowed, trimmed)
	}
	if strings.HasPrefix(lowered, "container:") {
		return fmt.Errorf("%w: %q uses another container's network stack and ignores the leased port bindings", ErrDockerNetworkModeNotAllowed, trimmed)
	}
	return nil
}

// ValidateDockerOverridesConfinement is the single authoritative entry point
// for the volume/device/network gap: it rejects host-breakout-capable
// DockerOverrides for ALL callers (no permission bypass). Wire it in before
// overrides are persisted (CreateServer/UpdateServer) in addition to the
// permission-gated ValidateDockerOverrides above.
func ValidateDockerOverridesConfinement(overrides *v1.DockerOverrides, safeRoots ...string) error {
	if overrides == nil {
		return nil
	}
	if err := ValidateDockerDevices(overrides.GetDevices()); err != nil {
		return err
	}
	if err := ValidateDockerNetworkMode(overrides.GetNetworkMode()); err != nil {
		return err
	}
	if err := ValidateDockerSecurityOpts(overrides.GetSecurityOpt()); err != nil {
		return err
	}
	if err := ValidateDockerServerProtections(overrides); err != nil {
		return err
	}
	if err := ValidateDockerVolumeOverrides(overrides.GetVolumes(), safeRoots...); err != nil {
		return err
	}
	for key, val := range overrides.GetEnvironment() {
		k := strings.ToUpper(strings.TrimSpace(key))
		if k == "JVM_OPTS" || k == "JVM_XX_OPTS" || k == "JVM_DD_OPTS" {
			if err := ValidateJVMOptions(val); err != nil {
				return fmt.Errorf("invalid %s in docker overrides: %w", k, err)
			}
		}
	}
	return nil
}

// ValidateJVMOptions validates JVM arguments and flags for dangerous options
// or invalid heap bounds (INF-3, SEC-6). It disallows command-execution hooks and native
// library loaders that can breach container confinement or execute arbitrary
// commands upon crash/OOM.
func ValidateJVMOptions(opts string) error {
	if strings.ContainsAny(opts, "\x00\r\n") {
		return errors.New("jvm options must not contain control characters or newlines")
	}

	tokens := strings.Fields(opts)
	for _, token := range tokens {
		norm := strings.ToLower(token)

		// 1. Command execution hooks
		if strings.HasPrefix(norm, "-xx:onerror") {
			return fmt.Errorf("dangerous JVM option %q: OnError command execution is forbidden", token)
		}
		if strings.HasPrefix(norm, "-xx:onoutofmemoryerror") {
			return fmt.Errorf("dangerous JVM option %q: OnOutOfMemoryError command execution is forbidden", token)
		}

		// 2. Dynamic native agent / profiler / library loading
		if strings.HasPrefix(norm, "-agentlib:") || strings.HasPrefix(norm, "-agentpath:") {
			return fmt.Errorf("dangerous JVM option %q: native agent loading is forbidden", token)
		}
		if strings.HasPrefix(norm, "-xrun") {
			return fmt.Errorf("dangerous JVM option %q: debug/profiling library loading is forbidden", token)
		}
		if strings.HasPrefix(norm, "-javaagent:") {
			return fmt.Errorf("dangerous JVM option %q: arbitrary javaagent loading is forbidden", token)
		}

		// 3. Dangerous diagnostics / internal VM bypasses
		if strings.HasPrefix(norm, "-xx:+unlockdiagnosticvmoptions") {
			return fmt.Errorf("dangerous JVM option %q: UnlockDiagnosticVMOptions is forbidden", token)
		}

		// 4. Memory flag syntax checks (-Xmx, -Xms, -Xss)
		for _, memPrefix := range []string{"-xmx", "-xms", "-xss"} {
			if strings.HasPrefix(norm, memPrefix) {
				val := norm[len(memPrefix):]
				if val == "" {
					return fmt.Errorf("invalid JVM memory flag %q: missing size value", token)
				}
				lastChar := val[len(val)-1]
				numStr := val
				if lastChar == 'k' || lastChar == 'm' || lastChar == 'g' || lastChar == 't' {
					numStr = val[:len(val)-1]
				}
				if numStr == "" {
					return fmt.Errorf("invalid JVM memory flag %q: missing numeric size", token)
				}
				for _, r := range numStr {
					if r < '0' || r > '9' {
						return fmt.Errorf("invalid JVM memory flag %q: non-numeric size %q", token, numStr)
					}
				}
				if numStr == "0" {
					return fmt.Errorf("invalid JVM memory flag %q: size cannot be zero", token)
				}
			}
		}
	}
	return nil
}
