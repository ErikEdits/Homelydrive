#!/bin/sh
# Installs or updates the Homelydrive server on Debian, Ubuntu, Raspberry Pi
# OS and other systems with apt, then starts the setup in the terminal:
#
#   curl -fsSL https://github.com/ErikEdits/Homelydrive/releases/latest/download/install.sh | sudo sh
#
# HOMELYDRIVE_VERSION=0.3.1 installs a certain version,
# HOMELYDRIVE_DEB=/path/to/homelydrive-server.deb a package already downloaded,
# HOMELYDRIVE_FFMPEG=0 skips ffmpeg (video thumbnails).
set -eu

REPO="ErikEdits/Homelydrive"

say() { printf '%s\n' "$*"; }
fail() {
	printf 'Fehler: %s\n' "$*" >&2
	exit 1
}

# Questions go to the terminal: with "curl | sh" the script itself is stdin.
has_tty() { (exec </dev/tty) 2>/dev/null; }

ask_yes() { # question, default j or n
	if ! has_tty; then
		[ "$2" = j ]
		return
	fi
	hint="j/N"
	[ "$2" = j ] && hint="J/n"
	printf '%s (%s): ' "$1" "$hint" >/dev/tty
	read -r answer </dev/tty || answer=""
	case "$answer" in
	"") [ "$2" = j ] ;;
	j | J | ja | Ja | y | Y | yes) true ;;
	*) false ;;
	esac
}

main() {
	[ "$(id -u)" = 0 ] || fail "bitte mit sudo ausführen: curl -fsSL https://github.com/$REPO/releases/latest/download/install.sh | sudo sh"
	command -v apt-get >/dev/null 2>&1 || fail "dieses Skript braucht apt (Debian, Ubuntu, Raspberry Pi OS). Für andere Systeme gibt es AppImage und Docker: https://github.com/$REPO"
	arch=$(dpkg --print-architecture)
	case "$arch" in
	amd64 | arm64) ;;
	*) fail "für $arch gibt es kein Paket, nur für amd64 und arm64" ;;
	esac

	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' EXIT
	export DEBIAN_FRONTEND=noninteractive
	apt-get update -qq
	deb="${HOMELYDRIVE_DEB:-}"
	if [ -z "$deb" ]; then
		command -v curl >/dev/null 2>&1 || apt-get install -y -qq curl ca-certificates >/dev/null
		if [ -n "${HOMELYDRIVE_VERSION:-}" ]; then
			api="https://api.github.com/repos/$REPO/releases/tags/v${HOMELYDRIVE_VERSION#v}"
		else
			api="https://api.github.com/repos/$REPO/releases/latest"
		fi
		url=$(curl -fsSL "$api" | grep -o "https://[^\"]*/homelydrive-server_[^\"]*_${arch}\.deb" | head -n 1) || true
		[ -n "$url" ] || fail "kein Server-Paket für $arch gefunden ($api)"
		say "Lade $url"
		curl -fL --progress-bar -o "$tmp/homelydrive-server.deb" "$url"
		deb="$tmp/homelydrive-server.deb"
	fi
	case "$deb" in
	/*) ;;
	*) deb="$(pwd)/$deb" ;;
	esac

	extra=""
	if [ "${HOMELYDRIVE_FFMPEG:-}" != 0 ] && ! command -v ffmpeg >/dev/null 2>&1 && ask_yes "Vorschaubilder für Videos erzeugen (installiert ffmpeg, einige hundert MB)?" j; then
		extra="ffmpeg"
	fi
	update=false
	command -v homelydrive-server >/dev/null 2>&1 && update=true
	# shellcheck disable=SC2086
	apt-get install -y --no-install-recommends "$deb" $extra

	say ""
	if $update && homelydrive-server user list 2>/dev/null | grep -q .; then
		say "Homelydrive Server ist auf Version $(homelydrive-server version) aktualisiert."
		homelydrive-server status || true
	elif has_tty && ask_yes "Jetzt einrichten (Tailscale, Admin, Speicherort, Ordner)?" j; then
		homelydrive-server setup </dev/tty
	else
		say "Homelydrive Server $(homelydrive-server version) ist installiert."
		say "Einrichten: sudo homelydrive-server setup"
	fi
}

main "$@"
