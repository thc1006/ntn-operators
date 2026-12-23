#!/usr/bin/env bash
# Scans the working tree and the latest released image for known vulnerabilities.
# Needs go, gh (authenticated) and docker or podman (CONTAINER_TOOL).
set -euo pipefail

GOVULNCHECK=golang.org/x/vuln/cmd/govulncheck@v1.11.0
CONTAINER_TOOL=${CONTAINER_TOOL:-docker}
repo=${GITHUB_REPOSITORY:-thc1006/ntn-operators}
image=${IMAGE:-ghcr.io/$repo:$(gh api "repos/$repo/releases/latest" -q .tag_name)}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
GOTOOLCHAIN=go$(sed -n 's/^go //p' go.mod)
export GOTOOLCHAIN
unset GOROOT
status=0

echo "== govulncheck: working tree"
go run "$GOVULNCHECK" ./... || status=1

echo "== govulncheck: $image"
cid=$("$CONTAINER_TOOL" create "$image")
"$CONTAINER_TOOL" cp "$cid:/ko-app/cmd" "$tmp/manager"
"$CONTAINER_TOOL" rm "$cid" >/dev/null
go run "$GOVULNCHECK" -mode=binary "$tmp/manager" || status=1

# A project's own advisory page can list what no vulnerability database has yet.
upstream_repo() {
  case $1 in
    github.com/*) cut -d/ -f2,3 <<<"$1" ;;
    google.golang.org/grpc) echo grpc/grpc-go ;;
    go.opentelemetry.io/contrib/*) echo open-telemetry/opentelemetry-go-contrib ;;
    go.opentelemetry.io/otel*) echo open-telemetry/opentelemetry-go ;;
    k8s.io/*) echo "kubernetes/$(cut -d/ -f2 <<<"$1")" ;;
    sigs.k8s.io/*) echo "kubernetes-sigs/$(cut -d/ -f2 <<<"$1")" ;;
  esac
}
linked_tree() { go list -deps -f '{{with .Module}}{{.Path}} {{.Version}}{{end}}' ./cmd; }
linked_image() { go version -m "$tmp/manager" | awk '$1 == "dep" { print $2, $3 }'; }

echo "== upstream repository advisories"
: >"$tmp/hits"
for source in tree image; do
  "linked_$source" | sort -u >"$tmp/modules"
  while read -r module version; do
    name=$(upstream_repo "$module")
    [[ -n $version ]] || continue
    [[ -n $name ]] || { echo "$module" >>"$tmp/unmapped"; continue; }
    # Not @tsv: read folds consecutive tabs, so an empty field would shift the rest.
    if ! gh api --paginate "repos/$name/security-advisories?per_page=100" --jq \
      '.[] | .ghsa_id as $id | .severity as $sev | .vulnerabilities[]
       | [$id, $sev, .package.name, .patched_versions, .vulnerable_version_range]
       | map(. // "") | join("\u001f")' >"$tmp/advisories" </dev/null 2>/dev/null; then
      echo "could not query $name" >>"$tmp/hits"
      continue
    fi
    have=${version#v}
    dir=
    while IFS=$'\x1f' read -r id severity package patched range; do
      # A repository may hold several modules; skip advisories that name another one.
      if [[ $package == "$module"/* ]]; then
        # A module's download leaves out the modules nested in it.
        dir=${dir:-$(go mod download -json "$module@$version" </dev/null | sed -n 's/.*"Dir": "\(.*\)",$/\1/p' || true)}
        # A comma means several names in one field, which no directory check covers.
        [[ -z $dir || $package == *,* || -d $dir/${package#"$module"/} ]] || continue
      elif [[ $package == *.*/* && $package != "$module" ]]; then
        continue
      fi
      # Skip versions older than where the affected range starts, when it says.
      low=$(grep -oE '>=? *v?[0-9]+\.[0-9]+\.[0-9]+' <<<"$range" | grep -oE '[0-9]+\.[0-9]+\.[0-9]+' | sort -V | head -1 || true)
      # A part with no lower bound covers every older version.
      lows=${range//[^>]/} ups=${range//[^<]/}
      [[ $range =~ ^\ *\> && ${#lows} -ge ${#ups} ]] || low=
      [[ -z $low || $(printf '%s\n' "$have" "$low" | sort -V | head -1) == "$low" ]] || continue
      fixes=$(grep -oE '[0-9]+\.[0-9]+\.[0-9]+' <<<"$patched" || true)
      [[ -n $fixes ]] || continue
      # Prefer the fix on the release line in use.
      fix=$(grep -m1 "^${have%.*}\." <<<"$fixes" || sort -V <<<"$fixes" | tail -1)
      if [[ $have != "$fix" && $(printf '%s\n' "$have" "$fix" | sort -V | head -1) == "$have" ]]; then
        echo "$source $id $severity: $module $version, fixed in v$fix" >>"$tmp/hits"
      fi
    done <"$tmp/advisories"
  done <"$tmp/modules"
done
[[ -s $tmp/unmapped ]] && echo "no repository mapped for: $(sort -u "$tmp/unmapped" | tr '\n' ' ')"
# One line per advisory. Advisories with no fixed version are not listed.
sort -u "$tmp/hits" | awk '$1 == "could" || !seen[$1, $2]++'
[[ -s $tmp/hits ]] && status=1

exit "$status"
