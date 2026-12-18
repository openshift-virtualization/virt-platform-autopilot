#!/usr/bin/env bash
#
# Shared guard for the minimum kind version usable with the podman provider.
#
# podman 6 renders the ps template field .Labels as a string rather than a map.
# kind builds `{{index .Labels "io.x-k8s.kind.cluster"}}` to enumerate clusters,
# so on podman 6 every release before v0.33.0 fails with:
#
#   ERROR: failed to list clusters: ... exit status 125
#   Error: template: ps:1:13: ... cannot index slice/array with type string
#
# Verified broken against kind v0.30.0, v0.31.0 and v0.32.0; fixed in v0.33.0.
# Cluster creation and deletion use other code paths and keep working, so the
# breakage does not surface until something enumerates clusters, where it looks
# like a cluster that was just created has gone missing.
#
# Docker is unaffected, so the guard only applies to podman.

MIN_KIND_VERSION_PODMAN="v0.33.0"

# require_kind_version_for_podman <runtime>
#
# Returns 0 for docker, or for podman with a new enough kind. Exits 1 with
# upgrade instructions when podman is paired with a kind that cannot list
# clusters.
require_kind_version_for_podman() {
    local runtime="$1"
    local current

    [ "$runtime" = "podman" ] || return 0
    command -v kind &> /dev/null || return 0

    # kind version -q prints a bare version such as 0.33.0.
    current="$(kind version -q 2>/dev/null)"
    if [ -z "$current" ]; then
        echo "WARNING: could not determine the kind version; skipping the podman compatibility check" >&2
        return 0
    fi

    # sort -V puts the lower version first; if that is the minimum, we are fine.
    if [ "$(printf '%s\nv%s\n' "$MIN_KIND_VERSION_PODMAN" "$current" | sort -V | head -n1)" \
         = "$MIN_KIND_VERSION_PODMAN" ]; then
        return 0
    fi

    echo "ERROR: kind v$current cannot list clusters when using podman." >&2
    echo "       podman 6 broke the label template kind uses before $MIN_KIND_VERSION_PODMAN," >&2
    echo "       which makes an existing cluster look absent." >&2
    echo "       Upgrade with: go install sigs.k8s.io/kind@$MIN_KIND_VERSION_PODMAN" >&2
    echo "       or see https://kind.sigs.k8s.io/docs/user/quick-start/#installation" >&2
    exit 1
}
