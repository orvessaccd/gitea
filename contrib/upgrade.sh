#!/usr/bin/env bash
# Back up and upgrade a Linux installation from this fork's own release directory.
# Serve version.json (latest.version) and <version>/gitea-<version>-<arch>.xz
# with adjacent .sha256 and .asc files. Use a keyring with only trusted release keys.
#   export GITEA_RELEASE_BASE_URL=https://releases.example.org/gitea
#   export GITEA_RELEASE_KEYRING=/etc/gitea/release-keys.gpg
#   upgrade.sh -v 28.1.0   # omit -v to read version.json using jq
set -euo pipefail

while (( $# )); do
  case "$1" in
    -v | --version ) giteaversion="${2:?Missing version}"; shift 2 ;;
    -y | --yes ) no_confirm="yes"; shift ;;
    --ignore-gpg ) echo "Signature verification is required. Set GITEA_RELEASE_KEYRING to a trusted local keyring." >&2; exit 1 ;;
    -- ) break ;;
    * ) echo "Usage: upgrade.sh [-v <version>] [-y]" >&2; exit 1 ;;
  esac
done

release_url="${GITEA_RELEASE_BASE_URL:-}"
if [[ ! "$release_url" =~ ^https://([a-zA-Z0-9.-]+|\[[a-fA-F0-9:]+\])(:[0-9]+)?(/[^?#[:space:]]*)?$ ]]; then
  echo "Set GITEA_RELEASE_BASE_URL to the HTTPS release directory for this fork." >&2
  exit 1
fi
if [[ "${BASH_REMATCH[1],,}" =~ (^|\.)gitea\.(com|io|dev)\.*$ ]]; then
  echo "GITEA_RELEASE_BASE_URL must point to this fork's releases." >&2
  exit 1
fi
release_url="${release_url%/}"
if [[ "${GITEA_RELEASE_KEYRING:-}" != /* || ! -f "$GITEA_RELEASE_KEYRING" || ! -r "$GITEA_RELEASE_KEYRING" ]]; then
  echo "Set GITEA_RELEASE_KEYRING to the absolute path of a trusted local public keyring." >&2
  exit 1
fi

# Check if gitea service is running
if ! pidof gitea &> /dev/null; then
  echo "Error: gitea is not running."
  exit 1
fi

# Continue with rest of the script if gitea is running
echo "Gitea is running. Continuing with rest of script..."

# apply variables from environment
: "${giteabin:="/usr/local/bin/gitea"}"
: "${giteahome:="/var/lib/gitea"}"
: "${giteaconf:="/etc/gitea/app.ini"}"
: "${giteauser:="git"}"
: "${sudocmd:="sudo"}"
: "${arch:="linux-amd64"}"
: "${service_start:="$sudocmd systemctl start gitea"}"
: "${service_stop:="$sudocmd systemctl stop gitea"}"
: "${service_status:="$sudocmd systemctl status gitea"}"
: "${backupopts:=""}" # see `gitea dump --help` for available options

function giteacmd {
  if [[ $sudocmd = "su" ]]; then
    # `-c` only accept one string as argument.
    "$sudocmd" - "$giteauser" -c "$(printf "%q " "$giteabin" "--config" "$giteaconf" "--work-path" "$giteahome" "$@")"
  else
    "$sudocmd" --user "$giteauser" "$giteabin" --config "$giteaconf" --work-path "$giteahome" "$@"
  fi
}

function require {
  for exe in "$@"; do
    command -v "$exe" &>/dev/null || (echo "missing dependency '$exe'"; exit 1)
  done
}

function fetch_release {
  # Reject redirects so downloads stay on the configured server.
  curl --disable --globoff --connect-timeout 10 --fail --silent --show-error --location --max-redirs 0 "$release_url/$1"
}

if [[ -f /etc/os-release ]]; then
  os_release=$(cat /etc/os-release)

  if [[ "$os_release" =~ "OpenWrt" ]]; then
    sudocmd="su"
    service_start="/etc/init.d/gitea start"
    service_stop="/etc/init.d/gitea stop"
    service_status="/etc/init.d/gitea status"
  else
    require systemctl
  fi
fi

require curl xz sha256sum gpgv "$sudocmd"

# select version to install
if [[ -z "${giteaversion:-}" ]]; then
  require jq
  giteaversion=$(fetch_release version.json | jq -er '.latest.version | strings')
fi
if [[ ! "$giteaversion" =~ ^[a-zA-Z0-9][a-zA-Z0-9._+-]*$ ]]; then
  echo "Invalid release version." >&2
  exit 1
fi

# confirm update
echo "Checking currently installed version..."
current=$(giteacmd --version | cut -d ' ' -f 3)
[[ "$current" == "$giteaversion" ]] && echo "$current is already installed, stopping." && exit 0
if [[ -z "${no_confirm:-}"  ]]; then
  echo "Check the release notes for this fork before updating from $release_url."
  echo "Are you ready to update Gitea from ${current} to ${giteaversion}? (y/N)"
  read -r confirm
  [[ "$confirm" == "y" ]] || [[ "$confirm" == "Y" ]] || exit 1
fi

echo "Upgrading gitea from $current to $giteaversion ..."

pushd "$(pwd)" &>/dev/null
cd "$giteahome" # needed for gitea dump later

# download new binary
binname="gitea-${giteaversion}-${arch}"
echo "Downloading $binname from $release_url..."
for file in "$binname".xz{,.sha256,.asc}; do
  fetch_release "$giteaversion/$file" > "$file"
done

# validate checksum & gpg signature
sha256sum -c "${binname}.xz.sha256"
gpgv --keyring "$GITEA_RELEASE_KEYRING" "${binname}.xz.asc" "${binname}.xz"
rm "${binname}".xz.{sha256,asc}

# unpack binary + make executable
xz --decompress --force "${binname}.xz"
chown "$giteauser" "$binname"
chmod +x "$binname"

# stop gitea, create backup, replace binary, restart gitea
echo "Flushing gitea queues at $(date)"
giteacmd manager flush-queues
echo "Stopping gitea at $(date)"
$service_stop
echo "Creating backup in $giteahome"
# shellcheck disable=SC2086 # flag string
giteacmd dump $backupopts
echo "Updating binary at $giteabin"
cp -f "$giteabin" "$giteabin.bak" && mv -f "$binname" "$giteabin"
# Restore SELinux context if applicable (e.g. RHEL/Fedora)
command -v restorecon &>/dev/null && restorecon -v "$giteabin" || true
$service_start
$service_status

echo "Upgrade to $giteaversion successful!"

popd
