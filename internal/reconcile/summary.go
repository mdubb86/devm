package reconcile

import (
	"fmt"
	"strconv"
	"strings"
)

// Name is the kind's name in `devm reconcile --json`, e.g. "port_add".
func (k ChangeKind) Name() string {
	switch k {
	case KindPortAdd:
		return "port_add"
	case KindPortRemove:
		return "port_remove"
	case KindPortChange:
		return "port_change"
	case KindNetworkAdd:
		return "network_add"
	case KindNetworkRemove:
		return "network_remove"
	case KindEnvAdd:
		return "env_add"
	case KindEnvRemove:
		return "env_remove"
	case KindEnvChange:
		return "env_change"
	case KindPackageAdd:
		return "package_add"
	case KindPackageRemove:
		return "package_remove"
	case KindImageChange:
		return "image_change"
	case KindIdentityChange:
		return "identity_change"
	case KindDockerEnabledChange:
		return "docker_enabled_change"
	case KindDockerBuildCacheChange:
		return "docker_build_cache_change"
	case KindSwapChange:
		return "swap_change"
	case KindDiskChange:
		return "disk_change"
	case KindMemoryChange:
		return "memory_change"
	case KindCpuChange:
		return "cpu_change"
	case KindTemplateChange:
		return "template_change"
	case KindServiceExecChange:
		return "service_exec_change"
	case KindServiceRestartChange:
		return "service_restart_change"
	case KindServiceAfterChange:
		return "service_after_change"
	case KindServiceWorkdirChange:
		return "service_workdir_change"
	case KindServiceUserChange:
		return "service_user_change"
	case KindServiceSystemdOverrideChange:
		return "service_systemd_override_change"
	case KindServiceHostnameChange:
		return "service_hostname_change"
	case KindServiceDirectChange:
		return "service_direct_change"
	case KindSecretAdd:
		return "secret_add"
	case KindSecretRemove:
		return "secret_remove"
	case KindSecretChange:
		return "secret_change"
	case KindIronProxyDown:
		return "iron_proxy_down"
	case KindVolumeChange:
		return "volume_change"
	case KindRepoChange:
		return "repo_change"
	case KindCommandsChange:
		return "commands_change"
	case KindBundleRefresh:
		return "bundle_refresh"
	case KindPathChange:
		return "path_change"
	case KindGuestGateChange:
		return "guest_gate_change"
	case KindSnapshotEntryAdd:
		return "snapshot_entry_add"
	case KindSnapshotEntryRemove:
		return "snapshot_entry_remove"
	case KindSnapshotEntryChange:
		return "snapshot_entry_change"
	case KindCronAdd:
		return "cron_add"
	case KindCronRemove:
		return "cron_remove"
	case KindCronChange:
		return "cron_change"
	case KindScriptAdd:
		return "script_add"
	case KindScriptRemove:
		return "script_remove"
	case KindScriptChange:
		return "script_change"
	case KindOriginChange:
		return "origin_change"
	}
	return "unknown"
}

// Summary is the change's one-line description in `devm reconcile`'s
// report.
func (c Change) Summary() string {
	switch c.Kind {
	// A secret change has only its egress side: a stopped VM lists it
	// as pending with this line.
	case KindSecretAdd, KindSecretRemove, KindSecretChange, KindIronProxyDown:
		return c.EgressSummary()
	case KindBundleRefresh:
		return "~ bundle: refreshed (daemon fingerprint updated)"
	case KindPortAdd:
		return fmt.Sprintf("+ port %s (%s)", c.New, c.Service)
	case KindPortRemove:
		return fmt.Sprintf("- port %s (%s)", c.Old, c.Service)
	case KindPortChange:
		return fmt.Sprintf("~ port %s: %s → %s", c.Service, c.Old, c.New)
	case KindNetworkAdd:
		return fmt.Sprintf("+ allow network %s", c.New)
	case KindNetworkRemove:
		return fmt.Sprintf("- allow network %s", c.Old)
	case KindEnvAdd:
		return fmt.Sprintf("+ env: %s.%s = %q", c.Service, c.Key, c.New)
	case KindEnvRemove:
		return fmt.Sprintf("- env: %s.%s", c.Service, c.Key)
	case KindEnvChange:
		return fmt.Sprintf("~ env: %s.%s: %q → %q", c.Service, c.Key, c.Old, c.New)
	case KindPathChange:
		return fmt.Sprintf("~ path: %q → %q", c.Old, c.New)
	case KindGuestGateChange:
		return fmt.Sprintf("~ guest.%s: %s → %s", c.Key, c.Old, c.New)
	case KindSnapshotEntryAdd:
		return fmt.Sprintf("+ snapshot %s", c.Key)
	case KindSnapshotEntryRemove:
		return fmt.Sprintf("- snapshot %s", c.Key)
	case KindSnapshotEntryChange:
		return fmt.Sprintf("~ snapshot %s", c.Key)
	case KindCronAdd:
		return fmt.Sprintf("+ cron %s: %q", c.Key, c.New)
	case KindCronRemove:
		return fmt.Sprintf("- cron %s", c.Key)
	case KindCronChange:
		return fmt.Sprintf("~ cron %s: %q → %q", c.Key, c.Old, c.New)
	case KindScriptAdd:
		return fmt.Sprintf("+ script %s", c.Key)
	case KindScriptRemove:
		return fmt.Sprintf("- script %s", c.Key)
	case KindScriptChange:
		return fmt.Sprintf("~ script %s", c.Key)
	case KindOriginChange:
		return fmt.Sprintf("~ repos.%s origin: %s → %q", c.Key, formatOrigin(c.Old), c.New)
	case KindPackageAdd:
		return fmt.Sprintf("+ package %s", c.Key)
	case KindPackageRemove:
		return fmt.Sprintf("- package %s", c.Key)
	case KindServiceExecChange:
		return fmt.Sprintf("~ service exec: %s", c.Service)
	case KindServiceRestartChange:
		return fmt.Sprintf("~ service restart: %s", c.Service)
	case KindServiceAfterChange:
		return fmt.Sprintf("~ service after: %s", c.Service)
	case KindServiceWorkdirChange:
		return fmt.Sprintf("~ service workdir: %s", c.Service)
	case KindServiceUserChange:
		return fmt.Sprintf("~ service user: %s", c.Service)
	case KindServiceSystemdOverrideChange:
		return fmt.Sprintf("~ service systemd override: %s", c.Service)
	case KindServiceHostnameChange:
		return fmt.Sprintf("~ service hostname: %s: %q → %q", c.Service, c.Old, c.New)
	case KindServiceDirectChange:
		state := "off"
		if c.New == "true" {
			state = "on"
		}
		return fmt.Sprintf("~ service direct: %s: %s", c.Service, state)
	case KindImageChange:
		return "~ base image"
	case KindIdentityChange:
		return "~ project identity"
	case KindDockerEnabledChange:
		return "~ docker"
	case KindDockerBuildCacheChange:
		return fmt.Sprintf("~ docker buildCache: %s → %s", c.Old, c.New)
	case KindSwapChange:
		return fmt.Sprintf("~ swap: %s → %s", c.Old, c.New)
	case KindDiskChange:
		return fmt.Sprintf("~ disk: %s → %s", c.Old, c.New)
	case KindMemoryChange:
		return fmt.Sprintf("~ memory: %s → %s", c.Old, c.New)
	case KindCpuChange:
		return fmt.Sprintf("~ cpu: %s → %s", c.Old, c.New)
	case KindTemplateChange:
		switch {
		case c.Old == "" && c.New != "":
			return fmt.Sprintf("+ template: %s → %s", c.Service, c.Detail)
		case c.Old != "" && c.New == "":
			return fmt.Sprintf("- template: %s (sandbox file persists; recreate to wipe)", c.Detail)
		default:
			return fmt.Sprintf("~ template: %s → %s", c.Service, c.Detail)
		}
	case KindVolumeChange:
		switch c.Op {
		case OpAdd:
			return fmt.Sprintf("+ volume %s at %s", c.Key, c.New)
		case OpRemove:
			return fmt.Sprintf("- volume %s", c.Key)
		default:
			return fmt.Sprintf("~ volume %s.%s: %s → %s", c.Key, c.Field,
				formatChangeValue(c.OldValue), formatChangeValue(c.NewValue))
		}
	case KindRepoChange:
		switch c.Op {
		case OpAdd:
			return fmt.Sprintf("+ repo %s", c.Key)
		case OpRemove:
			return fmt.Sprintf("- repo %s", c.Key)
		default:
			return fmt.Sprintf("~ repo %s.%s: %s → %s", c.Key, c.Field,
				formatChangeValue(c.OldValue), formatChangeValue(c.NewValue))
		}
	case KindCommandsChange:
		switch c.Op {
		case OpAdd:
			return fmt.Sprintf("+ command %s/%s", c.Repo, c.Key)
		case OpRemove:
			return fmt.Sprintf("- command %s/%s", c.Repo, c.Key)
		default:
			return fmt.Sprintf("~ command %s/%s.%s: %s → %s", c.Repo, c.Key, c.Field,
				formatChangeValue(c.OldValue), formatChangeValue(c.NewValue))
		}
	}
	return "(unknown change)"
}

// maxChangeValueDisplayLen caps how much of a long field value
// (typically a repo URL) Summary prints inline before eliding it.
const maxChangeValueDisplayLen = 60

// formatChangeValue renders a KindRepoChange/KindVolumeChange field's
// typed Old/NewValue for display: nil pointers as "(unset)", empty
// strings/slices as `""`, and anything past maxChangeValueDisplayLen
// truncated with a trailing ellipsis so a long URL doesn't blow out
// the reconcile summary line.
func formatChangeValue(v any) string {
	var s string
	switch t := v.(type) {
	case nil:
		return "(unset)"
	case *string:
		if t == nil {
			return "(unset)"
		}
		s = *t
	case *bool:
		if t == nil {
			return "(unset)"
		}
		s = strconv.FormatBool(*t)
	case string:
		s = t
	case []string:
		if t == nil {
			return "(unset)"
		}
		s = strings.Join(t, ",")
	default:
		s = fmt.Sprintf("%v", t)
	}
	if len(s) > maxChangeValueDisplayLen {
		return fmt.Sprintf("%q…", s[:maxChangeValueDisplayLen])
	}
	return fmt.Sprintf("%q", s)
}

// formatOrigin quotes an approved git origin; "" is none recorded.
func formatOrigin(origin string) string {
	if origin == "" {
		return "(none)"
	}
	return strconv.Quote(origin)
}

// EgressSummary is the change's one-line description under the report's
// "network egress" heading: a KindNetwork*, KindSecret* or
// KindIronProxyDown change, or the credential half of a
// KindOriginChange.
func (c Change) EgressSummary() string {
	switch c.Kind {
	case KindNetworkAdd:
		return fmt.Sprintf("+ network.allow: %s", c.Key)
	case KindNetworkRemove:
		return fmt.Sprintf("- network.allow: %s", c.Key)
	case KindSecretAdd:
		return fmt.Sprintf("+ secret: %s", c.Key)
	case KindSecretRemove:
		return fmt.Sprintf("- secret: %s", c.Key)
	case KindSecretChange:
		return fmt.Sprintf("~ secret rotated: %s", c.Key)
	case KindIronProxyDown:
		return "~ iron-proxy: restoring (missing/stale)"
	case KindOriginChange:
		return fmt.Sprintf("~ repos.%s credential: scoped to origin %q", c.Key, c.New)
	}
	return "(unknown iron-proxy change)"
}
