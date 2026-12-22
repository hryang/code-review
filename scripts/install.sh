#!/bin/sh
set -eu

# POSIX installer for cr (multi-lens, multi-round local code review CLI).
# Environment overrides:
#   CR_VERSION      Release version tag (e.g. v0.2.0); defaults to latest.
#   CR_REPO         GitHub owner/name; defaults to hryang/code-review.
#   CR_INSTALL_DIR  Destination directory; defaults to $HOME/.local/bin.
#   CR_BASE_URL     Override API & download origin (used for offline testing).

REPO="${CR_REPO:-hryang/code-review}"
INSTALL_DIR="${CR_INSTALL_DIR:-$HOME/.local/bin}"
REQUESTED_VERSION="${CR_VERSION:-}"
API_BASE="${CR_BASE_URL:-https://api.github.com}"
DOWNLOAD_BASE="${CR_BASE_URL:-https://github.com}"

API_BASE="${API_BASE%/}"
DOWNLOAD_BASE="${DOWNLOAD_BASE%/}"

err() {
	printf 'install.sh: error: %s\n' "$*" >&2
	exit 1
}

need_cmd() {
	command -v "$1" >/dev/null 2>&1
}

fetch() {
	url="$1"
	dest="$2"
	if need_cmd curl; then
		curl -fsSL "$url" -o "$dest"
	elif need_cmd wget; then
		wget -qO "$dest" "$url"
	else
		err "either curl or wget is required"
	fi
}

detect_os() {
	uname_s="$(uname -s)"
	case "$uname_s" in
		Darwin) printf 'darwin\n' ;;
		Linux) printf 'linux\n' ;;
		*) err "unsupported OS: $uname_s (use GitHub Releases or go install)" ;;
	esac
}

detect_arch() {
	uname_m="$(uname -m)"
	case "$uname_m" in
		x86_64|amd64) printf 'amd64\n' ;;
		arm64|aarch64) printf 'arm64\n' ;;
		*) err "unsupported architecture: $uname_m" ;;
	esac
}

sha256_file() {
	file="$1"
	if need_cmd sha256sum; then
		sha256sum "$file" | awk '{print tolower($1)}'
	elif need_cmd shasum; then
		shasum -a 256 "$file" | awk '{print tolower($1)}'
	else
		err "either sha256sum or shasum is required for SHA-256 verification"
	fi
}

lookup_checksum() {
	manifest="$1"
	filename="$2"
	awk -v target="$filename" '
		/^[[:space:]]*($|#)/ { next }
		{
			name = $2
			sub(/^\*/, "", name)
			if (name == target) {
				print tolower($1)
				found = 1
				exit
			}
		}
		END { if (!found) exit 1 }
	' "$manifest"
}

main() {
	os="$(detect_os)"
	arch="$(detect_arch)"

	need_cmd tar || err "tar is required"

	WORK_DIR="$(mktemp -d 2>/dev/null || mktemp -d -t cr-install)"
	trap 'rm -rf "$WORK_DIR"' EXIT HUP INT TERM

	if [ -n "$REQUESTED_VERSION" ]; then
		case "$REQUESTED_VERSION" in
			v*) tag="$REQUESTED_VERSION" ;;
			*) tag="v$REQUESTED_VERSION" ;;
		esac
	else
		meta_file="$WORK_DIR/release.json"
		fetch "${API_BASE}/repos/${REPO}/releases/latest" "$meta_file"
		tag="$(sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$meta_file" | head -n 1)"
		[ -n "$tag" ] || err "failed to resolve latest release tag from ${API_BASE}/repos/${REPO}/releases/latest"
	fi

	version_no_v="${tag#v}"
	archive_name="cr_${version_no_v}_${os}_${arch}.tar.gz"
	checksums_url="${DOWNLOAD_BASE}/${REPO}/releases/download/${tag}/checksums.txt"
	archive_url="${DOWNLOAD_BASE}/${REPO}/releases/download/${tag}/${archive_name}"

	checksums_file="$WORK_DIR/checksums.txt"
	archive_file="$WORK_DIR/${archive_name}"

	printf 'Downloading %s (%s)...\n' "$archive_name" "$tag"
	fetch "$checksums_url" "$checksums_file"
	fetch "$archive_url" "$archive_file"

	expected_sum="$(lookup_checksum "$checksums_file" "$archive_name")" || err "checksums.txt missing entry for ${archive_name}"
	actual_sum="$(sha256_file "$archive_file")"
	if [ "$actual_sum" != "$expected_sum" ]; then
		err "SHA-256 verification failed for ${archive_name} (got ${actual_sum}, want ${expected_sum})"
	fi

	extract_dir="$WORK_DIR/extract"
	mkdir -p "$extract_dir"
	tar -xzf "$archive_file" -C "$extract_dir"

	if [ -f "$extract_dir/cr" ]; then
		src_bin="$extract_dir/cr"
	else
		err "archive ${archive_name} does not contain expected cr binary"
	fi

	mkdir -p "$INSTALL_DIR"
	tmp_target="$INSTALL_DIR/.cr-install.$$"
	cp "$src_bin" "$tmp_target"
	chmod 0755 "$tmp_target"
	mv -f "$tmp_target" "$INSTALL_DIR/cr"

	printf 'Installed cr %s to %s/cr (SHA-256 verified)\n' "$tag" "$INSTALL_DIR"
	printf 'Next step: run "cr skill setup" to mount the thin /cr host skill adapter.\n'
}

main "$@"
