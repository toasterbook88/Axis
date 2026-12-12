package modellife

import (
	"strings"

	"github.com/toasterbook88/axis/internal/models"
)

const (
	LegacyManagedOwnerMarker     = "axis-model-ownership:managed"
	LegacyOwnershipUnknownMarker = "axis-model-ownership:unavailable"
)

// LegacyOwnershipGuard defines target-side checks for ordinary lifecycle
// scripts. Each script calls the checks before mutating units or processes.
const LegacyOwnershipGuard = `
_axis_target_os=
_axis_managed_owner() {
    printf '%s\n' '` + LegacyManagedOwnerMarker + `' 'refusing ordinary lifecycle action on a managed deployment' >&2
    exit 1
}
_axis_unknown_owner() {
    printf '%s\n' '` + LegacyOwnershipUnknownMarker + `' 'refusing lifecycle action because target ownership is unverified' >&2
    exit 1
}
_axis_refuse_reserved_name() {
    case "$1" in
        ` + models.ManagedSystemdUnitPrefix + `*|` + models.ManagedLaunchdLabelPrefix + `*) _axis_managed_owner ;;
    esac
}
_axis_check_unit_name() {
    _axis_refuse_reserved_name "$1"
    case "$1" in
        ""|-*|*/*|*"["*|*"]"*|*"*"*|*"?"*|*[[:space:]]*) _axis_unknown_owner ;;
    esac
}
_axis_resolve_legacy_unit() {
    _axis_check_unit_name "$2"
    _axis_native_id=$(systemctl "$1" show --property=Id --value -- "$2" 2>/dev/null) || _axis_unknown_owner
    _axis_check_unit_name "$_axis_native_id"
    case "$_axis_native_id" in
        *.service) ;;
        *) _axis_unknown_owner ;;
    esac
    # A system-scope user manager is an ancestor of every user-scope unit.
    if [ "$1" = --system ]; then
        case "$_axis_native_id" in
            user@*.service|user-runtime-dir@*.service) _axis_unknown_owner ;;
        esac
    fi
}
_axis_pid_is_unmanaged() {
    case "$1" in ""|0|1|*[!0-9]*) _axis_unknown_owner ;; esac
    if [ -z "${_axis_target_os-}" ]; then
        _axis_target_os=$(uname -s 2>/dev/null) || _axis_unknown_owner
        if [ "$_axis_target_os" = Linux ]; then
            _axis_init_comm=$(cat /proc/1/comm 2>/dev/null) || _axis_unknown_owner
            if [ "$_axis_init_comm" = systemd ]; then
                _axis_init_group=$(cat /proc/1/cgroup 2>/dev/null) || _axis_unknown_owner
                # Pure or hybrid hierarchy: every line well formed and PID 1
                # in the unified init scope.
                printf '%s\n' "$_axis_init_group" | awk '
                    $0 == "0::/init.scope" { init=1 }
                    !/^[0-9]+:[^:]*:\// || /(^|\/)\.\.(\/|$)/ { bad=1 }
                    END { exit !(init && !bad) }
                ' 2>/dev/null || _axis_unknown_owner
            fi
        fi
    fi
    case "$_axis_target_os" in
        Linux) ;;
        Darwin) return 0 ;;
        *) _axis_unknown_owner ;;
    esac
    if [ ! -r "/proc/$1/cgroup" ]; then
        [ ! -d "/proc/$1" ] || _axis_unknown_owner
        if _axis_alive=$(LC_ALL=C kill -0 "$1" 2>&1); then
            _axis_unknown_owner
        fi
        case "$_axis_alive" in
            *"No such process"*) return 1 ;;
            *) _axis_unknown_owner ;;
        esac
    fi
    _axis_group_data=$(cat "/proc/$1/cgroup" 2>/dev/null) || _axis_unknown_owner
    printf '%s\n' "$_axis_group_data" | awk -v prefix='` + models.ManagedSystemdUnitPrefix + `' '
        {
            if (!sub(/^[0-9]+:[^:]*:/, "")) { bad=1; next }
            if ($0 !~ /^\// || $0 ~ /(^|\/)\.\.(\/|$)/) { bad=1; next }
            seen=1
            count=split($0, parts, "/")
            for (i=1; i<=count; i++) if (index(parts[i], prefix)==1) managed=1
        }
        END { if (managed) exit 2; if (!seen || bad) exit 3 }
    ' 2>/dev/null
    case "$?" in
        0) return 0 ;;
        2) _axis_managed_owner ;;
        *) _axis_unknown_owner ;;
    esac
}
`

const legacyRuntimeMaskGuard = `
_axis_mask_requires_clearance() {
    _axis_load=$(systemctl "$1" show --property=LoadState --value -- "$2" 2>/dev/null) || _axis_unknown_owner
    case "$_axis_load" in
        loaded|not-found) return 1 ;;
        masked) ;;
        *) _axis_unknown_owner ;;
    esac
    _axis_file_state=$(systemctl "$1" show --property=UnitFileState --value -- "$2" 2>/dev/null) || _axis_unknown_owner
    [ "$_axis_file_state" = masked-runtime ] || _axis_unknown_owner
    _axis_paths=$(systemctl "$1" show --property=UnitPath --value 2>/dev/null) || _axis_unknown_owner
    case "$_axis_paths" in
        ""|*"["*|*"]"*|*"*"*|*"?"*|*\\*) _axis_unknown_owner ;;
    esac
    _axis_mask_seen=0
    for _axis_dir in $_axis_paths; do
        case "$_axis_dir" in /*) ;; *) _axis_unknown_owner ;; esac
        [ ! -d "$_axis_dir" ] || [ -x "$_axis_dir" ] || _axis_unknown_owner
        _axis_fragment="$_axis_dir/$2"
        if [ -L "$_axis_fragment" ]; then
            _axis_link=$(readlink "$_axis_fragment") || _axis_unknown_owner
            if [ "$_axis_mask_seen" = 0 ] && [ "$_axis_link" = /dev/null ]; then
                case "$_axis_dir" in /run/*) _axis_mask_seen=1; continue ;; esac
            fi
            _axis_refuse_reserved_name "${_axis_link##*/}"
            _axis_unknown_owner
        fi
        if [ -f "$_axis_fragment" ]; then
            [ "$_axis_mask_seen" = 1 ] || _axis_unknown_owner
            return 0
        fi
        [ ! -e "$_axis_fragment" ] || _axis_unknown_owner
    done
    _axis_unknown_owner
}
`

// LegacySystemdScope returns a fixed CLI argument for a recognized supervisor.
func LegacySystemdScope(supervisor string) string {
	switch supervisor {
	case "systemd-user":
		return "--user"
	case models.SupervisorSystemdSystem:
		return "--system"
	default:
		return ""
	}
}

// LegacyUnitCheck emits a target-side command that validates the supplied
// name and, for systemd, assigns the checked service ID to _axis_native_id.
func LegacyUnitCheck(supervisor, name string) string {
	unit := strings.TrimSpace(name)
	if unit == "" {
		return ""
	}
	scope := LegacySystemdScope(supervisor)
	if scope == "" {
		return "_axis_refuse_reserved_name " + shellQuote(unit) + "; "
	}
	return "_axis_resolve_legacy_unit " + scope + " " + shellQuote(unit) + "; "
}
