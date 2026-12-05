#!/usr/bin/env bash
# restic-trial.sh: run restic end to end against a terabox remote through
# `rclone serve restic`, and measure each phase.
#
#   TRIAL_DIR=/some/scratch scripts/restic-trial.sh SIZE [extra rclone flags...]
#
# SIZE is the amount of source data, e.g. 200M or 5G. Extra arguments are
# passed to `rclone serve restic` (e.g. --terabox-upload-concurrency 2).
#
# Environment:
#   TRIAL_DIR     scratch directory for source data, logs and the restore
#                 (required; it gets SIZE x2 of data plus logs)
#   RESTIC_BIN    restic binary (default: restic)
#   RCLONE_BIN    rclone binary with the terabox backend (default: ./rclone)
#   REMOTE        repository location (default: TestTerabox:restic-trial).
#                 It is PURGED at the end: use a throwaway account.
#   RESTIC_FLAGS  extra global restic flags (e.g. "--pack-size 64")
#   PHASES        comma-separated subset of: init,backup,backup2,snapshots,
#                 restore,prune,check,readdata,cleanup (default: all).
#                 cleanup runs `rclone cleanup` on REMOTE, which empties
#                 the WHOLE trash of the account.
#   KEEP_REPO     if set, don't purge REMOTE at the end (for soak rounds)
#   REUSE_SRC     if set, keep $TRIAL_DIR/src from an earlier run instead
#                 of generating SIZE of new data (SIZE is then ignored)
#
# A later soak round on a kept repository:
#   REUSE_SRC=1 KEEP_REPO=1 PHASES=backup2,prune,check,readdata,cleanup TRIAL_DIR=... \
#     scripts/restic-trial.sh 0 [extra rclone flags...]
#
# Each phase prints one line:
#   phase=<name> seconds=<n> requests=<n> errors=<n> exit=<code>
# and the rclone log of a phase is $TRIAL_DIR/<phase>.rclone.log. The logs
# are made with --dump headers: they contain the session cookie, do not
# share them.
set -uo pipefail

if [[ $# -lt 1 || -z "${TRIAL_DIR:-}" ]]; then
	sed -n '2,34p' "$0" | sed 's/^# \{0,1\}//'
	exit 2
fi
SIZE=$1
shift
EXTRA_RCLONE=("$@")
RESTIC_BIN=${RESTIC_BIN:-restic}
RCLONE_BIN=$(realpath "${RCLONE_BIN:-./rclone}")
REMOTE=${REMOTE:-TestTerabox:restic-trial}
PHASES=${PHASES:-init,backup,backup2,snapshots,restore,prune,check,readdata,cleanup}
read -r -a RESTIC_EXTRA <<<"${RESTIC_FLAGS:-}"

mkdir -p "$TRIAL_DIR"
TRIAL_DIR=$(realpath "$TRIAL_DIR")
SRC=$TRIAL_DIR/src
export RESTIC_PASSWORD=trial
export RESTIC_REPOSITORY="rclone:$REMOTE"

want() { [[ ",$PHASES," == *",$1,"* ]]; }

# gen_data writes $1 bytes of random data into $SRC: 40% as files of 4 KiB
# to 1 MiB, the rest as files of 50 to 500 MiB.
gen_data() {
	local total=$1 small=$(($1 * 4 / 10)) done=0 n=0 sz
	rm -rf "$SRC"
	mkdir -p "$SRC/small" "$SRC/large"
	while ((done < small)); do
		sz=$((4096 + (RANDOM * 32768 + RANDOM) % (1048576 - 4096)))
		mkdir -p "$SRC/small/d$((n / 100))"
		head -c "$sz" /dev/urandom >"$SRC/small/d$((n / 100))/f$n.bin"
		done=$((done + sz))
		n=$((n + 1))
	done
	while ((done < total)); do
		sz=$((52428800 + (RANDOM * 32768 + RANDOM) % 471859200))
		((sz > total - done)) && sz=$((total - done))
		head -c "$sz" /dev/urandom >"$SRC/large/f$n.bin"
		done=$((done + sz))
		n=$((n + 1))
	done
	echo "generated $n files, $done bytes in $SRC"
}

# change_data rewrites about 5% of the files with new random content of
# the same size, and adds one new 10 MiB file.
change_data() {
	local f sz
	find "$SRC" -type f | shuf | head -n "$(($(find "$SRC" -type f | wc -l) / 20 + 1))" | while read -r f; do
		sz=$(stat -c %s "$f")
		head -c "$sz" /dev/urandom >"$f"
	done
	head -c 10485760 /dev/urandom >"$SRC/new-$(date +%s).bin"
}

FAILED=0

# phase NAME CMD...: runs restic with CMD, with rclone logging to the
# phase's log, and prints the phase's summary line.
phase() {
	local name=$1
	shift
	local log=$TRIAL_DIR/$name.rclone.log
	rm -f "$log"
	local args="serve restic --stdio -vv --dump headers --log-file $log ${EXTRA_RCLONE[*]}"
	local start end code
	start=$(date +%s)
	"$RESTIC_BIN" --cache-dir "$TRIAL_DIR/cache" "${RESTIC_EXTRA[@]}" \
		-o rclone.program="$RCLONE_BIN" -o rclone.args="$args" \
		"$@" >"$TRIAL_DIR/$name.restic.log" 2>&1
	code=$?
	end=$(date +%s)
	local reqs errs
	reqs=$(grep -c 'HTTP REQUEST' "$log" 2>/dev/null || true)
	errs=$(grep -c ' ERROR ' "$log" 2>/dev/null || true)
	echo "phase=$name seconds=$((end - start)) requests=${reqs:-0} errors=${errs:-0} exit=$code"
	if ((code != 0)); then
		echo "--- last lines of $TRIAL_DIR/$name.restic.log:"
		tail -n 15 "$TRIAL_DIR/$name.restic.log"
		FAILED=1
	fi
	return "$code"
}

finish() {
	if [[ -n "${KEEP_REPO:-}" ]]; then
		echo "keeping $REMOTE (KEEP_REPO is set)"
		return
	fi
	echo "purging $REMOTE"
	"$RCLONE_BIN" purge "$REMOTE" >"$TRIAL_DIR/purge.log" 2>&1 || echo "purge failed, see $TRIAL_DIR/purge.log"
}
trap finish EXIT

if [[ -n "${REUSE_SRC:-}" ]]; then
	[[ -d "$SRC" ]] || { echo "REUSE_SRC is set but $SRC is missing"; exit 2; }
	echo "reusing $SRC: $(find "$SRC" -type f | wc -l) files, $(du -sb "$SRC" | cut -f1) bytes"
else
	gen_data "$(numfmt --from=iec "$SIZE")"
fi

run() { want "$1" || return 0; phase "$@" || exit 1; }

run init init
run backup backup "$SRC"
if want backup2; then change_data; fi
run backup2 backup "$SRC"
run snapshots snapshots
if want restore; then
	rm -rf "$TRIAL_DIR/restore"
	phase restore restore latest --target "$TRIAL_DIR/restore" || exit 1
	if diff -r "$SRC" "$TRIAL_DIR/restore$SRC" >/dev/null; then
		echo "restore: identical to source"
	else
		echo "restore: DIFFERS from source"
		exit 1
	fi
fi
run prune forget --keep-last 1 --prune
run check check
run readdata check --read-data-subset=10%
if want cleanup; then
	log=$TRIAL_DIR/cleanup.rclone.log
	start=$(date +%s)
	"$RCLONE_BIN" cleanup "$REMOTE" -vv --log-file "$log" "${EXTRA_RCLONE[@]}"
	code=$?
	echo "phase=cleanup seconds=$(($(date +%s) - start)) requests=0 errors=$(grep -c ' ERROR ' "$log" 2>/dev/null || true) exit=$code"
	((code == 0)) || exit 1
fi
exit "$FAILED"
