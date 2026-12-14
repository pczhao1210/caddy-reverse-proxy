#!/bin/sh
set -eu

fail() {
  printf '%s\n' "$*" >&2
  exit 1
}

mode=local
case "${1:-}" in
  --ci-baseline|--ci-build|--ci-push|--ci-promote) mode=${1#--ci-}; shift ;;
esac
case "$mode:$#" in
  local:1|baseline:1|build:3|push:3|promote:3) ;;
  *) fail "Usage: publish-multiarch.sh repository:tag | --ci-baseline target | --ci-build/--ci-push target arch output-dir | --ci-promote target previous receipt-dir" ;;
esac
target=$1
case "$target" in
  ''|-*|*@*) fail "Supply a repository and tag, not a digest." ;;
esac
case "${target##*/}" in
  *:*) ;;
  *) target="$target:latest" ;;
esac
repository=${target%:*}
if [ "$mode" != local ] && [ "$mode" != build ]; then
  # Never send a release to a registry selected by a workflow input.
  case "$repository" in
    docker.io/*|index.docker.io/*) path=${repository#*/} ;;
    localhost/*) fail "Actions push requires a Docker Hub repository" ;;
    *) path=$repository ;;
  esac
  case "$target" in *[!a-z0-9_./:-]*) fail "Invalid Docker Hub release target" ;; esac
  printf '%s\n' "$path" | grep -Eq '^[a-z0-9][a-z0-9_-]*/[a-z0-9]+([._-]+[a-z0-9]+)*$' &&
    [ "${target##*:}" = latest ] || fail "Actions push requires a Docker Hub namespace/repository:latest"
  repository=docker.io/$path
  target=$repository:latest
fi
root=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
builder=${MULTIARCH_BUILDER:-gateway-multiarch}
tools='docker jq'
case "$mode" in local|build|push) tools="$tools curl trivy sha256sum" ;; esac
for tool in $tools; do
  command -v "$tool" >/dev/null 2>&1 || fail "Required publishing tool is missing: $tool"
done

work=$(mktemp -d)
container=
promotion_started=false
phase='builder setup'
cleanup() {
  status=$?
  trap - EXIT HUP INT TERM
  if [ -n "$container" ]; then
    docker rm -f -v "$container" >/dev/null 2>&1 || true
  fi
  rm -rf -- "$work"
  if [ -n "${GATEWAY_CI_REPORT:-}" ]; then
    printf '\nLast phase: **%s** (publisher exit %s)\n' "$phase" "$status" >> "$GATEWAY_CI_REPORT"
  fi
  if [ "$status" -ne 0 ] && [ "$promotion_started" = false ]; then
    printf 'Validation failed; this process has not updated %s.\n' "$target" >&2
  fi
  exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' HUP TERM

valid_digest() {
  jq -en --arg value "$1" '$value | test("^sha256:[a-f0-9]{64}\\z")' >/dev/null
}

target_digest() {
  if docker buildx imagetools inspect "$target" --format '{{json .Manifest}}' >"$work/target.json" 2>"$work/inspect-error"; then
    digest=$(jq -er '.digest' "$work/target.json")
    valid_digest "$digest" || fail "Invalid registry digest for $target"
    printf '%s\n' "$digest"
  elif grep -Eq 'manifest unknown|MANIFEST_UNKNOWN|not found' "$work/inspect-error"; then
    printf '%s\n' absent
  else
    cat "$work/inspect-error" >&2
    fail "Cannot inspect $target. Check registry access; run docker login in your terminal when needed."
  fi
}

validate_index() {
  jq -e --arg platforms "$2" '
    (.manifests | type == "array") and
    ([.manifests[] | select(.annotations["vnd.docker.reference.type"] != "attestation-manifest") |
      .platform.os + "/" + .platform.architecture] | sort == ($platforms | split(",") | sort))
  ' "$1" >/dev/null || fail "Candidate must contain exactly these runtime platforms: $2"
}

runtime_failure() {
  printf 'Runtime diagnostics for %s:\n' "$platform" >&2
  if ! docker container inspect "$container" --format '{{json .State}}' >&2; then
    printf 'Could not inspect the candidate container state.\n' >&2
  fi
  if ! docker logs --tail 30 "$container" >&2; then
    printf 'Could not read the candidate startup logs.\n' >&2
  fi
  fail "$1"
}

build_image() {
  phase='image build'
  docker buildx build --builder "$builder" \
    --build-arg "GATEWAY_BUILD_VERSION=$(git -C "$root" describe --tags --always --dirty 2>/dev/null || printf devel)" \
    --build-arg "GATEWAY_BUILD_COMMIT=$(git -C "$root" rev-parse --verify HEAD 2>/dev/null || printf unknown)" \
    --file "$root/backend/Dockerfile" --metadata-file "$work/build.json" "$@" "$root"
}

candidate_tag() {
  suffix=$(od -An -N6 -tx1 /dev/urandom | tr -d ' \n')
  printf '%s:multiarch-%s-%s\n' "$repository" "$(date -u +%Y%m%d%H%M%S)" "$suffix"
}

inspect_index() {
  valid_digest "$1" || fail "Invalid candidate digest"
  docker buildx imagetools inspect "$repository@$1" --format '{{json .Manifest}}' >"$work/candidate.json"
  [ "$(jq -r '.digest' "$work/candidate.json")" = "$1" ] || fail "Candidate digest changed."
  validate_index "$work/candidate.json" "$2"
}

child_digest() {
  jq -er --arg arch "$1" '.manifests[] | select(.annotations["vnd.docker.reference.type"] != "attestation-manifest" and .platform.os == "linux" and .platform.architecture == $arch) | .digest' "$work/candidate.json"
}

verify_image() {
  architecture=$1
  platform="linux/$architecture"
  reference=$2
  phase='image identity'
  docker image inspect "$reference" --format '{{json .}}' >"$work/image.json"
  jq -e --arg architecture "$architecture" '.Architecture == $architecture and .Os == "linux"' "$work/image.json" >/dev/null || fail "Image config does not match $platform."
  phase='image verification'
  sh "$root/scripts/scan-image.sh" "$reference" "$work/security-$architecture" || fail "$platform evidence-bound vulnerability scan failed; target tag was not promoted."
  phase='runtime smoke test'
  GATEWAY_ADMIN_TOKEN=multiarch-smoke-$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
  export GATEWAY_ADMIN_TOKEN
  if ! container=$(docker run -d --platform "$platform" --label io.caddy-reverse-proxy.test=multiarch \
    --security-opt no-new-privileges:true --tmpfs /data:rw,nosuid,nodev,size=64m \
    -p 127.0.0.1::8080 -e GATEWAY_DOCKER_ENABLED=false -e GATEWAY_AZURE_ENABLED=false \
    -e GATEWAY_AUTH_REQUIRED=true -e GATEWAY_ADMIN_TOKEN "$reference"); then
    fail "$platform candidate could not start; check Docker and native/binfmt execution support."
  fi
  if ! docker container inspect "$container" --format '{{json .State}}' >"$work/runtime-state.json"; then
    runtime_failure "Cannot inspect the $platform candidate after startup."
  fi
  if ! jq -e '.Running == true' "$work/runtime-state.json" >/dev/null; then
    runtime_failure "$platform candidate exited before runtime validation; check startup logs and native/binfmt execution support."
  fi
  case "$architecture" in
    amd64) machine=62 ;;
    arm64) machine=183 ;;
  esac
  if ! docker exec "$container" /bin/sh -ec '
    for binary in /usr/bin/caddy /usr/local/bin/platform; do
      machine=$(od -An -tu2 -j18 -N2 "$binary")
      printf "%s\n" "$machine" | tr -d " "
    done
  ' >"$work/elf-machines"; then
    runtime_failure "Cannot execute ELF inspection in the $platform candidate; check startup logs and native/binfmt execution support."
  fi
  expected_machines=$(printf '%s\n%s' "$machine" "$machine")
  [ "$(cat "$work/elf-machines")" = "$expected_machines" ] || runtime_failure "Wrong ELF architecture in $platform image."
  if ! docker exec "$container" caddy version >"$work/caddy-version"; then
    runtime_failure "Cannot execute Caddy in the $platform candidate."
  fi
  grep -q '^v2[.]11[.]9 ' "$work/caddy-version" || runtime_failure "Unexpected Caddy version in the $platform candidate."
  if ! docker exec "$container" caddy list-modules >"$work/caddy-modules"; then
    runtime_failure "Cannot inspect Caddy modules in the $platform candidate."
  fi
  grep -qx 'dns.providers.azure' "$work/caddy-modules" || runtime_failure "Azure DNS module is missing in the $platform candidate."
  port=$(docker container inspect "$container" --format '{{json .NetworkSettings.Ports}}' | jq -er '."8080/tcp"[] | select(.HostIp == "127.0.0.1") | .HostPort')
  base="http://127.0.0.1:$port"
  if ! curl --noproxy '*' --silent --show-error --fail --retry 45 --retry-connrefused \
    --retry-all-errors --retry-delay 1 --retry-max-time 120 --max-time 2 \
    --output /dev/null "$base/readyz"; then
    docker logs --tail 30 "$container" >&2
    fail "$platform readiness check failed."
  fi
  curl --noproxy '*' --silent --show-error --fail --max-time 5 --output /dev/null "$base/livez"
  code=$(curl --noproxy '*' --silent --show-error --max-time 5 --output /dev/null --write-out '%{http_code}' "$base/api/status")
  [ "$code" = 401 ] || fail "$platform accepted an unauthenticated management request ($code)."
  curl --noproxy '*' --silent --show-error --fail --max-time 5 \
    --header "Authorization: Bearer $GATEWAY_ADMIN_TOKEN" --output "$work/status.json" "$base/api/status"
  jq -e 'type == "object"' "$work/status.json" >/dev/null
  docker rm -f -v "$container" >/dev/null
  container=
  printf 'Verified %s: %s\n' "$platform" "$reference"
}

verify_remote() {
  child=$(child_digest "$1")
  valid_digest "$child" || fail "Invalid linux/$1 child manifest."
  docker pull --platform "linux/$1" "$repository@$child" >/dev/null
  verify_image "$1" "$repository@$child"
}

platforms=linux/amd64,linux/arm64
case "$mode" in
  baseline) target_digest; exit ;;
  promote)
    previous=$2
    [ "$previous" = absent ] || valid_digest "$previous" || fail "Invalid previous target digest"
    receipts=$3
    commit=$(git -C "$root" rev-parse --verify HEAD)
    set --
    for arch in amd64 arm64; do
      receipt=$receipts/$arch.json
      jq -e --arg commit "$commit" --arg target "$target" --arg arch "$arch" \
        '.commit == $commit and .target == $target and .arch == $arch' "$receipt" >/dev/null || fail "Wrong verification receipt for $arch"
      source_index=$(jq -er .index "$receipt")
      valid_digest "$source_index" || fail "Invalid verified index for $arch"
      set -- "$@" "$repository@$source_index"
    done
    candidate=$(candidate_tag)
    docker buildx imagetools create --tag "$candidate" "$@"
    docker buildx imagetools inspect "$candidate" --format '{{json .Manifest}}' >"$work/combined.json"
    index=$(jq -er .digest "$work/combined.json")
    inspect_index "$index" "$platforms"
    for arch in amd64 arm64; do
      child=$(child_digest "$arch")
      valid_digest "$child" && [ "$child" = "$(jq -er .child "$receipts/$arch.json")" ] || fail "Combined index does not contain the verified $arch manifest."
    done
    ;;
  local|build|push)
    docker info >/dev/null
    docker buildx inspect "$builder" --bootstrap || fail "Configure the $builder Buildx builder; see docs/operations.md."
    if [ "$mode" = local ]; then
      previous=$(target_digest)
      candidate=$(candidate_tag)
      printf 'Previous %s: %s\nCandidate: %s\n' "$target" "$previous" "$candidate"
      build_image --platform "$platforms" --tag "$candidate" --push || fail "Candidate build/push failed; target tag was not promoted."
      index=$(jq -er '."containerimage.digest"' "$work/build.json")
      inspect_index "$index" "$platforms"
      for arch in amd64 arm64; do verify_remote "$arch"; done
    else
      arch=$2
      output=$3
      case "$arch" in amd64|arm64) ;; *) fail "Unsupported native architecture" ;; esac
      native=$(docker version --format '{{.Server.Os}}/{{.Server.Arch}}')
      [ "$native" = "linux/$arch" ] || fail "Expected a native linux/$arch Docker engine, found $native"
      mkdir -p -- "$output"
      if [ "$mode" = build ]; then
        build_image --platform "$native" --tag "$target" --load
        phase='image identity'
        id=$(docker image inspect "$target" --format '{{.Id}}')
        valid_digest "$id" || fail "Invalid built image ID"
        verify_image "$arch" "$id"
        phase='verified image export'
        [ "$(docker image inspect "$target" --format '{{.Id}}')" = "$id" ] || fail "Build tag changed after verification"
        docker image save --output "$output/image-$arch.tar" "$target"
      else
        build_image --platform "$native" --provenance=mode=min --output "type=image,name=$repository,push-by-digest=true,name-canonical=true,push=true"
        phase='candidate manifest verification'
        index=$(jq -er '."containerimage.digest"' "$work/build.json")
        inspect_index "$index" "$native"
        verify_remote "$arch"
        phase='verified digest receipt'
        commit=$(git -C "$root" rev-parse --verify HEAD)
        jq -n --arg arch "$arch" --arg commit "$commit" --arg target "$target" --arg index "$index" --arg child "$child" \
          '{arch:$arch,commit:$commit,target:$target,index:$index,child:$child}' >"$output/$arch.json"
      fi
      exit 0
    fi
    ;;
esac

current=$(target_digest)
[ "$current" = "$previous" ] || fail "$target changed during validation; refusing to replace another publisher's update."
promotion_started=true
docker buildx imagetools create --tag "$target" "$repository@$index"
docker buildx imagetools inspect "$target" --format '{{json .Manifest}}' >"$work/published.json"
validate_index "$work/published.json" "$platforms"
[ "$(jq -r '.digest' "$work/published.json")" = "$index" ] || fail "Published digest differs from the verified candidate; inspect the registry before retrying."
printf 'Published %s\nIndex: %s\nPlatforms: linux/amd64, linux/arm64\nPrevious digest: %s\n' "$target" "$index" "$previous"