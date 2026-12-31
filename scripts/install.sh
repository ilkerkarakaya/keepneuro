#!/usr/bin/env sh
# KeepNeuro (kn) single-binary installer for Linux and macOS.
# Downloads the official GitHub Release tarball, verifies its SHA-256 checksum
# against SHA256SUMS.txt, verifies exact binary version, and installs `kn`.
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/ilkerkarakaya/keepneuro/main/scripts/install.sh | sh
#   KEEPNEURO_VERSION=v2.7.0 INSTALL_DIR=/usr/local/bin sh install.sh

set -eu

REPO="${KEEPNEURO_REPO:-ilkerkarakaya/keepneuro}"
VERSION="${KEEPNEURO_VERSION:-latest}"
INSTALL_DIR="${INSTALL_DIR:-$HOME/.local/bin}"
TOKEN="${KEEPNEURO_TOKEN:-${GH_TOKEN:-${GITHUB_TOKEN:-}}}"
BASE_URL_OVERRIDE="${KEEPNEURO_BASE_URL:-}"

need_cmd() {
	if ! command -v "$1" >/dev/null 2>&1; then
		printf 'error: required command not found: %s\n' "$1" >&2
		exit 1
	fi
}

need_cmd curl
need_cmd tar

OS_RAW="$(uname -s)"
case "$OS_RAW" in
	Linux)  OS="linux" ;;
	Darwin) OS="darwin" ;;
	*)
		printf 'error: unsupported OS: %s (use scripts/install.ps1 on Windows)\n' "$OS_RAW" >&2
		exit 1
		;;
esac

ARCH_RAW="$(uname -m)"
case "$ARCH_RAW" in
	x86_64|amd64)  ARCH="amd64" ;;
	aarch64|arm64) ARCH="arm64" ;;
	*)
		printf 'error: unsupported architecture: %s\n' "$ARCH_RAW" >&2
		exit 1
		;;
esac

TMP_DIR="$(mktemp -d)"
TMP_BIN=""
TMP_LIC=""
TMP_NOTICE=""
cleanup() {
	rm -rf "$TMP_DIR"
	if [ -n "$TMP_BIN" ] && [ -f "$TMP_BIN" ]; then
		rm -f "$TMP_BIN"
	fi
	if [ -n "$TMP_LIC" ] && [ -f "$TMP_LIC" ]; then
		rm -f "$TMP_LIC"
	fi
	if [ -n "$TMP_NOTICE" ] && [ -f "$TMP_NOTICE" ]; then
		rm -f "$TMP_NOTICE"
	fi
}
trap cleanup EXIT
trap 'cleanup; exit 130' INT
trap 'cleanup; exit 143' TERM

AUTH_CFG=""
if [ -n "$TOKEN" ]; then
	case "$TOKEN" in
		*\"*|*\\*|*"
"*)
			printf 'error: invalid characters in GitHub token\n' >&2
			exit 1
			;;
	esac
	# Pass Authorization via a 0600 curl config file so the token is never visible in ps/argv.
	AUTH_CFG="${TMP_DIR}/auth.cfg"
	(umask 077 && printf 'header = "Authorization: Bearer %s"\n' "$TOKEN" > "$AUTH_CFG")
fi

find_asset_api_url() {
	awk -v target="$1" -v repo="$2" '
	BEGIN { RS="}"; cur_url="" }
	{
		u = $0
		while (match(u, /"url"[[:space:]]*:[[:space:]]*"https:\/\/api\.github\.com\/repos\/[^"]*\/releases\/assets\/[0-9]+"/)) {
			seg = substr(u, RSTART, RLENGTH)
			sub(/^"url"[[:space:]]*:[[:space:]]*"/, "", seg)
			sub(/"$/, "", seg)
			if (index(tolower(seg), "/repos/" tolower(repo) "/releases/assets/") > 0) {
				cur_url = seg
			}
			u = substr(u, RSTART + RLENGTH)
		}
		if (cur_url == "") next
		s = $0
		while (match(s, /"name"[[:space:]]*:[[:space:]]*"[^"]+"/)) {
			cand = substr(s, RSTART, RLENGTH)
			sub(/^"name"[[:space:]]*:[[:space:]]*"/, "", cand)
			sub(/"$/, "", cand)
			if (cand == target) {
				print cur_url
				exit
			}
			s = substr(s, RSTART + RLENGTH)
		}
	}' "$3"
}

if [ -n "$BASE_URL_OVERRIDE" ]; then
	if [ "$VERSION" = "latest" ]; then
		printf 'error: KEEPNEURO_VERSION=vX.Y.Z is required when KEEPNEURO_BASE_URL is set\n' >&2
		exit 1
	fi
elif [ -n "$AUTH_CFG" ]; then
	if [ "$VERSION" = "latest" ]; then
		REL_API="https://api.github.com/repos/${REPO}/releases/latest"
	else
		REL_API="https://api.github.com/repos/${REPO}/releases/tags/${VERSION}"
	fi
	curl -q -fsSL -K "$AUTH_CFG" \
		-H "Accept: application/vnd.github+json" \
		-H "X-GitHub-Api-Version: 2022-11-28" \
		"$REL_API" -o "${TMP_DIR}/release.json"
	if [ "$VERSION" = "latest" ]; then
		VERSION="$(awk 'match($0, /"tag_name"[[:space:]]*:[[:space:]]*"[^"]+"/) { s = substr($0, RSTART, RLENGTH); sub(/^"tag_name"[[:space:]]*:[[:space:]]*"/, "", s); sub(/"$/, "", s); print s; exit }' "${TMP_DIR}/release.json")"
		case "$VERSION" in
			v*) ;;
			*)
				printf 'error: could not resolve latest release tag from %s via GitHub API (pass KEEPNEURO_VERSION=vX.Y.Z)\n' "$REPO" >&2
				exit 1
				;;
		esac
	fi
elif [ "$VERSION" = "latest" ]; then
	LATEST_URL="$(curl -q -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/${REPO}/releases/latest")"
	VERSION="${LATEST_URL##*/}"
	case "$VERSION" in
		v*) ;;
		*)
			printf 'error: could not resolve latest release tag from %s (pass KEEPNEURO_VERSION=vX.Y.Z or set GH_TOKEN/GITHUB_TOKEN for private repos)\n' "$REPO" >&2
			exit 1
			;;
	esac
fi

VER_NUM="${VERSION#v}"
ARCHIVE="kn_${VER_NUM}_${OS}_${ARCH}.tar.gz"

printf 'Downloading %s (%s)...\n' "$ARCHIVE" "$VERSION"
if [ -n "$BASE_URL_OVERRIDE" ]; then
	BASE_CLEAN="${BASE_URL_OVERRIDE%/}"
	curl -q -fsSL "${BASE_CLEAN}/${ARCHIVE}" -o "${TMP_DIR}/${ARCHIVE}"
	curl -q -fsSL "${BASE_CLEAN}/SHA256SUMS.txt" -o "${TMP_DIR}/SHA256SUMS.txt"
elif [ -n "$AUTH_CFG" ]; then
	ARCHIVE_URL="$(find_asset_api_url "$ARCHIVE" "$REPO" "${TMP_DIR}/release.json")"
	SUMS_URL="$(find_asset_api_url "SHA256SUMS.txt" "$REPO" "${TMP_DIR}/release.json")"
	if [ -z "$ARCHIVE_URL" ] || [ -z "$SUMS_URL" ]; then
		printf 'error: release %s on %s is missing %s or SHA256SUMS.txt\n' "$VERSION" "$REPO" "$ARCHIVE" >&2
		exit 1
	fi
	curl -q -fsSL -K "$AUTH_CFG" -H "Accept: application/octet-stream" "$ARCHIVE_URL" -o "${TMP_DIR}/${ARCHIVE}"
	curl -q -fsSL -K "$AUTH_CFG" -H "Accept: application/octet-stream" "$SUMS_URL" -o "${TMP_DIR}/SHA256SUMS.txt"
else
	BASE_URL="https://github.com/${REPO}/releases/download/${VERSION}"
	curl -q -fsSL "${BASE_URL}/${ARCHIVE}" -o "${TMP_DIR}/${ARCHIVE}"
	curl -q -fsSL "${BASE_URL}/SHA256SUMS.txt" -o "${TMP_DIR}/SHA256SUMS.txt"
fi

# Require exactly one valid 64-hex SHA-256 entry matching $ARCHIVE (reject missing, malformed, or duplicate entries).
EXPECTED="$(awk -v f="$ARCHIVE" '
	{
		if (NF == 2 && ($2 == f || $2 == ("*" f))) {
			h = tolower($1)
			if (length(h) != 64 || h !~ /^[0-9a-f]+$/) {
				bad = 1
			}
			count++
			found = h
		}
	}
	END {
		if (bad || count != 1) {
			exit 1
		}
		print found
	}' "${TMP_DIR}/SHA256SUMS.txt" || true)"
if [ -z "$EXPECTED" ]; then
	printf 'error: expected exactly one valid 64-hex checksum entry for %s in SHA256SUMS.txt\n' "$ARCHIVE" >&2
	exit 1
fi

if command -v sha256sum >/dev/null 2>&1; then
	ACTUAL="$(sha256sum "${TMP_DIR}/${ARCHIVE}" | awk '{ print tolower($1) }')"
elif command -v shasum >/dev/null 2>&1; then
	ACTUAL="$(shasum -a 256 "${TMP_DIR}/${ARCHIVE}" | awk '{ print tolower($1) }')"
else
	printf 'error: sha256sum or shasum is required for checksum verification\n' >&2
	exit 1
fi

if [ "$ACTUAL" != "$EXPECTED" ]; then
	printf 'error: SHA-256 mismatch for %s\n  expected: %s\n  actual:   %s\n' "$ARCHIVE" "$EXPECTED" "$ACTUAL" >&2
	exit 1
fi
if [ -n "${KEEPNEURO_SHA256:-}" ]; then
	PINNED="$(printf '%s' "$KEEPNEURO_SHA256" | tr '[:upper:]' '[:lower:]')"
	if [ "$ACTUAL" != "$PINNED" ]; then
		printf 'error: independent KEEPNEURO_SHA256 mismatch for %s\n  pinned: %s\n  actual: %s\n' "$ARCHIVE" "$PINNED" "$ACTUAL" >&2
		exit 1
	fi
fi
printf 'Verified SHA-256: %s\n' "$ACTUAL"

UNPACK_DIR="${TMP_DIR}/unpack"
mkdir -p "$UNPACK_DIR"
tar -xzf "${TMP_DIR}/${ARCHIVE}" -C "$UNPACK_DIR"
if [ ! -f "${UNPACK_DIR}/kn" ]; then
	printf 'error: binary kn not found inside archive\n' >&2
	exit 1
fi

mkdir -p "$INSTALL_DIR"
if [ -d "${INSTALL_DIR}/kn" ]; then
	printf 'error: destination %s/kn is a directory; refusing to install\n' "$INSTALL_DIR" >&2
	exit 1
fi
TMP_BIN="$(mktemp "${INSTALL_DIR}/.kn.tmp.XXXXXX")"
cp "${UNPACK_DIR}/kn" "$TMP_BIN"
chmod 755 "$TMP_BIN"
VER_OUT="$("$TMP_BIN" version)"
EXPECTED_VER_OUT="kn ${VER_NUM}"
if [ "$VER_OUT" != "$EXPECTED_VER_OUT" ]; then
	printf 'error: staged kn binary version mismatch (got %s, expected %s)\n' "$VER_OUT" "$EXPECTED_VER_OUT" >&2
	exit 1
fi
# Pre-stage license and third-party notice files BEFORE replacing any existing binary so
# permission/disk errors fail cleanly without leaving stale notices behind.
NOTICE_DIR=""
TMP_LIC=""
TMP_NOTICE=""
OLD_BIN=""
OLD_LIC=""
OLD_NOTICE=""
HAD_PREV_BIN=0
HAD_PREV_LIC=0
HAD_PREV_NOTICE=0
LIC_INSTALLED=0
NOTICE_INSTALLED=0
CREATED_NOTICE_DIR=0
if [ -f "${INSTALL_DIR}/kn" ]; then
	HAD_PREV_BIN=1
	OLD_BIN="${TMP_DIR}/kn.prev"
	cp -p "${INSTALL_DIR}/kn" "$OLD_BIN"
fi
if [ -f "${UNPACK_DIR}/THIRD_PARTY_NOTICES.txt" ] || [ -f "${UNPACK_DIR}/LICENSE" ]; then
	NOTICE_DIR="${INSTALL_DIR}/../share/keepneuro"
	if [ ! -d "$NOTICE_DIR" ]; then
		CREATED_NOTICE_DIR=1
	fi
	mkdir -p "$NOTICE_DIR"
	if [ -f "${NOTICE_DIR}/LICENSE" ]; then
		HAD_PREV_LIC=1
		OLD_LIC="${TMP_DIR}/LICENSE.prev"
		cp -p "${NOTICE_DIR}/LICENSE" "$OLD_LIC"
	fi
	if [ -f "${NOTICE_DIR}/THIRD_PARTY_NOTICES.txt" ]; then
		HAD_PREV_NOTICE=1
		OLD_NOTICE="${TMP_DIR}/THIRD_PARTY_NOTICES.prev"
		cp -p "${NOTICE_DIR}/THIRD_PARTY_NOTICES.txt" "$OLD_NOTICE"
	fi
	if [ -f "${UNPACK_DIR}/LICENSE" ]; then
		TMP_LIC="$(mktemp "${NOTICE_DIR}/.LICENSE.tmp.XXXXXX")"
		cp "${UNPACK_DIR}/LICENSE" "$TMP_LIC"
		chmod 644 "$TMP_LIC"
	fi
	if [ -f "${UNPACK_DIR}/THIRD_PARTY_NOTICES.txt" ]; then
		TMP_NOTICE="$(mktemp "${NOTICE_DIR}/.THIRD_PARTY_NOTICES.tmp.XXXXXX")"
		cp "${UNPACK_DIR}/THIRD_PARTY_NOTICES.txt" "$TMP_NOTICE"
		chmod 644 "$TMP_NOTICE"
	fi
fi

rollback_install() {
	ROLLBACK_OK=1
	if [ "$HAD_PREV_BIN" -eq 1 ]; then
		if [ -n "$OLD_BIN" ] && [ -f "$OLD_BIN" ] && [ ! -d "${INSTALL_DIR}/kn" ]; then
			if ! (cp -p "$OLD_BIN" "${INSTALL_DIR}/kn.rollback.$$" 2>/dev/null && mv -f "${INSTALL_DIR}/kn.rollback.$$" "${INSTALL_DIR}/kn" 2>/dev/null); then
				rm -f "${INSTALL_DIR}/kn.rollback.$$" 2>/dev/null || true
				ROLLBACK_OK=0
			fi
		else
			ROLLBACK_OK=0
		fi
	elif [ "$HAD_PREV_BIN" -eq 0 ]; then
		if [ -d "${INSTALL_DIR}/kn" ]; then
			ROLLBACK_OK=0
		elif [ -f "${INSTALL_DIR}/kn" ] && ! rm -f "${INSTALL_DIR}/kn" 2>/dev/null; then
			ROLLBACK_OK=0
		fi
	fi
	if [ -n "$NOTICE_DIR" ]; then
		if [ "$HAD_PREV_LIC" -eq 1 ]; then
			if [ -n "$OLD_LIC" ] && [ -f "$OLD_LIC" ] && [ ! -d "${NOTICE_DIR}/LICENSE" ]; then
				if ! cp -p "$OLD_LIC" "${NOTICE_DIR}/LICENSE" 2>/dev/null; then
					ROLLBACK_OK=0
				fi
			else
				ROLLBACK_OK=0
			fi
		elif [ "$HAD_PREV_LIC" -eq 0 ] && [ "$LIC_INSTALLED" -eq 1 ]; then
			if [ -d "${NOTICE_DIR}/LICENSE" ] || ! rm -f "${NOTICE_DIR}/LICENSE" 2>/dev/null; then
				ROLLBACK_OK=0
			fi
		fi
		if [ "$HAD_PREV_NOTICE" -eq 1 ]; then
			if [ -n "$OLD_NOTICE" ] && [ -f "$OLD_NOTICE" ] && [ ! -d "${NOTICE_DIR}/THIRD_PARTY_NOTICES.txt" ]; then
				if ! cp -p "$OLD_NOTICE" "${NOTICE_DIR}/THIRD_PARTY_NOTICES.txt" 2>/dev/null; then
					ROLLBACK_OK=0
				fi
			else
				ROLLBACK_OK=0
			fi
		elif [ "$HAD_PREV_NOTICE" -eq 0 ] && [ "$NOTICE_INSTALLED" -eq 1 ]; then
			if [ -d "${NOTICE_DIR}/THIRD_PARTY_NOTICES.txt" ] || ! rm -f "${NOTICE_DIR}/THIRD_PARTY_NOTICES.txt" 2>/dev/null; then
				ROLLBACK_OK=0
			fi
		fi
		if [ "$CREATED_NOTICE_DIR" -eq 1 ]; then
			rmdir "$NOTICE_DIR" 2>/dev/null || true
		fi
	fi
	[ "$ROLLBACK_OK" -eq 1 ]
}

mv -f "$TMP_BIN" "${INSTALL_DIR}/kn"
TMP_BIN=""

if [ -n "$TMP_LIC" ]; then
	if [ -d "${NOTICE_DIR}/LICENSE" ] || ! mv -f "$TMP_LIC" "${NOTICE_DIR}/LICENSE"; then
		if rollback_install; then
			printf 'error: failed installing LICENSE to %s; rolled back binary\n' "$NOTICE_DIR" >&2
		else
			printf 'error: failed installing LICENSE to %s; WARNING: rollback incomplete — verify %s/kn manually\n' "$NOTICE_DIR" "$INSTALL_DIR" >&2
		fi
		exit 1
	fi
	TMP_LIC=""
	LIC_INSTALLED=1
fi
if [ -n "$TMP_NOTICE" ]; then
	if [ -d "${NOTICE_DIR}/THIRD_PARTY_NOTICES.txt" ] || ! mv -f "$TMP_NOTICE" "${NOTICE_DIR}/THIRD_PARTY_NOTICES.txt"; then
		if rollback_install; then
			printf 'error: failed installing THIRD_PARTY_NOTICES.txt to %s; rolled back binary\n' "$NOTICE_DIR" >&2
		else
			printf 'error: failed installing THIRD_PARTY_NOTICES.txt to %s; WARNING: rollback incomplete — verify %s/kn manually\n' "$NOTICE_DIR" "$INSTALL_DIR" >&2
		fi
		exit 1
	fi
	TMP_NOTICE=""
	NOTICE_INSTALLED=1
fi

printf 'Installed %s -> %s/kn\n' "$VER_OUT" "$INSTALL_DIR"
case ":${PATH}:" in
	*":${INSTALL_DIR}:"*) ;;
	*)
		printf '\nAdd %s to your PATH:\n  export PATH="%s:$PATH"\n' "$INSTALL_DIR" "$INSTALL_DIR"
		;;
esac
if [ "$OS" = "darwin" ] && [ "$INSTALL_DIR" = "$HOME/.local/bin" ]; then
	printf 'Note (macOS GUI IDEs): if Cursor/VS Code/Antigravity cannot find `kn`, install to /usr/local/bin or /opt/homebrew/bin.\n'
fi
if [ "$HAD_PREV_BIN" -eq 1 ] || [ -n "$(command -v kn 2>/dev/null || true)" ]; then
	# Assistant hooks, skills and projects set up by an earlier version.
	"${INSTALL_DIR}/kn" update || printf 'warning: run "%s/kn update" to finish the upgrade\n' "$INSTALL_DIR" >&2
fi
printf '\nNext step in any project directory:\n  kn init\n'
