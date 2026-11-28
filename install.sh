#!/bin/sh
# Download the Watchools Worker for this machine from a GitHub release, verify
# its sha256 and hand over to `watchools-worker install`, which copies itself
# into place and writes the service. Running it again upgrades in place.
#
#   curl -fsSL https://watchools.com/worker/install.sh | sh
#   curl -fsSL https://watchools.com/worker/install.sh | sh -s -- --root /mnt/movies --root /mnt/tv
#
# Everything runs from main() on the last line, so a truncated download runs nothing.
set -eu

repo="Watchools/worker"
repo_url="https://github.com/${repo}"

usage() {
  cat <<EOF
usage: sh install.sh [options]
       curl -fsSL https://watchools.com/worker/install.sh | sh -s -- [options]

Downloads the Watchools Worker release for this machine, checks it against the
release's checksums.txt and runs its install command: a launchd agent on macOS,
a systemd service on Linux. Running it again upgrades in place.

  --version <tag>   release to download (default latest)
  --binary <path>   use this file instead of downloading a release
  --dry-run         print the install plan and change nothing
  --yes             do not ask before changing anything (env WATCHOOLS_NONINTERACTIVE=1)
  --uninstall       remove the service and the binary, keep the state
  --purge           with --uninstall, delete the state (pairing, index) too
  -h, --help        print this help

Every other option goes to \`watchools-worker install\`:

  --root <dir>      media folder the worker may index, repeatable (an upgrade
                    keeps the installed ones)
  --cloud <url>     Watchools API (an upgrade keeps the installed one)
  --name <name>     name shown in the app
EOF
}

say() {
  printf '%s\n' "$*"
}

die() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

# Read the options this script owns; every other one is left for the binary.
parse_args() {
  version="latest"
  binary=""
  dry_run=0
  uninstall=0
  purge=0
  assume_yes=0

  if [ -n "${WATCHOOLS_NONINTERACTIVE:-}" ]; then
    assume_yes=1
  fi

  while [ "$#" -gt 0 ]; do
    case "$1" in
      --version | --binary)
        [ "$#" -ge 2 ] && [ -n "$2" ] || die "$1 needs a value"
        ;;
    esac

    case "$1" in
      --version)
        version="$2"
        shift 2
        ;;
      --binary)
        binary="$2"
        shift 2
        ;;
      --dry-run) dry_run=1 && shift ;;
      --uninstall) uninstall=1 && shift ;;
      --purge) purge=1 && shift ;;
      --yes | -y) assume_yes=1 && shift ;;
      -h | --help)
        usage
        exit 0
        ;;
      *) shift ;;
    esac
  done

  check_tag "$version"

  if [ "$purge" -eq 1 ] && [ "$uninstall" -eq 0 ]; then
    die "--purge only goes with --uninstall"
  fi
}

check_tag() {
  case "$1" in
    "" | *[!A-Za-z0-9._-]*) die "not a release tag: $1" ;;
  esac
}

detect_platform() {
  dp_system="$(uname -s)"
  dp_machine="$(uname -m)"

  case "$dp_system" in
    Darwin) os="darwin" ;;
    Linux) os="linux" ;;
    *)
      die "no installer for ${dp_system}; on Windows run" \
        "irm https://watchools.com/worker/install.ps1 | iex in an Administrator PowerShell"
      ;;
  esac

  case "$dp_machine" in
    x86_64 | amd64) arch="amd64" ;;
    arm64 | aarch64) arch="arm64" ;;
    armv7l | armv8l) arch="armv7" ;;
    *) die "no release build for ${dp_system} ${dp_machine}" ;;
  esac

  # A shell under Rosetta reports x86_64 on Apple silicon; the native build is the right one.
  if [ "$os" = darwin ] && [ "$arch" = amd64 ] && [ "$(sysctl -n hw.optional.arm64 2>/dev/null || true)" = 1 ]; then
    arch="arm64"
  fi

  # A 64-bit kernel under a 32-bit userland (32-bit Raspberry Pi OS) reports aarch64 and cannot run arm64 binaries.
  if [ "$os" = linux ] && [ "$arch" = arm64 ] && [ "$(getconf LONG_BIT 2>/dev/null || true)" = 32 ]; then
    arch="armv7"
  fi

  asset="watchools-worker-${os}-${arch}"
}

fetch() {
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL -o "$2" "$1"
  elif command -v wget >/dev/null 2>&1; then
    wget -q -O "$2" "$1"
  else
    die "curl or wget is needed to download the worker"
  fi
}

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{ print $1 }'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{ print $1 }'
  else
    die "sha256sum or shasum is needed to verify the download"
  fi
}

# Pin "latest" to one tag, so the binary and checksums.txt come from the same release.
resolve_tag() {
  [ "$version" = latest ] || return 0

  fetch "https://api.github.com/repos/${repo}/releases/latest" "${tmp_dir}/release.json"
  version="$(sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "${tmp_dir}/release.json" | head -n 1)"
  [ -n "$version" ] || die "the latest release of ${repo} names no tag"
  check_tag "$version"
}

# Set $worker: the --binary file, or the release asset after its checksum matched.
obtain_binary() {
  if [ -n "$binary" ]; then
    [ -f "$binary" ] || die "not a file: $binary"
    worker="$binary"
    return 0
  fi

  resolve_tag
  ob_base="${repo_url}/releases/download/${version}"
  worker="${tmp_dir}/watchools-worker"

  say "Downloading ${ob_base}/${asset}"
  fetch "${ob_base}/${asset}" "$worker"
  fetch "${ob_base}/checksums.txt" "${tmp_dir}/checksums.txt"

  ob_want="$(awk -v name="$asset" '$2 == name || $2 == "*" name { print $1; exit }' "${tmp_dir}/checksums.txt")"
  [ -n "$ob_want" ] || die "checksums.txt of ${version} does not list ${asset}"

  ob_got="$(sha256_of "$worker")"
  [ "$ob_got" = "$ob_want" ] || die "checksum mismatch for ${asset}: expected ${ob_want}, got ${ob_got}"

  chmod 0755 "$worker"
}

# The Linux service needs root, which the binary checks; sudo stands in when this shell is not root.
# A dry run of a fresh install needs none, but one over an installed worker reads the 0600 env file.
set_privilege() {
  sudo=""

  if [ "$os" != linux ] || [ "$(id -u)" -eq 0 ]; then
    return 0
  fi

  if [ "$dry_run" -eq 1 ] && [ ! -e /etc/watchools-worker.env ]; then
    return 0
  fi

  command -v sudo >/dev/null 2>&1 || die "installing the system service needs root: run this as root, or install sudo"
  sudo="sudo"
}

# run_worker <script options>: run the verb with every option this script does
# not own. Under curl | sh stdin is the script, so the binary asks on the terminal.
run_worker() {
  rw_count="$#"

  while [ "$rw_count" -gt 0 ]; do
    case "$1" in
      --version | --binary) shift 2 && rw_count=$((rw_count - 2)) ;;
      --dry-run | --uninstall | --purge | --yes | -y) shift && rw_count=$((rw_count - 1)) ;;
      *)
        set -- "$@" "$1"
        shift
        rw_count=$((rw_count - 1))
        ;;
    esac
  done

  if [ "$uninstall" -eq 1 ]; then
    set -- uninstall "$@"
    [ "$purge" -eq 0 ] || set -- "$@" --purge
  else
    set -- install "$@"
    [ "$dry_run" -eq 0 ] || set -- "$@" --dry-run
  fi

  [ "$assume_yes" -eq 0 ] || set -- "$@" --yes

  if [ "$uninstall" -eq 1 ] && [ "$dry_run" -eq 1 ]; then
    say "Dry run: would run ${sudo:+sudo }watchools-worker $*"
    return 0
  fi

  if (: </dev/tty) 2>/dev/null; then
    $sudo "$worker" "$@" </dev/tty
  elif [ "$assume_yes" -eq 1 ] || [ "$dry_run" -eq 1 ]; then
    $sudo "$worker" "$@" </dev/null
  else
    die "no terminal to ask on; pass --yes or set WATCHOOLS_NONINTERACTIVE=1"
  fi
}

cleanup() {
  rm -rf "$tmp_dir"
}

main() {
  parse_args "$@"
  detect_platform
  set_privilege

  # 1. The download lives in a directory removed on any exit, so the binary runs as a child, not via exec.
  tmp_dir="$(mktemp -d)"
  trap cleanup EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM

  # 2. An uninstall dry run has nothing to verify, so it downloads nothing.
  if [ "$uninstall" -eq 0 ] || [ "$dry_run" -eq 0 ]; then
    obtain_binary
  fi

  # 3. The binary prints the plan, asks, copies itself into place and starts the service.
  run_worker "$@"
}

main "$@"
