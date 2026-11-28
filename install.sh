#!/bin/sh
# Install the Watchools Worker from a GitHub release: a launchd user agent on
# macOS, a systemd service on Linux. Running it again upgrades in place.
#
#   curl -fsSL https://watchools.com/worker/install.sh | sh
#   curl -fsSL https://watchools.com/worker/install.sh | sh -s -- --root /mnt/movies --root /mnt/tv
#
# Everything runs from main() on the last line, so a truncated download runs nothing.
set -eu

repo_url="https://github.com/Watchools/worker"
default_cloud="https://api.watchools.com/api/v1"
label="com.watchools.worker"
service="watchools-worker"
port="8737"
# The launchd agent's PATH, where it looks up ffprobe and cloudflared.
agent_path="/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin"
nl='
'

usage() {
  cat <<EOF
usage: sh install.sh [options]
       curl -fsSL https://watchools.com/worker/install.sh | sh -s -- [options]

Installs the Watchools Worker as a launchd agent (macOS) or a systemd service
(Linux). Running it again upgrades in place.

  --cloud <url>     Watchools API (default ${default_cloud}, env WATCHOOLS_CLOUD;
                    an upgrade keeps the installed one)
  --root <dir>      media folder the worker may index, repeatable (an upgrade
                    keeps the installed ones; default ~/Movies on macOS,
                    /srv/media on Linux)
  --version <tag>   release to install (default latest)
  --binary <path>   install this file instead of downloading a release
  --dry-run         print every step and change nothing
  --uninstall       remove the service and the binary, keep the state
  --purge           with --uninstall, delete the state (pairing, index) too
  --yes             do not ask before changing anything (env WATCHOOLS_NONINTERACTIVE=1)
  -h, --help        print this help
EOF
}

say() {
  printf '%s\n' "$*"
}

warn() {
  printf 'warning: %s\n' "$*" >&2
}

# Report a finished step; a dry run finished nothing.
report() {
  if [ "$dry_run" -eq 0 ]; then
    say "$*"
  fi
}

die() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

# Print the command under --dry-run, run it otherwise.
run() {
  if [ "$dry_run" -eq 1 ]; then
    say "+ $*"
    return 0
  fi

  "$@"
}

as_root() {
  if [ -n "$sudo" ]; then
    run sudo "$@"
  else
    run "$@"
  fi
}

# put_file <dest> <mode> <user|root> writes stdin to dest.
put_file() {
  if [ "$dry_run" -eq 1 ]; then
    say "+ write $1 (mode $2):"
    sed 's/^/    /'
    return 0
  fi

  cat >"${tmp_dir}/put"

  if [ "$3" = root ]; then
    as_root install -m "$2" "${tmp_dir}/put" "$1"
  else
    install -m "$2" "${tmp_dir}/put" "$1"
  fi
}

parse_args() {
  # Empty until settled: a flag or the env, then the installed value, then the default.
  cloud="${WATCHOOLS_CLOUD:-}"
  raw_roots=""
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
      --cloud | --root | --version | --binary)
        [ "$#" -ge 2 ] && [ -n "$2" ] || die "$1 needs a value"
        ;;
    esac

    case "$1" in
      --cloud)
        cloud="$2"
        shift 2
        ;;
      --root)
        case "$2" in
          *"$nl"*) die "a newline in --root is not supported" ;;
        esac
        raw_roots="${raw_roots}${2}${nl}"
        shift 2
        ;;
      --version)
        version="$2"
        shift 2
        ;;
      --binary)
        binary="$2"
        shift 2
        ;;
      --dry-run)
        dry_run=1
        shift
        ;;
      --uninstall)
        uninstall=1
        shift
        ;;
      --purge)
        purge=1
        shift
        ;;
      --yes | -y)
        assume_yes=1
        shift
        ;;
      -h | --help)
        usage
        exit 0
        ;;
      *)
        usage >&2
        die "unknown argument: $1"
        ;;
    esac
  done

  case "$version" in
    *[!A-Za-z0-9._-]*) die "not a release tag: $version" ;;
  esac

  if [ "$purge" -eq 1 ] && [ "$uninstall" -eq 0 ]; then
    die "--purge only goes with --uninstall"
  fi
}

detect_platform() {
  dp_system="$(uname -s)"
  dp_machine="$(uname -m)"

  case "$dp_system" in
    Darwin) os="darwin" ;;
    Linux) os="linux" ;;
    *)
      die "no installer for ${dp_system}; on Windows download" \
        "watchools-worker-windows-amd64.exe from ${repo_url}/releases/latest"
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

set_paths() {
  if [ "$os" = darwin ]; then
    state_dir="${HOME}/.watchools-worker"
    bin_dir="${state_dir}/bin"
    bin_path="${bin_dir}/watchools-worker"
    log_file="${HOME}/Library/Logs/watchools-worker.log"
    plist="${HOME}/Library/LaunchAgents/${label}.plist"
    domain="gui/$(id -u)"
    # For tests only: the plist the installed settings are read back from, never the one written.
    installed_plist="${WATCHOOLS_INSTALL_PLIST:-$plist}"
    return 0
  fi

  state_dir="/var/lib/watchools-worker"
  bin_path="/usr/local/bin/watchools-worker"
  env_file="/etc/watchools-worker.env"
  # For tests only: the env file the installed settings are read back from, never the one written.
  installed_env_file="${WATCHOOLS_INSTALL_ENV_FILE:-$env_file}"
  unit_path="/etc/systemd/system/${service}.service"
  dropin_dir="/etc/systemd/system/${service}.service.d"
}

# A launchd user agent lives in the login session: without one, bootstrap fails
# after the old agent is already gone, so stop before anything changes.
require_gui_session() {
  if launchctl print "$domain" >/dev/null 2>&1; then
    return 0
  fi

  rg_message="no GUI login session for $(id -un): the worker is a launchd user agent and runs only while you are"
  rg_message="${rg_message} logged in. Log in on the Mac's screen first (or turn on automatic login for a headless Mac),"
  rg_message="${rg_message} then run this again"

  if [ "$dry_run" -eq 1 ]; then
    warn "$rg_message"
    return 0
  fi

  die "$rg_message"
}

# ks_cloud and ks_roots from the installed agent's ProgramArguments: the value after each --cloud and --root.
read_darwin_settings() {
  [ -f "$installed_plist" ] || return 0

  rp_index=0
  rp_flag=""

  while rp_arg="$(/usr/libexec/PlistBuddy -c "Print :ProgramArguments:${rp_index}" "$installed_plist" 2>/dev/null)"; do
    case "$rp_flag" in
      --cloud) ks_cloud="$rp_arg" ;;
      --root) ks_roots="${ks_roots}${rp_arg}${nl}" ;;
    esac

    # A flag's value is never read as a flag itself.
    case "$rp_flag" in
      --cloud | --root) rp_flag="" ;;
      *) rp_flag="$rp_arg" ;;
    esac

    rp_index=$((rp_index + 1))
  done
}

unquote() {
  case "$1" in
    \"*\") uq_value="${1#\"}" && printf '%s\n' "${uq_value%\"}" ;;
    \'*\') uq_value="${1#\'}" && printf '%s\n' "${uq_value%\'}" ;;
    *) printf '%s\n' "$1" ;;
  esac
}

# ks_cloud and ks_roots from the installed env file; env_text keeps the whole
# file so the lines this script does not own survive the rewrite.
read_linux_settings() {
  [ -e "$installed_env_file" ] || return 0

  if [ -r "$installed_env_file" ]; then
    env_text="$(cat "$installed_env_file")"
  else
    env_text="$($sudo cat "$installed_env_file")" || die "cannot read ${installed_env_file}"
  fi

  while IFS= read -r re_line; do
    case "$re_line" in
      WATCHOOLS_CLOUD=*)
        ks_cloud="$(unquote "${re_line#WATCHOOLS_CLOUD=}")"
        ;;
      WATCHOOLS_WORKER_ROOTS=*)
        re_joined="$(unquote "${re_line#WATCHOOLS_WORKER_ROOTS=}")"
        ks_roots="$(printf '%s\n' "$re_joined" | tr ':' '\n')${nl}"
        ;;
    esac
  done <<EOF
$env_text
EOF
}

# An upgrade keeps the cloud and roots the installed service runs with unless
# this run names them; a fresh install takes the defaults.
settle_settings() {
  ks_cloud=""
  ks_roots=""
  "read_${os}_settings"

  if [ -z "$cloud" ] && [ -n "$ks_cloud" ]; then
    cloud="$ks_cloud"
    say "Keeping the installed cloud: ${cloud}"
  fi

  if [ -z "$raw_roots" ] && [ -n "$ks_roots" ]; then
    raw_roots="$ks_roots"

    while IFS= read -r ss_dir; do
      [ -n "$ss_dir" ] || continue
      say "Keeping the installed root: ${ss_dir}"
    done <<EOF
$raw_roots
EOF
  fi

  cloud="${cloud:-$default_cloud}"

  case "$cloud" in
    http://* | https://*) ;;
    *) die "--cloud must be an http(s) URL: $cloud" ;;
  esac
}

# The system service needs root; sudo stands in when this shell is not root.
find_root() {
  sudo=""

  if [ "$(id -u)" -eq 0 ]; then
    return 0
  fi

  if command -v sudo >/dev/null 2>&1; then
    sudo="sudo"
    return 0
  fi

  if [ "$dry_run" -eq 1 ]; then
    warn "not root and no sudo; the real run needs one of them"
    sudo="sudo"
    return 0
  fi

  die "installing the system service needs root: run this as root, or install sudo"
}

has_systemd() {
  [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1
}

# absolute_root <dir> prints dir as an absolute path, symlink-free when it exists.
absolute_root() {
  ar_dir="$1"
  ar_tilde="~"

  case "$ar_dir" in
    "$ar_tilde") ar_dir="$HOME" ;;
    "$ar_tilde"/*) ar_dir="${HOME}/${ar_dir#"$ar_tilde"/}" ;;
  esac

  if [ -d "$ar_dir" ]; then
    (cd "$ar_dir" && pwd -P)
    return 0
  fi

  case "$ar_dir" in
    /*) printf '%s\n' "$ar_dir" ;;
    *) printf '%s\n' "${PWD}/${ar_dir}" ;;
  esac
}

# Resolve the roots into the newline-separated $roots. Only the default root is
# created when missing: a named root that is absent may be an unmounted share,
# which the worker skips until it appears.
resolve_roots() {
  create_roots=0

  if [ -z "$raw_roots" ]; then
    create_roots=1

    if [ "$os" = darwin ]; then
      raw_roots="${HOME}/Movies${nl}"
    else
      raw_roots="/srv/media${nl}"
    fi
  fi

  roots=""
  joined=""

  while IFS= read -r rr_raw; do
    [ -n "$rr_raw" ] || continue
    rr_dir="$(absolute_root "$rr_raw")"

    # The env file and the unit file would mangle these.
    if [ "$os" = linux ]; then
      case "$rr_dir" in
        *[\":%\\]*) die "unsupported character in root (one of \" : % \\): $rr_dir" ;;
      esac
    fi

    if [ ! -d "$rr_dir" ] && [ "$create_roots" -eq 0 ]; then
      warn "${rr_dir} is not a directory yet; the worker indexes it once it is"
    fi

    roots="${roots}${rr_dir}${nl}"
    joined="${joined:+${joined}:}${rr_dir}"
  done <<EOF
$raw_roots
EOF
}

release_url() {
  if [ "$version" = latest ]; then
    printf '%s/releases/latest/download/%s\n' "$repo_url" "$1"
  else
    printf '%s/releases/download/%s/%s\n' "$repo_url" "$version" "$1"
  fi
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

# Set $source_binary: the --binary file, or the release asset after its checksum matched.
obtain_binary() {
  if [ -n "$binary" ]; then
    [ -f "$binary" ] || die "not a file: $binary"
    source_binary="$binary"
    return 0
  fi

  ob_url="$(release_url "$asset")"
  ob_sums_url="$(release_url checksums.txt)"
  source_binary="${tmp_dir:-<tmp>}/${asset}"

  if [ "$dry_run" -eq 1 ]; then
    say "+ download ${ob_url}"
    say "+ download ${ob_sums_url}"
    say "+ verify the sha256 of ${asset} against checksums.txt"
    return 0
  fi

  say "Downloading ${ob_url}"
  fetch "$ob_url" "$source_binary"
  fetch "$ob_sums_url" "${tmp_dir}/checksums.txt"

  ob_want="$(awk -v name="$asset" '$2 == name || $2 == "*" name { print $1; exit }' "${tmp_dir}/checksums.txt")"
  [ -n "$ob_want" ] || die "checksums.txt of the release does not list ${asset}"

  ob_got="$(sha256_of "$source_binary")"
  [ "$ob_got" = "$ob_want" ] || die "checksum mismatch for ${asset}: expected ${ob_want}, got ${ob_got}"
}

xml_escape() {
  printf '%s' "$1" | sed -e 's/&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g' -e 's/"/\&quot;/g' -e "s/'/\&apos;/g"
}

render_plist() {
  cat <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>${label}</string>
	<key>ProgramArguments</key>
	<array>
		<string>$(xml_escape "$bin_path")</string>
		<string>run</string>
		<string>--cloud</string>
		<string>$(xml_escape "$cloud")</string>
EOF

  while IFS= read -r rp_dir; do
    [ -n "$rp_dir" ] || continue
    printf '\t\t<string>--root</string>\n\t\t<string>%s</string>\n' "$(xml_escape "$rp_dir")"
  done <<EOF
$roots
EOF

  cat <<EOF
		<string>--state</string>
		<string>$(xml_escape "$state_dir")</string>
	</array>
	<key>EnvironmentVariables</key>
	<dict>
		<key>PATH</key>
		<string>${agent_path}</string>
	</dict>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>StandardOutPath</key>
	<string>$(xml_escape "$log_file")</string>
	<key>StandardErrorPath</key>
	<string>$(xml_escape "$log_file")</string>
</dict>
</plist>
EOF
}

# The two keys this script owns, then every other line of the installed file
# (a WATCHOOLS_WORKER_TUNNEL_TOKEN, say) as it was.
render_env() {
  printf 'WATCHOOLS_CLOUD=%s\n' "$cloud"
  printf 'WATCHOOLS_WORKER_ROOTS="%s"\n' "$joined"

  [ -n "$env_text" ] || return 0
  printf '%s\n' "$env_text" | grep -v -e '^WATCHOOLS_CLOUD=' -e '^WATCHOOLS_WORKER_ROOTS=' || true
}

render_unit() {
  cat <<EOF
[Unit]
Description=Watchools Worker
Wants=network-online.target
After=network-online.target

[Service]
Type=simple
User=${service}
Group=${service}
# WATCHOOLS_CLOUD and WATCHOOLS_WORKER_ROOTS (":" separated) come from this file,
# written by install.sh; the worker reads both itself.
EnvironmentFile=${env_file}
StateDirectory=${service}
ExecStart=${bin_path} run --state ${state_dir}
Restart=on-failure
RestartSec=5

NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=read-only
PrivateTmp=true
# ReadOnlyPaths for the media roots is in ${service}.service.d/roots.conf.

[Install]
WantedBy=multi-user.target
EOF
}

# "-" lets the unit start while a root (an unmounted share) is missing.
render_dropin() {
  say "[Service]"

  while IFS= read -r rd_dir; do
    [ -n "$rd_dir" ] || continue
    printf 'ReadOnlyPaths="-%s"\n' "$rd_dir"
  done <<EOF
$roots
EOF
}

create_default_roots() {
  [ "$create_roots" -eq 1 ] || return 0

  while IFS= read -r cd_dir; do
    if [ -z "$cd_dir" ] || [ -d "$cd_dir" ]; then
      continue
    fi

    if [ "$os" = darwin ]; then
      run mkdir -p "$cd_dir"
    else
      as_root mkdir -p "$cd_dir"
    fi
  done <<EOF
$roots
EOF
}

# warn_missing_tool <command> <what is lost> <how to install>
warn_missing_tool() {
  if [ "$os" = darwin ]; then
    if (PATH="$agent_path" && command -v "$1") >/dev/null 2>&1; then
      return 0
    fi
  elif command -v "$1" >/dev/null 2>&1; then
    return 0
  fi

  warn "$1 not found, $2 ($3)"
}

# Stop the agent when loaded, then wait until launchd lets go of the label:
# a bootstrap before that fails with an I/O error.
stop_agent() {
  if [ "$dry_run" -eq 1 ]; then
    say "+ launchctl bootout ${domain}/${label}"
    return 0
  fi

  launchctl bootout "${domain}/${label}" 2>/dev/null || true

  sa_tries=0
  while [ "$sa_tries" -lt 50 ] && launchctl print "${domain}/${label}" >/dev/null 2>&1; do
    sleep 0.2
    sa_tries=$((sa_tries + 1))
  done
}

install_darwin() {
  warn_missing_tool ffprobe "files are indexed without codec details" "brew install ffmpeg"
  warn_missing_tool cloudflared "the worker serves the LAN only" "brew install cloudflared"

  create_default_roots

  # 1. Stop the old agent before its binary is replaced.
  stop_agent

  # 2. Replace the binary atomically and write the agent.
  run mkdir -p "$bin_dir" "$(dirname "$log_file")" "$(dirname "$plist")"
  run install -m 0755 "$source_binary" "${bin_path}.new"
  run mv -f "${bin_path}.new" "$bin_path"
  render_plist | put_file "$plist" 0644 user
  run plutil -lint -s "$plist"

  # 3. Start it.
  run launchctl bootstrap "$domain" "$plist"

  report "Installed ${label}; log: ${log_file}"
}

# The service account indexes nothing it cannot list; a dry run has no account to ask.
warn_unreadable_roots() {
  [ "$dry_run" -eq 0 ] || return 0

  while IFS= read -r wu_dir; do
    if [ -z "$wu_dir" ] || [ ! -d "$wu_dir" ] || service_can_read "$wu_dir"; then
      continue
    fi

    warn "${service} cannot read ${wu_dir}: chmod o+rx it (and its parents), or give it a group ${service} is in"
  done <<EOF
$roots
EOF
}

service_can_read() {
  as_service test -r "$1" && as_service test -x "$1"
}

# Run a check as the service account. Root without sudo has runuser; with
# neither there is no way to ask, so the check passes.
as_service() {
  if command -v sudo >/dev/null 2>&1; then
    sudo -u "$service" "$@"
  elif command -v runuser >/dev/null 2>&1; then
    runuser -u "$service" -- "$@"
  fi
}

install_linux() {
  warn_missing_tool ffprobe "files are indexed without codec details" "apt install ffmpeg"
  warn_missing_tool cloudflared "the worker serves the LAN only" "see developers.cloudflare.com"

  create_default_roots

  if ! has_systemd; then
    as_root install -m 0755 "$source_binary" "${bin_path}.new"
    as_root mv -f "${bin_path}.new" "$bin_path"
    print_manual_run
    return 0
  fi

  # 1. Stop the running service before its binary is replaced.
  if systemctl is-active --quiet "$service"; then
    as_root systemctl stop "$service"
  fi

  # 2. Service account, then the binary replaced atomically.
  if ! id -u "$service" >/dev/null 2>&1; then
    as_root useradd --system --user-group --no-create-home --shell /usr/sbin/nologin "$service"
  elif ! getent group "$service" >/dev/null 2>&1; then
    # An account made without its own group: the unit's Group= needs one.
    as_root groupadd --system "$service"
    as_root usermod -g "$service" "$service"
  fi
  warn_unreadable_roots
  as_root install -m 0755 "$source_binary" "${bin_path}.new"
  as_root mv -f "${bin_path}.new" "$bin_path"

  # 3. Configuration: the env file carries cloud and roots, the drop-in keeps site paths out of the unit.
  # 0600: the file may also hold the owner's own tunnel token; systemd reads it as root.
  render_env | put_file "$env_file" 0600 root
  render_unit | put_file "$unit_path" 0644 root
  as_root mkdir -p "$dropin_dir"
  render_dropin | put_file "${dropin_dir}/roots.conf" 0644 root

  # 4. Start it.
  as_root systemctl daemon-reload
  as_root systemctl enable --now "$service"

  report "Installed ${service}; log: journalctl -u ${service}"
}

shell_quote() {
  printf "'%s'" "$(printf '%s' "$1" | sed "s/'/'\\\\''/g")"
}

print_manual_run() {
  pm_line="${bin_path} run --cloud $(shell_quote "$cloud")"

  while IFS= read -r pm_dir; do
    [ -n "$pm_dir" ] || continue
    pm_line="${pm_line} --root $(shell_quote "$pm_dir")"
  done <<EOF
$roots
EOF

  say "No systemd here, so nothing starts the worker. Run it by hand or from your init system:"
  say "  ${pm_line}"
}

uninstall_darwin() {
  stop_agent
  run rm -f "$plist"
  run rm -rf "$bin_dir"

  if [ "$purge" -eq 1 ]; then
    run rm -rf "$state_dir"
    report "Removed ${label} and ${state_dir}"
  else
    report "Removed ${label}; kept ${state_dir} (--purge deletes it)"
  fi
}

uninstall_linux() {
  if has_systemd; then
    if [ -f "$unit_path" ]; then
      as_root systemctl disable --now "$service"
    fi
    as_root rm -f "$unit_path"
    as_root rm -rf "$dropin_dir"
    as_root systemctl daemon-reload
  fi
  as_root rm -f "$env_file" "$bin_path"

  if [ "$purge" -eq 1 ]; then
    as_root rm -rf "$state_dir"
    if id -u "$service" >/dev/null 2>&1; then
      as_root userdel "$service"
    fi
    report "Removed ${service}, ${state_dir} and its account"
  else
    report "Removed ${service}; kept ${state_dir} (--purge deletes it)"
  fi
}

# Ask on the terminal: under curl | sh the script itself is stdin.
confirm() {
  if [ "$dry_run" -eq 1 ] || [ "$assume_yes" -eq 1 ]; then
    return 0
  fi

  if ! (: </dev/tty) 2>/dev/null; then
    die "no terminal to ask on; pass --yes or set WATCHOOLS_NONINTERACTIVE=1"
  fi

  printf '%s [Y/n] ' "$1" >/dev/tty
  cf_answer=""
  read -r cf_answer </dev/tty || true

  case "$cf_answer" in
    n* | N*) die "cancelled" ;;
  esac
}

lan_address() {
  if [ "$os" = darwin ]; then
    ipconfig getifaddr en0 2>/dev/null || ipconfig getifaddr en1 2>/dev/null || true
    return 0
  fi

  la_ip="$(hostname -I 2>/dev/null | awk '{ print $1 }')"

  if [ -z "$la_ip" ] && command -v ip >/dev/null 2>&1; then
    la_ip="$(ip route get 1 2>/dev/null | awk '{ for (i = 1; i < NF; i++) if ($i == "src") { print $(i + 1); exit } }')"
  fi

  printf '%s\n' "$la_ip"
}

print_summary() {
  if [ -n "$binary" ]; then
    say "Watchools Worker from ${binary}"
  else
    say "Watchools Worker ${version} (${asset})"
  fi

  say "  cloud: ${cloud}"

  while IFS= read -r ps_dir; do
    [ -n "$ps_dir" ] || continue
    say "  root:  ${ps_dir}"
  done <<EOF
$roots
EOF
}

cleanup() {
  if [ -n "$tmp_dir" ]; then
    rm -rf "$tmp_dir"
  fi
}

main() {
  tmp_dir=""
  env_text=""
  parse_args "$@"
  detect_platform
  set_paths

  if [ "$os" = linux ]; then
    find_root
  fi

  if [ "$dry_run" -eq 1 ]; then
    say "Dry run: every step is printed and nothing changes."
  fi

  if [ "$uninstall" -eq 1 ]; then
    confirm "Remove the Watchools Worker?"
    "uninstall_${os}"
    return 0
  fi

  # 1. Settle every input before anything changes.
  if [ "$os" = darwin ]; then
    require_gui_session
  fi
  settle_settings
  resolve_roots
  print_summary
  confirm "Install it?"

  # 2. Fetch and verify the binary in a directory removed on any exit.
  if [ "$dry_run" -eq 0 ]; then
    trap cleanup EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
    tmp_dir="$(mktemp -d)"
  fi
  obtain_binary

  # 3. Install the service and start it.
  "install_${os}"

  fi_ip="$(lan_address)"
  say ""
  say "Status page: http://${fi_ip:-localhost}:${port}/"
  say "Open Watchools > Add source > Watchools Server to pair it"
}

main "$@"
