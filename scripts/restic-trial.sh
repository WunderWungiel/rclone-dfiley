#!/usr/bin/env bash
# Run a disposable restic backup and restore through rclone serve restic.
# Usage: REMOTE=TestDfiley: scripts/restic-trial.sh [SIZE]
# SIZE defaults to 32M. TRIAL_DIR sets the parent for a new scratch directory.
# RESTIC_BIN and RCLONE_BIN override restic and ./rclone respectively.
set -euo pipefail
umask 077

if [[ $# -gt 1 || ! ${REMOTE:-} =~ ^[[:alnum:]_][[:alnum:]_-]*:$ ]]; then
	printf 'Usage: REMOTE=TestDfiley: %s [SIZE]\n' "$0" >&2
	exit 2
fi

size=$(numfmt --from=iec -- "${1:-32M}")
if ((size < 1)); then
	printf 'SIZE must be positive\n' >&2
	exit 2
fi

restic_bin=$(command -v "${RESTIC_BIN:-restic}")
rclone_bin=$(command -v "${RCLONE_BIN:-./rclone}")
workdir=$(mktemp -d "${TRIAL_DIR:-${TMPDIR:-/tmp}}/dfiley-restic.XXXXXXXXXXXX")
workdir=$(realpath "$workdir")
repository="${REMOTE}restic-trial-${workdir##*.}"
source_dir="$workdir/src"
export RCLONE_DUMP=
printf 'scratch=%s repository=%s\n' "$workdir" "$repository"

mkdir -p "$source_dir/nested"
head -c "$size" /dev/urandom >"$source_dir/payload.bin"
printf 'first snapshot\n' >"$source_dir/nested/version.txt"
od -An -N32 -tx1 /dev/urandom | tr -d ' \n' >"$workdir/password"

cleanup() {
	local status=$?
	if "$rclone_bin" purge "$repository" >"$workdir/purge.log" 2>&1; then
		printf 'purged %s\n' "$repository"
	else
		printf 'Purge failed. See %s/purge.log\n' "$workdir" >&2
		status=1
	fi
	exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

phase() {
	local name=$1 status=0 started=$SECONDS
	shift
	RCLONE_LOG_FILE="$workdir/$name.rclone.log" "$restic_bin" \
		-r "rclone:$repository" --password-file "$workdir/password" \
		--cache-dir "$workdir/cache" -o "rclone.program=$rclone_bin" \
		-o 'rclone.args=serve restic --stdio --dfiley-exact-size' \
		"$@" >"$workdir/$name.restic.log" 2>&1 || status=$?
	printf 'phase=%s seconds=%s exit=%s\n' "$name" "$((SECONDS - started))" "$status"
	if ((status != 0)); then
		printf 'See %s/%s.restic.log and %s/%s.rclone.log\n' "$workdir" "$name" "$workdir" "$name" >&2
	fi
	return "$status"
}

phase init init
phase backup backup "$source_dir"
printf 'second snapshot with an updated file\n' >"$source_dir/nested/version.txt"
head -c 262144 /dev/urandom >"$source_dir/nested/new.bin"
phase backup2 backup "$source_dir"
phase snapshots snapshots
phase restore restore "latest:$source_dir" --target "$workdir/restore"
diff -qr "$source_dir" "$workdir/restore"
printf 'restore matches source\n'
phase prune forget --keep-last 1 --prune
phase check check --read-data
