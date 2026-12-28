#!/usr/bin/env bash
set -euo pipefail

IMS_GO_REPO="https://github.com/damonto/ims-go.git"
IMS_GO_COMMIT="803a717075dc23c5c4a3d1c550b5e46febe4f60f"

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DEPS_DIR="${ROOT_DIR}/.deps"
IMS_DIR="${DEPS_DIR}/ims-go"
PATCH_DIR="${ROOT_DIR}/patches/ims-go"
STAMP_FILE="${IMS_DIR}/.patched-stamp"

sha256_cmd() {
	if command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$@"
	elif command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$@"
	else
		echo "error: neither shasum nor sha256sum found in PATH" >&2
		exit 1
	fi
}

compute_stamp() {
	{
		printf 'repo=%s\ncommit=%s\n' "${IMS_GO_REPO}" "${IMS_GO_COMMIT}"
		if [[ -d "${PATCH_DIR}" ]]; then
			while IFS= read -r patch; do
				printf 'patch=%s\n' "$(basename "${patch}")"
				sha256_cmd "${patch}" | awk '{print $1}'
			done < <(LC_ALL=C find "${PATCH_DIR}" -maxdepth 1 -type f -name '*.patch' | LC_ALL=C sort)
		fi
	} | sha256_cmd | awk '{print $1}'
}

EXPECTED_STAMP="$(compute_stamp)"

if [[ -d "${IMS_DIR}/.git" && -f "${STAMP_FILE}" ]]; then
	CURRENT_COMMIT="$(git -C "${IMS_DIR}" rev-parse HEAD 2>/dev/null || true)"
	CURRENT_STAMP="$(cat "${STAMP_FILE}" 2>/dev/null || true)"
	if [[ "${CURRENT_COMMIT}" == "${IMS_GO_COMMIT}" && "${CURRENT_STAMP}" == "${EXPECTED_STAMP}" ]]; then
		echo "ims-go already prepared at ${IMS_GO_COMMIT:0:12} (patches up to date)."
		exit 0
	fi
fi

mkdir -p "${DEPS_DIR}"

if [[ -d "${IMS_DIR}/.git" ]] && git -C "${IMS_DIR}" cat-file -e "${IMS_GO_COMMIT}^{commit}" 2>/dev/null; then
	echo "Resetting existing .deps/ims-go to ${IMS_GO_COMMIT:0:12}..."
	git -C "${IMS_DIR}" checkout -q --force --detach "${IMS_GO_COMMIT}"
	git -C "${IMS_DIR}" reset -q --hard "${IMS_GO_COMMIT}"
	git -C "${IMS_DIR}" clean -q -fdx
else
	echo "Fetching ${IMS_GO_REPO} @ ${IMS_GO_COMMIT:0:12} into .deps/ims-go..."
	rm -rf "${IMS_DIR}"
	git init -q "${IMS_DIR}"
	git -C "${IMS_DIR}" remote add origin "${IMS_GO_REPO}"
	if ! git -C "${IMS_DIR}" fetch -q --depth 1 origin "${IMS_GO_COMMIT}" 2>/dev/null; then
		git -C "${IMS_DIR}" fetch -q origin
	fi
	git -C "${IMS_DIR}" checkout -q --detach "${IMS_GO_COMMIT}"
fi

ACTUAL_COMMIT="$(git -C "${IMS_DIR}" rev-parse HEAD)"
if [[ "${ACTUAL_COMMIT}" != "${IMS_GO_COMMIT}" ]]; then
	echo "error: expected commit ${IMS_GO_COMMIT}, got ${ACTUAL_COMMIT}" >&2
	exit 1
fi

if [[ -d "${PATCH_DIR}" ]]; then
	while IFS= read -r patch; do
		echo "Applying patch $(basename "${patch}")..."
		git -C "${IMS_DIR}" apply --check "${patch}"
		git -C "${IMS_DIR}" apply "${patch}"
	done < <(LC_ALL=C find "${PATCH_DIR}" -maxdepth 1 -type f -name '*.patch' | LC_ALL=C sort)
fi

printf '%s\n' "${EXPECTED_STAMP}" > "${STAMP_FILE}"
echo "Prepared .deps/ims-go at ${IMS_GO_COMMIT:0:12} with all patches applied."
