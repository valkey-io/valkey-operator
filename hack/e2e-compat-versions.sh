#!/usr/bin/env bash
# Report Kubernetes and Valkey releases newer than the ones hack/e2e-compat.json
# tests, as markdown on stdout:
#   - a newer patch of a listed minor (Valkey tag, Kind node image)
#   - a minor newer than the newest listed one
#   - a Kind release newer than the one test-e2e.yml pins
#
# Sources: Docker Hub tags of valkey/valkey and the release notes of the newest
# Kind release, which list the node images built for it. GITHUB_TOKEN, when set,
# authenticates the GitHub API call. With GITHUB_OUTPUT set, it also writes
# outdated=true or outdated=false there.
set -euo pipefail

cd "$(dirname "$0")/.."
file=hack/e2e-compat.json
found=()

# newest <version...>: the highest of the versions, by version sort.
newest() { printf '%s\n' "$@" | sort -V | tail -1; }
newer() { [ "$1" != "$2" ] && [ "$(newest "$1" "$2")" = "$2" ]; }

# --- Kubernetes, from the newest Kind release --------------------------------
auth=()
[ -n "${GITHUB_TOKEN:-}" ] && auth=(-H "Authorization: Bearer $GITHUB_TOKEN")
release=$(curl -fsSL "${auth[@]}" https://api.github.com/repos/kubernetes-sigs/kind/releases/latest)
kind_latest=$(jq -r .tag_name <<<"$release")
mapfile -t images < <(jq -r .body <<<"$release" | grep -oE 'kindest/node:v[0-9]+\.[0-9]+\.[0-9]+@sha256:[0-9a-f]{64}' | sort -u)

listed_k8s=$(jq -r '.kubernetes[] | "\(.minor) \(.image)"' "$file")
max_minor=$(cut -d' ' -f1 <<<"$listed_k8s" | sort -V | tail -1)
while read -r minor image; do
	have=${image#kindest/node:v}; have=${have%%@*}
	best=""
	for i in "${images[@]}"; do
		v=${i#kindest/node:v}; v=${v%%@*}
		[[ $v == "$minor".* ]] && best=$(newest $best "$v")
	done
	if [ -n "$best" ] && newer "$have" "$best"; then
		found+=("Kubernetes $minor: $have to $best, \`$(printf '%s\n' "${images[@]}" | grep -F "node:v$best@")\` (Kind $kind_latest)")
	fi
done <<<"$listed_k8s"
for i in "${images[@]}"; do
	v=${i#kindest/node:v}; v=${v%%@*}; m=${v%.*}
	if newer "$max_minor" "$m"; then
		found+=("Kubernetes $m: new minor, \`$i\` (Kind $kind_latest)")
	fi
done

pinned_kind=$(sed -n 's/^ *KIND_VERSION: *//p' .github/workflows/test-e2e.yml | head -1)
if [ -n "$pinned_kind" ] && newer "$pinned_kind" "$kind_latest"; then
	found+=("Kind: $pinned_kind to $kind_latest (KIND_VERSION in .github/workflows/test-e2e.yml)")
fi

# --- Valkey, from Docker Hub --------------------------------------------------
# tags <major>: every X.Y.Z tag of that major.
tags() {
	local url="https://hub.docker.com/v2/repositories/valkey/valkey/tags?page_size=100&name=$1."
	while [ -n "$url" ] && [ "$url" != null ]; do
		page=$(curl -fsSL "$url")
		jq -r '.results[].name' <<<"$page"
		url=$(jq -r .next <<<"$page")
	done | grep -E "^$1\.[0-9]+\.[0-9]+$" || true
}
listed_valkey=$(jq -r '.valkey[] | "\(.minor) \(.image)"' "$file")
max_valkey=$(cut -d' ' -f1 <<<"$listed_valkey" | sort -V | tail -1)
majors=$(cut -d. -f1 <<<"$(cut -d' ' -f1 <<<"$listed_valkey")" | sort -u)
top=$(newest $majors)
mapfile -t vtags < <(for m in $majors $((top + 1)); do tags "$m"; done | sort -uV)
while read -r minor image; do
	have=${image##*:}
	best=""
	for t in "${vtags[@]}"; do [[ $t == "$minor".* ]] && best=$(newest $best "$t"); done
	if [ -n "$best" ] && newer "$have" "$best"; then
		found+=("Valkey $minor: $have to $best")
	fi
done <<<"$listed_valkey"
for m in $(printf '%s\n' "${vtags[@]}" | cut -d. -f1-2 | sort -uV); do
	if newer "$max_valkey" "$m"; then
		found+=("Valkey $m: new minor, newest $(printf '%s\n' "${vtags[@]}" | grep "^$m\." | sort -V | tail -1)")
	fi
done

# --- report -------------------------------------------------------------------
if [ ${#found[@]} -eq 0 ]; then
	echo "Up to date:"
	echo
	echo "- Kubernetes: $(jq -r '[.kubernetes[].image | sub(".*:v"; "") | sub("@.*"; "")] | join(", ")' "$file")"
	echo "- Valkey: $(jq -r '[.valkey[].image | sub(".*:"; "")] | join(", ")' "$file")"
	echo "- Kind: ${pinned_kind:-$kind_latest}"
	outdated=false
else
	echo "Newer releases than $file tests:"
	echo
	printf -- '- %s\n' "${found[@]}"
	echo
	echo "Update $file (and KIND_VERSION in test-e2e.yml for a new Kind) to test them."
	outdated=true
fi
[ -z "${GITHUB_OUTPUT:-}" ] || echo "outdated=$outdated" >>"$GITHUB_OUTPUT"
