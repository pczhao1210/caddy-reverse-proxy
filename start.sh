#!/bin/sh
set -eu

latest_image() {
  image_repository=${1%%@*}
  image_name=${image_repository##*/}
  case "$image_name" in
    *:*) image_repository=${image_repository%:*} ;;
  esac
  printf '%s:latest\n' "$image_repository"
}

ROOT_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
IMAGE=$(latest_image "${IMAGE:-pczhao1210/caddy-reverse-proxy}")
PUSH_IMAGE=${PUSH_IMAGE:-}
if [ -n "$PUSH_IMAGE" ]; then
  PUSH_IMAGE=$(latest_image "$PUSH_IMAGE")
fi
CONTAINER_NAME=${CONTAINER_NAME:-caddy-reverse-proxy}
DATA_DIR=${DATA_DIR:-"$HOME/docker_files/caddy-reverse-proxy"}
HTTP_PORT=${HTTP_PORT:-80}
HTTPS_PORT=${HTTPS_PORT:-443}
MANAGEMENT_PORT=${MANAGEMENT_PORT:-8080}
DOCKER_NETWORKS=${DOCKER_NETWORKS:-}
WAIT_TIMEOUT=${WAIT_TIMEOUT:-120}

if [ -n "${ENV_FILE:-}" ]; then
  case "$ENV_FILE" in
    /*) ;;
    *) ENV_FILE="$ROOT_DIR/$ENV_FILE" ;;
  esac
elif [ -f "$ROOT_DIR/.env" ]; then
  ENV_FILE="$ROOT_DIR/.env"
else
  ENV_FILE="$ROOT_DIR/.env.example"
fi

usage() {
  cat <<EOF
Usage: ./start.sh <command> [--follow|-f|follow]
       ./start.sh ci-logs RUN_ID

Commands:
  build, --build      Dispatch a GitHub Actions build and check of AMD64 + ARM64 (no push)
  push, --push        Dispatch a verified AMD64 + ARM64 Docker Hub release on GitHub Actions
  ci-logs, --ci-logs  Show an existing image run's failed steps and check results (no dispatch)
  start, --start      Start one gateway container and wait for readiness
  stop, --stop        Stop the gateway container and preserve data
  restore, --restore  Remove the container, persisted data directory, and image
  help, --help        Show this help

Build/push option:
  --follow, -f, follow  Watch the run and show a verification summary on failure

Environment:
  IMAGE             Gateway repository (tag is always latest)
  PUSH_IMAGE        Docker Hub repository (tag is always latest; default: IMAGE)
  ENV_FILE          Optional environment file (default: .env, then .env.example)
  CONTAINER_NAME    Container name (default: caddy-reverse-proxy)
  DATA_DIR          Persistent data (default: ~/docker_files/caddy-reverse-proxy)
  HTTP_PORT         Host HTTP port (default: 80)
  HTTPS_PORT        Host HTTPS port (default: 443)
  MANAGEMENT_PORT   Loopback-only Console port (default: 8080)
  DOCKER_NETWORKS   Optional comma-separated workload networks
  WAIT_TIMEOUT      Readiness timeout in seconds (default: 120)

Run build/push from a clean, pushed branch with an authenticated GitHub CLI (gh).
Push is restricted to the repository's default branch. Without a follow option, dispatch returns immediately.
Docker Hub example:
  ./start.sh push --follow
  PUSH_IMAGE=pczhao1210/caddy-reverse-proxy:latest ./start.sh push
EOF
}

fail() {
  printf '%s\n' "$*" >&2
  exit 1
}

require_docker() {
  command -v docker >/dev/null 2>&1 || fail \
    "Docker is not installed or not in PATH. Use the interactive local deployment command in the README for guided Debian/Ubuntu installation."
  docker info >/dev/null 2>&1 || fail "Docker daemon is not reachable."
}

build_image() {
  docker build -f "$ROOT_DIR/backend/Dockerfile" -t "$IMAGE" \
    --build-arg "GATEWAY_BUILD_VERSION=$(git -C "$ROOT_DIR" describe --tags --always --dirty 2>/dev/null || printf devel)" \
    --build-arg "GATEWAY_BUILD_COMMIT=$(git -C "$ROOT_DIR" rev-parse --verify HEAD 2>/dev/null || printf unknown)" "$ROOT_DIR"
}

image_run_summary() (
  run_id=$1
  case "$run_id" in
    ''|0*|*[!0-9]*) fail "Expected a positive numeric GitHub Actions run ID." ;;
  esac
  command -v gh >/dev/null 2>&1 || fail "Install GitHub CLI (gh) and sign in with Actions read access."
  cd "$ROOT_DIR"
  details=$(gh run view "$run_id" --json workflowName,headSha,status,conclusion,url,jobs --jq '
    select(.workflowName == "Gateway image") |
    ([.headSha[:7], (if .status == "completed" then .conclusion else .status end), .url] | @tsv),
    (.jobs[] | select(.conclusion == "failure") |
      (.steps | map(select(.conclusion == "failure")) | .[0]) as $step |
      [.databaseId, .name, ($step.name // "step unavailable"),
       (.url + (if $step.number then "#step:\($step.number):1" else "" end))] | @tsv)
  ') || fail "Cannot read GitHub Actions run $run_id."
  [ -n "$details" ] || fail "Run $run_id is not a Gateway image workflow."
  {
    read -r revision state url
    printf 'Gateway image run %s (%s): %s\n%s\n' "$run_id" "$revision" "$state" "$url"
    while IFS="$(printf '\t')" read -r job_id job_name step link; do
      printf '\n%s: %s\n  %s\n' "$job_name" "$step" "$link"
      case "$job_name" in
        'native ('*) ;;
        *) continue ;;
      esac
      # Job logs can contain arbitrary command output. Only display the fixed
      # stage markers emitted by scan-image.sh, never the raw failed step.
      if ! gh api "repos/{owner}/{repo}/actions/jobs/$job_id/logs" </dev/null | LC_ALL=C awk '
        { sub(/\r$/, "") }
        /^[0-9-]+T[0-9:.]+Z Trivy (raw-image|dependencies|final-image): (completed|policy-blocked|tool-error) \(exit [0-9]+, [0-9]+s\)$/ {
          sub(/:$/, "", $3); sub(/,$/, "", $6); sub(/\)$/, "", $7)
          printf "  %s UTC  Trivy %-14s %-15s exit %-3s %s\n", substr($1, 12, 8), $3, $4, $6, ($7 == "0s" ? "<1s" : $7)
          seen = 1
        }
        END { if (!seen) exit 1 }
      '; then
        printf '  No verification markers available. See the failed step above.\n' >&2
      fi
    done
  } <<EOF
$details
EOF
)

dispatch_image() (
  mode=$1
  workflow=gateway-image.yml
  command -v git >/dev/null 2>&1 || fail "A Git checkout is required to dispatch its exact commit."
  command -v gh >/dev/null 2>&1 || fail "Install GitHub CLI (gh) and sign in with Actions write access."
  cd "$ROOT_DIR"
  branch=$(git symbolic-ref --quiet --short HEAD) || fail "Check out a pushed branch before dispatching an image workflow."
  revision=$(git rev-parse --verify HEAD)
  changes=$(git status --porcelain)
  [ -z "$changes" ] || fail "Commit and push your changes before dispatching; Actions cannot build the local working tree."
  target=$IMAGE
  if [ "$mode" = push ]; then
    PUSH_IMAGE=${PUSH_IMAGE:-$IMAGE}
    validate_docker_hub_image
    target=$PUSH_IMAGE
  fi
  remote_revision=$(gh api --method GET 'repos/{owner}/{repo}/commits' -f "sha=$branch" -F per_page=1 --jq '.[0].sha')
  [ "$remote_revision" = "$revision" ] || fail "The remote branch does not match local HEAD. Sync the branch before dispatching."
  if [ "$2" = false ]; then
    gh workflow run "$workflow" --ref "$branch" -f "mode=$mode" -f "image=$target" -f "expected_sha=$revision"
    printf 'Dispatched %s for %s (%s); completion is not yet verified. See: gh run list --workflow %s --branch %s\n' "$mode" "$revision" "$target" "$workflow" "$branch"
    return
  fi

  run_details=$(gh api --method POST "repos/{owner}/{repo}/actions/workflows/$workflow/dispatches" \
    -H 'X-GitHub-Api-Version: 2022-11-28' -F return_run_details=true \
    -f "ref=$branch" -f "inputs[mode]=$mode" -f "inputs[image]=$target" -f "inputs[expected_sha]=$revision" \
    --jq '[.workflow_run_id, .html_url] | @tsv')
  read -r run_id run_url <<EOF
$run_details
EOF
  case "$run_id" in
    ''|0*|*[!0-9]*) fail "Dispatch accepted, but GitHub returned no valid run ID. Check gh run list --workflow $workflow --branch $branch before retrying." ;;
  esac
  printf 'Dispatched %s for %s (%s). Run %s: %s\n' "$mode" "$revision" "$target" "$run_id" "$run_url"
  printf 'Ctrl+C stops local watching only. Resume: gh run watch %s --exit-status\n' "$run_id"
  gh run watch "$run_id" --exit-status || {
    watch_status=$?
    if [ "$watch_status" -eq 1 ]; then
      image_run_summary "$run_id" >&2 || printf 'Run details: %s\n' "$run_url" >&2
    fi
    exit "$watch_status"
  }
)

ensure_image() {
  case "$IMAGE" in
    */*)
      printf 'Pulling %s...\n' "$IMAGE"
      docker pull "$IMAGE"
      ;;
    *)
      if docker image inspect "$IMAGE" >/dev/null 2>&1; then
        return
      fi
      printf 'Building %s...\n' "$IMAGE"
      build_image
      ;;
  esac
}

validate_data_dir() {
  command -v realpath >/dev/null 2>&1 || fail "realpath is required to validate DATA_DIR."
  data_root=$(realpath -m -- "$HOME/docker_files")
  resolved_data_dir=$(realpath -m -- "$DATA_DIR")
  case "$resolved_data_dir" in
    "$data_root"/*) ;;
    *) fail "DATA_DIR must resolve below $data_root so restore cannot remove an unrelated path." ;;
  esac
  [ "$resolved_data_dir" != "$data_root" ] || fail "DATA_DIR cannot be $data_root."
  DATA_DIR=$resolved_data_dir
}

prepare_data_dir() {
  validate_data_dir
  mkdir -p "$DATA_DIR/platform" "$DATA_DIR/caddy"
  chmod 700 "$DATA_DIR" "$DATA_DIR/platform"
}

resolve_admin_token() {
  ADMIN_TOKEN=$(sed -n 's/^GATEWAY_ADMIN_TOKEN=//p' "$ENV_FILE" | tail -n 1)
  case "$ADMIN_TOKEN" in
    \"*\") ADMIN_TOKEN=${ADMIN_TOKEN#\"}; ADMIN_TOKEN=${ADMIN_TOKEN%\"} ;;
    \'*\') ADMIN_TOKEN=${ADMIN_TOKEN#\'}; ADMIN_TOKEN=${ADMIN_TOKEN%\'} ;;
  esac
  token_file="$DATA_DIR/platform/admin-token"
  ADMIN_TOKEN_SOURCE=$ENV_FILE
  if [ -z "$ADMIN_TOKEN" ] || [ "$ADMIN_TOKEN" = "change-me" ]; then
    if [ -f "$token_file" ]; then
      ADMIN_TOKEN=$(sed -n '1p' "$token_file")
      ADMIN_TOKEN_SOURCE=$token_file
    else
      ADMIN_TOKEN=$(od -An -N24 -tx1 /dev/urandom | tr -d ' \n')
      umask 077
      printf '%s\n' "$ADMIN_TOKEN" >"$token_file"
      ADMIN_TOKEN_SOURCE=generated
    fi
  fi
  printf '%s' "$ADMIN_TOKEN" | grep -Eqx '[A-Za-z0-9._~-]{32,512}' ||
    fail "GATEWAY_ADMIN_TOKEN from $ADMIN_TOKEN_SOURCE must be 32-512 characters from A-Z a-z 0-9 . _ ~ -."
  GATEWAY_ADMIN_TOKEN=$ADMIN_TOKEN
  export GATEWAY_ADMIN_TOKEN
}

validate_wait_timeout() {
  case "$WAIT_TIMEOUT" in
    '' | *[!0-9]*) fail "WAIT_TIMEOUT must be a positive integer number of seconds." ;;
  esac
  [ "$WAIT_TIMEOUT" -gt 0 ] || fail "WAIT_TIMEOUT must be a positive integer number of seconds."
}

stop_container() {
  containers=$(docker container ls -a --no-trunc --format '{{.Names}} {{.ID}} {{.Label "io.caddy-reverse-proxy.managed"}}') ||
    fail "Cannot determine gateway container ownership."
  while read -r name id managed; do
    [ "$name" = "$CONTAINER_NAME" ] || continue
    [ "$managed" = true ] && [ -n "$id" ] || fail "Refusing to remove unmanaged container: $CONTAINER_NAME"
    docker rm -f "$id" >/dev/null
  done <<EOF
$containers
EOF
}

validate_networks() {
  networks=
  [ -z "$DOCKER_NETWORKS" ] && return
  networks=$(printf '%s\n' "$DOCKER_NETWORKS" | tr ',' '\n')
  while IFS= read -r network; do
    docker network inspect "$network" >/dev/null 2>&1 || fail "Docker network does not exist: $network"
  done <<EOF
$networks
EOF
}

connect_networks() {
  networks=
  [ -z "$DOCKER_NETWORKS" ] && return
  networks=$(printf '%s\n' "$DOCKER_NETWORKS" | tr ',' '\n')
  while IFS= read -r network; do
    if ! docker network connect "$network" "$CONTAINER_NAME"; then
      stop_container
      fail "Failed to connect $CONTAINER_NAME to Docker network $network."
    fi
  done <<EOF
$networks
EOF
}

wait_for_readiness() {
  started_at=$(date +%s)
  while :; do
    if docker exec "$CONTAINER_NAME" wget -q -T 2 -O /dev/null http://127.0.0.1:8080/readyz; then
      return
    fi
    if [ "$(docker inspect -f '{{.State.Running}}' "$CONTAINER_NAME" 2>/dev/null || true)" != "true" ]; then
      docker logs --tail 50 "$CONTAINER_NAME" >&2 || true
      fail "Gateway container stopped before becoming ready."
    fi
    now=$(date +%s)
    if [ $((now - started_at)) -ge "$WAIT_TIMEOUT" ]; then
      docker logs --tail 50 "$CONTAINER_NAME" >&2 || true
      fail "Gateway did not become ready within $WAIT_TIMEOUT seconds."
    fi
    sleep 2
  done
}

validate_docker_hub_image() {
  first_component=${PUSH_IMAGE%%/*}

  [ "$first_component" != "$PUSH_IMAGE" ] || fail \
    "Docker Hub image must include a username or organization, for example: pczhao1210/caddy-reverse-proxy:latest"

  case "$first_component" in
    docker.io|index.docker.io)
      docker_hub_path=${PUSH_IMAGE#*/}
      case "$docker_hub_path" in
        */*) ;;
        *) fail "Docker Hub image must include a username or organization." ;;
      esac
      ;;
    *.*|*:*|localhost)
      fail "PUSH_IMAGE must target Docker Hub, not $first_component."
      ;;
  esac
}

resolve_push_image() {
  if [ -n "$PUSH_IMAGE" ]; then
    return
  fi
  case "$IMAGE" in
    */*) PUSH_IMAGE=$IMAGE ;;
    *)
      docker_hub_username=$(docker info 2>/dev/null | sed -n 's/^[[:space:]]*Username:[[:space:]]*//p' | sed -n '1p')
      [ -n "$docker_hub_username" ] || return 1
      PUSH_IMAGE="$docker_hub_username/$IMAGE"
      ;;
  esac
}

remove_image() {
  image_to_remove=$1
  if docker image inspect "$image_to_remove" >/dev/null 2>&1; then
    docker image rm "$image_to_remove"
  fi
}

remove_data_dir() {
  [ -e "$DATA_DIR" ] || return 0
  if rm -rf -- "$DATA_DIR" 2>/dev/null; then
    return
  fi
  cleanup_image=$IMAGE
  if ! docker image inspect "$cleanup_image" >/dev/null 2>&1; then
    cleanup_image=alpine:3.24.4@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf
  fi
  docker run --rm \
    --network none \
    --entrypoint /bin/sh \
    -v "$DATA_DIR:/data" \
    "$cleanup_image" \
    -c 'find /data -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +'
  rmdir "$DATA_DIR" 2>/dev/null || fail "Failed to remove data directory: $DATA_DIR"
}

command_name=${1:-help}
case "$command_name" in
  --*) command_name=${command_name#--} ;;
esac

if [ "$command_name" = ci-logs ]; then
  [ "$#" -eq 2 ] || fail "Usage: ./start.sh ci-logs RUN_ID"
  image_run_summary "$2"
  exit 0
fi

follow=false
if [ "$#" -gt 1 ]; then
  [ "$#" -eq 2 ] || fail "Too many arguments. Run ./start.sh help for usage."
  case "$command_name" in
    build|push) ;;
    *) fail "Only build and push accept a follow option. Run ./start.sh help for usage." ;;
  esac
  case "$2" in
    --follow|-f|follow) follow=true ;;
    *) fail "Unknown $command_name option: $2 (expected --follow, -f, or follow)." ;;
  esac
fi

case "$command_name" in
  build|push)
    dispatch_image "$command_name" "$follow"
    ;;
  start)
    require_docker
    [ -f "$ENV_FILE" ] || fail "Environment file not found: $ENV_FILE"
    validate_wait_timeout
    ensure_image
    prepare_data_dir
    resolve_admin_token
    validate_networks
    stop_container
    printf 'Starting %s with data in %s...\n' "$CONTAINER_NAME" "$DATA_DIR"
    docker run -d \
      --name "$CONTAINER_NAME" \
      --restart unless-stopped \
      --env-file "$ENV_FILE" \
      -e GATEWAY_PROFILE=vm \
      -e GATEWAY_DEPLOYMENT_MODE=container-socket \
      -e GATEWAY_ADMIN_TOKEN \
      -e GATEWAY_DOCKER_ENABLED=true \
      -p "$HTTP_PORT:80" \
      -p "$HTTPS_PORT:443" \
      -p "127.0.0.1:$MANAGEMENT_PORT:8080" \
      --add-host host.docker.internal:host-gateway \
      -v "$ROOT_DIR/config:/config:ro" \
      -v "$DATA_DIR:/data" \
      -v /var/run/docker.sock:/var/run/docker.sock:ro \
      --security-opt no-new-privileges:true \
      --label io.caddy-reverse-proxy.managed=true \
      "$IMAGE" >/dev/null
    connect_networks
    wait_for_readiness
    printf 'Gateway is ready at http://127.0.0.1:%s\n' "$MANAGEMENT_PORT"
    if [ "$ADMIN_TOKEN_SOURCE" = generated ]; then
      printf 'Generated admin token: %s\n' "$ADMIN_TOKEN"
      printf 'The token is stored in %s/platform/admin-token.\n' "$DATA_DIR"
    else
      printf 'Admin token loaded from %s.\n' "$ADMIN_TOKEN_SOURCE"
    fi
    ;;
  stop)
    require_docker
    stop_container
    printf 'Gateway stopped. Data remains in %s.\n' "$DATA_DIR"
    ;;
  restore)
    require_docker
    validate_data_dir
    printf 'Removing %s, %s, and the local image...\n' "$CONTAINER_NAME" "$DATA_DIR"
    stop_container
    remove_data_dir
    remove_image "$IMAGE"
    if resolve_push_image && [ "$PUSH_IMAGE" != "$IMAGE" ]; then
      remove_image "$PUSH_IMAGE"
    fi
    printf '%s\n' 'Local gateway state has been removed.'
    ;;
  help)
    usage
    ;;
  *)
    usage >&2
    fail "Unknown command: $command_name"
    ;;
esac