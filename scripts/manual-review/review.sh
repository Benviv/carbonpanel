#!/usr/bin/env bash
# SPDX-License-Identifier: MPL-2.0
#
# Local manual-review harness for Carbon Panel.
#
# Runs one or two throwaway panels from a git ref inside Docker (WSL), with
# isolated data directories, auto-created admin accounts, stable ports and a
# shared Docker daemon so cross-installation ownership can be reviewed.
#
# Usage (from Windows):
#   wsl.exe -e bash scripts/manual-review/review.sh up [--instances 2] [--ref HEAD]
#   wsl.exe -e bash scripts/manual-review/review.sh status
#   wsl.exe -e bash scripts/manual-review/review.sh down
#
# Safe by design: state lives outside the repository in
#   $HOME/.cache/carbon-review/<sha>/
# and `down` keeps data; only the separately named reset deletes owned data.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
CACHE_ROOT="${XDG_CACHE_HOME:-$HOME/.cache}/carbon-review"

BASE_PORT_A=18081
BASE_PORT_B=18082
ADMIN_USER="review"
ADMIN_EMAIL="review@carbon.invalid"
ADMIN_PASSWORD="CarbonReview123!"

usage() {
  cat <<'EOF'
Usage: review.sh <command> [options]

Commands:
  up        Build (if needed) and start the review instance(s)
  status    Show instance URLs, health and data directories
  logs      Follow panel logs (a|b)
  down      Stop instances (keeps data)
  reset     Stop instances and delete their data (explicit, destructive)
  urls      Print review URLs only

Options for `up`:
  --ref <git-ref>     Commit/branch to run (default: HEAD)
  --instances <1|2>   Start one or two panels on one Docker daemon (default: 2)
  --no-build          Reuse an existing image for this ref
  --recreate          Recreate containers even if they already run

Review credentials (local-only, not a secret):
  user: review
  pass: CarbonReview123!
EOF
}

log() { printf '\033[36m[review]\033[0m %s\n' "$*"; }
warn() { printf '\033[33m[review]\033[0m %s\n' "$*" >&2; }
die() { printf '\033[31m[review] %s\033[0m\n' "$*" >&2; exit 1; }

need() { command -v "$1" >/dev/null 2>&1 || die "missing required command: $1"; }

resolve_ref() {
  git -C "$REPO_ROOT" rev-parse --verify "$1^{commit}" 2>/dev/null ||
    die "unknown ref: $1"
}

state_dir_for() { echo "$CACHE_ROOT/${1:0:12}"; }
compose_file() { echo "$1/compose.yaml"; }
project_name() { echo "carbon-review-${1:0:12}"; }

current_sha() {
  local sha="${REVIEW_SESSION_SHA:-}"
  if [ -z "$sha" ] && [ -f "$CACHE_ROOT/current" ]; then sha="$(cat "$CACHE_ROOT/current")"; fi
  [ -z "$sha" ] || [[ "$sha" =~ ^[0-9a-f]{40}$ ]] || die "invalid review session revision"
  printf '%s' "$sha"
}

session_marker() { printf 'carbon-dual-review-v1\n%s\n%s\n%s' "$1" "$2" "$REPO_ROOT"; }

check_session_path() {
  local sha="$1" dir="$2" root home_real
  [[ "$dir" = /* ]] || die "review session path must be absolute"
  [[ "$dir" != *$'\n'* && "$dir" != *$'\r'* ]] || die "invalid review session path"
  root="$(realpath -m "$CACHE_ROOT")"; home_real="$(realpath -m "$HOME")"
  case "$root/" in "$home_real"/*) ;; *) die "review cache is outside the user home" ;; esac
  [ ! -L "$dir" ] && [ "$(realpath -m "$dir")" = "$root/${sha:0:12}" ] || die "invalid review session path"
}

assert_session() {
  local sha="$1" dir="$2" marker="$2/.carbon-review-owner"
  check_session_path "$sha" "$dir"
  [ -f "$marker" ] && [ ! -L "$marker" ] && [ "$(cat "$marker")" = "$(session_marker "$sha" "$dir")" ] ||
    die "review session has no matching ownership marker"
}

init_session() {
  local sha="$1" dir="$2" marker="$2/.carbon-review-owner"
  check_session_path "$sha" "$dir"
  if [ -e "$dir" ] && [ ! -f "$marker" ]; then
    die "refusing to adopt existing unmarked review data: $dir"
  fi
  mkdir -p "$dir"
  if [ ! -e "$marker" ]; then
    (umask 077; set -o noclobber; session_marker "$sha" "$dir" > "$marker")
  fi
  assert_session "$sha" "$dir"
}

owned_containers() {
  local sha="$1" dir="$2" names name record id owner suffix
  assert_session "$sha" "$dir"
  docker info >/dev/null 2>&1 || die "Docker is unavailable; refusing teardown"
  names="$(docker ps -a --format '{{.Names}}')" || die "cannot list containers; refusing teardown"
  for suffix in a b; do
    name="$(project_name "$sha")-$suffix"
    if printf '%s\n' "$names" | grep -Fxq "$name"; then
      record="$(docker inspect --format '{{.Id}} {{ index .Config.Labels "carbonpanel.review.owner" }}' "$name")"
      id="${record%% *}"; owner="${record#* }"
      [[ "$id" =~ ^[0-9a-f]{64}$ ]] && [ "$owner" = "$dir" ] || die "refusing to modify unowned container: $name"
      printf '%s\n' "$id"
    fi
  done
}

ensure_worktree() {
  local sha="$1" dir="$2"
  if [ -e "$dir/src/.git" ]; then
    local existing
    existing="$(git -C "$dir/src" rev-parse HEAD 2>/dev/null || true)"
    [ "$existing" = "$sha" ] && return 0
    die "existing review checkout belongs to another revision; refusing to remove $dir/src"
  fi
  mkdir -p "$dir"
  git -C "$REPO_ROOT" worktree add --detach --force "$dir/src" "$sha" >/dev/null
}

image_exists() { docker image inspect "$1" >/dev/null 2>&1; }

build_image() {
  local sha="$1" dir="$2"
  local tag="carbon-panel:review-${sha:0:12}"
  if image_exists "$tag"; then
    log "image $tag already present"
    return 0
  fi
  log "building $tag (proto + frontend + backend; first run can take several minutes)"
  docker build \
    --build-arg APP_VERSION="review-${sha:0:12}" \
    -f "$dir/src/docker/Dockerfile.carbon-panel" \
    -t "$tag" \
    "$dir/src"
}

port_free() {
  ! ss -ltn 2>/dev/null | awk '{print $4}' | grep -qE "[:.]$1$"
}

write_compose() {
  local sha="$1" dir="$2" tag="carbon-panel:review-${1:0:12}" instances="$3"
  local project base escaped
  project="$(project_name "$sha")"
  base="$CACHE_ROOT/${sha:0:12}"
  escaped="${base//\\/\\\\}"
  escaped="${escaped//\"/\\\"}"

  {
    printf 'name: %s\n\nservices:\n' "$project"
    printf '  panel-a:\n'
    printf '    image: %s\n' "$tag"
    printf '    container_name: %s-a\n' "$project"
    printf '    labels:\n      carbonpanel.review.owner: "%s"\n' "$escaped"
    printf '    restart: unless-stopped\n'
    printf '    ports:\n      - "127.0.0.1:%s:8080"\n' "$BASE_PORT_A"
    printf '    volumes:\n'
    printf '      - /var/run/docker.sock:/var/run/docker.sock\n'
    printf '      - "%s/a/data:/app/data"\n' "$escaped"
    printf '      - "%s/a/backups:/app/backups"\n' "$escaped"
    printf '      - "%s/a/tmp:/app/tmp"\n' "$escaped"
    printf '    environment:\n'

    printf '      TZ: UTC\n'
    printf '    extra_hosts:\n      - "host.docker.internal:host-gateway"\n'

    if [ "$instances" = "2" ]; then
      printf '\n  panel-b:\n'
      printf '    image: %s\n' "$tag"
      printf '    container_name: %s-b\n' "$project"
      printf '    labels:\n      carbonpanel.review.owner: "%s"\n' "$escaped"
      printf '    restart: unless-stopped\n'
      printf '    ports:\n      - "127.0.0.1:%s:8080"\n' "$BASE_PORT_B"
      printf '    volumes:\n'
      printf '      - /var/run/docker.sock:/var/run/docker.sock\n'
      printf '      - "%s/b/data:/app/data"\n' "$escaped"
      printf '      - "%s/b/backups:/app/backups"\n' "$escaped"
      printf '      - "%s/b/tmp:/app/tmp"\n' "$escaped"
      printf '    environment:\n'

      printf '      TZ: UTC\n'
      printf '    extra_hosts:\n      - "host.docker.internal:host-gateway"\n'
    fi
  } > "$(compose_file "$dir")"
}

compose() {
  local sha="$1" dir="$2"; shift 2
  docker compose -f "$(compose_file "$dir")" -p "$(project_name "$sha")" "$@"
}

# Keep review health and credentials on the host's loopback even when
# the reviewer has a curl config file or a proxy in their environment.
loopback_curl() { curl --disable --noproxy '*' -fsS "$@"; }
healthy() { loopback_curl --max-time 3 -o /dev/null "http://127.0.0.1:$1/healthz" 2>/dev/null; }

wait_healthy() {
  local port="$1" deadline=$(( $(date +%s) + 240 ))
  while [ "$(date +%s)" -lt "$deadline" ]; do
    healthy "$port" && return 0
    sleep 2
  done
  return 1
}

bootstrap_admin() {
  local port="$1"
  local payload response
  payload="{\"username\":\"$ADMIN_USER\",\"email\":\"$ADMIN_EMAIL\",\"password\":\"$ADMIN_PASSWORD\"}"
  loopback_curl --max-time 10 -o /dev/null -H "Content-Type: application/json" --data "$payload" \
    "http://127.0.0.1:$port/carbonpanel.v1.AuthService/Register" 2>/dev/null || true
  # Registration may fail because the account already exists; prove login.
  response="$(loopback_curl --max-time 10 -H "Content-Type: application/json" \
    --data "{\"username\":\"$ADMIN_USER\",\"password\":\"$ADMIN_PASSWORD\"}" \
    "http://127.0.0.1:$port/carbonpanel.v1.AuthService/Login" 2>/dev/null || true)"
  printf '%s' "$response" | node -e 'let s="";process.stdin.on("data",d=>s+=d).on("end",()=>{try{if(!JSON.parse(s).token)throw Error()}catch(e){process.exitCode=1}})' ||
    die "admin bootstrap and login failed on :$port"
  log "admin $ADMIN_USER verified on :$port"
}

cmd_up() {
  local ref="HEAD" instances="2" build=1 recreate=""
  while [ $# -gt 0 ]; do
    case "$1" in
      --ref) ref="$2"; shift 2 ;;
      --instances) instances="$2"; shift 2 ;;
      --no-build) build=0; shift ;;
      --recreate) recreate="--force-recreate"; shift ;;
      *) die "unknown option: $1" ;;
    esac
  done
  [ "$instances" = "1" ] || [ "$instances" = "2" ] || die "--instances must be 1 or 2"

  need docker; need git; need node; need curl
  docker compose version >/dev/null 2>&1 || die "docker compose plugin required"
  docker info >/dev/null 2>&1 || die "Docker daemon not reachable inside WSL"

  local sha dir
  sha="$(resolve_ref "$ref")"
  dir="$(state_dir_for "$sha")"; init_session "$sha" "$dir"
  # Verify both names before compose can recreate either container.
  owned_containers "$sha" "$dir" >/dev/null

  port_free "$BASE_PORT_A" || die "port $BASE_PORT_A is already in use"
  if [ "$instances" = "2" ]; then
    port_free "$BASE_PORT_B" || die "port $BASE_PORT_B is already in use"
  fi

  ensure_worktree "$sha" "$dir"
  [ "$build" = "1" ] && build_image "$sha" "$dir"

  write_compose "$sha" "$dir" "$instances"
  echo "$sha" > "$CACHE_ROOT/current"

  log "starting $(project_name "$sha") from ${sha:0:12}"
  compose "$sha" "$dir" up -d $recreate

  local suffix container port
  for suffix in a b; do
    [ "$suffix" = "b" ] && [ "$instances" = "1" ] && continue
    container="$(project_name "$sha")-$suffix"
    port=$BASE_PORT_A; [ "$suffix" = "b" ] && port=$BASE_PORT_B
    if wait_healthy "$port"; then
      bootstrap_admin "$port"
    else
      die "$container did not become healthy; inspect: docker logs $container"
    fi
  done

  echo
  log "review instances ready:"
  printf '  A  http://localhost:%s   (container %s-a)\n' "$BASE_PORT_A" "$(project_name "$sha")"
  [ "$instances" = "2" ] && printf '  B  http://localhost:%s   (container %s-b)\n' "$BASE_PORT_B" "$(project_name "$sha")"
  printf '  login: %s / %s\n' "$ADMIN_USER" "$ADMIN_PASSWORD"
  printf '  data:  %s/{a,b}\n' "$dir"
  printf '  image: carbon-panel:review-%s\n' "${sha:0:12}"
}

cmd_status() {
  local sha dir container port health
  sha="$(current_sha)"; [ -n "$sha" ] || die "no review instance recorded; run: review.sh up"
  dir="$(state_dir_for "$sha")"
  printf 'ref      %s\n' "$sha"
  printf 'state    %s\n' "$dir"
  printf 'image    carbon-panel:review-%s\n\n' "${sha:0:12}"
  printf '%-4s %-38s %-10s %s\n' "inst" "url" "health" "container"
  for suffix in a b; do
    container="$(project_name "$sha")-$suffix"
    docker inspect "$container" >/dev/null 2>&1 || continue
    port=$BASE_PORT_A; [ "$suffix" = "b" ] && port=$BASE_PORT_B
    health="$(docker inspect --format '{{.State.Status}}' "$container")"
    if [ "$health" = "running" ]; then
      if healthy "$port"; then health="healthy"; else health="unhealthy"; fi
    fi
    printf '%-4s %-38s %-10s %s\n' "$suffix" "http://localhost:$port" "$health" "$container"
  done
  printf '\nlogin    %s / %s\n' "$ADMIN_USER" "$ADMIN_PASSWORD"
}

cmd_logs() {
  local which="${1:-a}" sha dir
  [ "$which" = "a" ] || [ "$which" = "b" ] || die "logs <a|b>"
  sha="$(current_sha)"; [ -n "$sha" ] || die "no review instance recorded"
  dir="$(state_dir_for "$sha")"
  docker logs -f --tail=200 "$(project_name "$sha")-$which"
}

cmd_down() {
  local sha dir
  [ "$#" -eq 0 ] || die "down preserves data; use the separately named reset command"
  sha="$(current_sha)"; [ -n "$sha" ] || die "no review instance recorded"
  dir="$(state_dir_for "$sha")"
  local names name
  names="$(owned_containers "$sha" "$dir")"
  while IFS= read -r name; do
    [ -z "$name" ] || docker rm -f "$name" >/dev/null
  done <<< "$names"
  log "instances stopped; data kept at $dir"
}

cmd_reset() {
  local sha dir suffix target
  sha="$(current_sha)"; [ -n "$sha" ] || die "no review instance recorded"
  dir="$(state_dir_for "$sha")"; assert_session "$sha" "$dir"
  # Validate every target before stopping/removing anything. Never follow a
  # substituted instance symlink into another session or an operator directory.
  for suffix in a b; do
    target="$dir/$suffix"
    [ ! -L "$target" ] && [ "$(realpath -m "$target")" = "$dir/$suffix" ] || die "invalid reset data path"
  done
  cmd_down
  assert_session "$sha" "$dir"
  for suffix in a b; do
    target="$dir/$suffix"
    [ ! -L "$target" ] && [ "$(realpath -m "$target")" = "$dir/$suffix" ] || die "reset path changed"
    rm -rf -- "$target"
  done
  log "owned instance data reset; source checkout preserved at $dir/src"
}

cmd_urls() {
  local sha
  sha="$(current_sha)"; [ -n "$sha" ] || die "no review instance recorded"
  echo "http://localhost:$BASE_PORT_A"
  docker inspect "$(project_name "$sha")-b" >/dev/null 2>&1 && echo "http://localhost:$BASE_PORT_B"
}

command="${1:-}"; shift || true
case "$command" in
  up) cmd_up "$@" ;;
  status) cmd_status ;;
  logs) cmd_logs "$@" ;;
  down) cmd_down "$@" ;;
  reset) cmd_reset ;;
  urls) cmd_urls ;;
  ""|-h|--help|help) usage ;;
  *) usage; exit 2 ;;
esac
