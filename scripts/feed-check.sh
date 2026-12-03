#!/usr/bin/env bash
#
# feed-check.sh - run the change log's cross-instance feed across two real processes (TODO-3 item 210).
#
# TestAnyInstanceServesTheWholeFeed proves the feed with two servers over one *db.DB in one process.
# This runs the real thing: two service processes on one PostgreSQL, MySQL or MariaDB store with
# watch.changeLog.enabled on, and `hippo watch --follow` on the replica. It then
#
#   1. writes memories through the consolidator, which the replica's watcher must hear;
#   2. stops the replica, writes more while it is down, and starts it again, so the follow has to
#      reconnect and resume across the gap;
#   3. forces a sleep on the consolidator, under a capacity target the writes overflow, so the
#      replica's watcher must hear the consolidator's forgetting and the cycle's completion;
#
# and checks what the watcher printed: every memory stored was heard exactly once; the seqs are
# strictly increasing and contiguous (no gap, no duplicate across the restart); the forgotten events
# add up to the cycle's own report; and a fresh `hippo watch --resume` replay of the log from the
# consolidator yields exactly the seqs the live follow did.
#
# The store must be EMPTY: the capacity target is sized for the memories this script writes, and the forgetting check counts on nothing else being in the store.
#
#   scripts/feed-check.sh postgres 'postgres://u:p@localhost:5432/db?sslmode=disable'
#   scripts/feed-check.sh mysql    'u:p@tcp(localhost:3306)/db'
#   scripts/feed-check.sh mysql    'u:p@tcp(127.0.0.1:3307)/db'      # MariaDB: the mysql driver
#
# Environment: FEED_CHECK_PORT_BASE (default 24160) - the four ports used are BASE..BASE+3. Keep them
# below 32768: inside an ephemeral range, the first instance's own outbound connections can take a
# port before the second instance binds it.
# FEED_CHECK_KEEP=1 leaves the working directory (logs, watch output) in place on success.

set -euo pipefail

if [[ $# -ne 2 ]]; then
	sed -n '3,28p' "$0" | sed 's/^# \{0,1\}//'

	exit 2
fi

driver="$1"
dsn="$2"

case "$driver" in
postgres | mysql) ;;
*)
	echo "driver must be postgres or mysql (MariaDB is the mysql driver), got '$driver'" >&2

	exit 2
	;;
esac

for tool in go jq curl; do
	if ! command -v "$tool" >/dev/null; then
		echo "$tool is required" >&2

		exit 2
	fi
done

repo="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d "${TMPDIR:-/tmp}/feed-check.XXXXXX")"
base="${FEED_CHECK_PORT_BASE:-24160}"

grpc_a=$((base))
http_a=$((base + 1))
grpc_b=$((base + 2))
http_b=$((base + 3))

# Memories written before, during and after the replica's outage, and a capacity target in bytes the
# sleep must evict down to. A memory costs a few hundred bytes of live-row estimate on every server
# dialect, so thirty of them overflow 4 KiB several times and the cycle has to evict most of them.
first_batch=10
outage_batch=10
last_batch=10
capacity_bytes=4096

pid_a=""
pid_b=""
pid_watch=""

cleanup() {
	local status=$?

	for pid in "$pid_watch" "$pid_b" "$pid_a"; do
		if [[ -n "$pid" ]]; then
			kill "$pid" 2>/dev/null || true
			wait "$pid" 2>/dev/null || true
		fi
	done

	if [[ $status -eq 0 && -z "${FEED_CHECK_KEEP:-}" ]]; then
		rm -rf "$work"
	else
		echo "logs and watch output kept in $work" >&2
	fi
}

trap cleanup EXIT

fail() {
	echo "FAIL: $*" >&2

	exit 1
}

step() {
	echo "--- $*"
}

# A port something already listens on would otherwise surface only as an instance that did not start.
for port in "$grpc_a" "$http_a" "$grpc_b" "$http_b"; do
	if (echo >"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then
		fail "port $port is already in use; set FEED_CHECK_PORT_BASE to a free run of four"
	fi
done

step "building the service and the CLI into $work"

(cd "$repo" && go build -o "$work/hippocampus" ./cmd/hippocampus)
(cd "$repo/integrations/cli" && go build -o "$work/hippo" .)

# start_instance NAME GRPC_PORT HTTP_PORT CONSOLIDATE starts one service process on the shared store
# and waits for it to report ready. CONSOLIDATE is true for the instance that holds the store's
# consolidator lock and false for the replica. The poll interval is long so the check sees the feed carried by whatever
# wakes the reader (NOTIFY on PostgreSQL) or, on MySQL/MariaDB, by the poll; it is not so long that a
# MySQL run waits on it.
start_instance() {
	local name="$1"
	local grpc_port="$2"
	local http_port="$3"
	local consolidate="$4"
	local dsn_key

	dsn_key="HIPPOCAMPUS_STORAGE_$(echo "$driver" | tr '[:lower:]' '[:upper:]')_DSN"

	env \
		HIPPOCAMPUS_PORT="$grpc_port" \
		HIPPOCAMPUS_GATEWAY_PORT="$http_port" \
		HIPPOCAMPUS_STORAGE_DRIVER="$driver" \
		"$dsn_key=$dsn" \
		HIPPOCAMPUS_WATCH_CHANGELOG_ENABLED=true \
		HIPPOCAMPUS_WATCH_CHANGELOG_POLLINTERVALMILLIS=250 \
		HIPPOCAMPUS_WATCH_CHANGELOG_PROGRESSINTERVALSECONDS=2 \
		HIPPOCAMPUS_CONSOLIDATION_ENABLED="$consolidate" \
		HIPPOCAMPUS_SLEEP_PERIODSECONDS=0 \
		HIPPOCAMPUS_CONSOLIDATION_CAPACITYBYTES="$capacity_bytes" \
		"$work/hippocampus" >>"$work/$name.log" 2>&1 &

	local pid=$!

	for _ in $(seq 1 120); do
		if curl -sf "http://127.0.0.1:$http_port/readyz" >/dev/null 2>&1; then
			echo "$pid"

			return 0
		fi

		if ! kill -0 "$pid" 2>/dev/null; then
			tail -20 "$work/$name.log" >&2

			return 1
		fi

		sleep 0.5
	done

	tail -20 "$work/$name.log" >&2

	return 1
}

hippo() {
	"$work/hippo" "$@"
}

# store_batch COUNT LABEL writes COUNT memories through the consolidator and appends their ids to
# the list every one of which the watcher must hear.
store_batch() {
	local count="$1"
	local label="$2"

	for i in $(seq 1 "$count"); do
		hippo -a "127.0.0.1:$grpc_a" -o json memory store --body "feed-check $label $i" --significance 1 |
			jq -r '.id' >>"$work/stored.ids"
	done
}

# wait_for DESCRIPTION JQ_FILTER waits until the watcher's output satisfies the filter, which reads
# the whole output as one array.
wait_for() {
	local description="$1"
	local filter="$2"

	for _ in $(seq 1 120); do
		if jq -se "$filter" "$work/watch.jsonl" >/dev/null 2>&1; then
			return 0
		fi

		sleep 0.5
	done

	fail "timed out waiting for the replica's watcher to hear $description"
}

step "starting the consolidator (:$grpc_a) and the replica (:$grpc_b) on one $driver store"

pid_a="$(start_instance a "$grpc_a" "$http_a" true)" || fail "the consolidator did not start"
pid_b="$(start_instance b "$grpc_b" "$http_b" false)" || fail "the replica did not start"

existing="$(hippo -a "127.0.0.1:$grpc_a" -o json memory list --limit 1 | jq '.memories | length')"

if [[ "$existing" != "0" ]]; then
	fail "the store is not empty; point the check at an empty database"
fi

: >"$work/stored.ids"
: >"$work/watch.jsonl"

# Resuming from seq 0 replays the whole log, which is empty, so a write made before the stream has
# opened is heard all the same, and the check needs no way to tell that it has.
hippo -a "127.0.0.1:$grpc_b" -o json watch --follow --resume --after-seq 0 >"$work/watch.jsonl" 2>"$work/watch.err" &
pid_watch=$!

step "writing $first_batch memories through the consolidator"

store_batch "$first_batch" before

wait_for "the first batch" "[.[] | select(.kind == \"CALLBACK_KIND_MEMORY_STORED\")] | length >= $first_batch"

step "restarting the replica, with $outage_batch writes while it is down"

kill "$pid_b"
wait "$pid_b" 2>/dev/null || true
pid_b=""

store_batch "$outage_batch" outage

pid_b="$(start_instance b "$grpc_b" "$http_b" false)" || fail "the replica did not restart"

step "writing $last_batch more, then forcing a sleep on the consolidator"

store_batch "$last_batch" after

hippo -a "127.0.0.1:$grpc_a" -o json sleep >"$work/sleep.json"

wait_for "the cycle's completion" 'any(.kind == "CALLBACK_KIND_SLEEP_COMPLETED")'

# One more progress event, so anything committed before the completion has had its chance to arrive
# and an extra event would show up as a duplicate below.
sleep 3

kill "$pid_watch"
wait "$pid_watch" 2>/dev/null || true
pid_watch=""

step "checking what the replica's watcher heard"

changes="$work/changes.json"

jq -s '[.[] | select(.progress != true)]' "$work/watch.jsonl" >"$changes"

# Every memory stored, heard exactly once.
heard="$(jq -r '.[] | select(.kind == "CALLBACK_KIND_MEMORY_STORED") | .items[].id' "$changes" | sort)"
wanted="$(sort "$work/stored.ids")"

if [[ "$heard" != "$wanted" ]]; then
	diff <(echo "$wanted") <(echo "$heard") >&2 || true

	fail "the stored memories heard differ from those written (< written, > heard)"
fi

# Seqs strictly increasing and contiguous across the restart: no gap and no duplicate.
jq -e '
	[.[].seq | tonumber] as $seqs
	| ($seqs | length) > 0
	and ([range(1; $seqs | length) | $seqs[.] - $seqs[. - 1]] | all(. == 1))
' "$changes" >/dev/null || fail "the seqs heard are not contiguous: $(jq -c '[.[].seq | tonumber]' "$changes")"

# The forgetting heard adds up to what the cycle reports doing, and the cycle did forget.
jq -e '
	([.[] | select(.kind == "CALLBACK_KIND_MEMORY_FORGOTTEN")
		| select(.cause == "DELETE_CAUSE_CONSOLIDATION" or .cause == "DELETE_CAUSE_EVICTION" or .cause == "DELETE_CAUSE_EXPIRY")
		| .items | length] | add // 0) as $forgotten
	| [.[] | select(.kind == "CALLBACK_KIND_SLEEP_COMPLETED")] as $cycles
	| ($cycles | length) == 1
	and (($cycles[0].cycle.memoriesConsolidated // "0" | tonumber)
		+ ($cycles[0].cycle.memoriesEvicted // "0" | tonumber)
		+ ($cycles[0].cycle.memoriesExpired // "0" | tonumber)) == $forgotten
	and $forgotten > 0
' "$changes" >/dev/null || fail "the forgetting heard does not match the cycle's report: $(jq -c '[.[] | select(.kind != "CALLBACK_KIND_MEMORY_STORED") | {kind, cause, n: (.items | length), cycle}]' "$changes")"

step "replaying the log from the consolidator and comparing it with the live follow"

first_seq="$(jq '.[0].seq | tonumber' "$changes")"
last_seq="$(jq '.[-1].seq | tonumber' "$changes")"

hippo -a "127.0.0.1:$grpc_a" -o json watch --resume --after-seq $((first_seq - 1)) >"$work/replay.jsonl" 2>&1 &
pid_watch=$!

for _ in $(seq 1 60); do
	if jq -se "[.[] | select(.progress != true) | .seq | tonumber] | any(. >= $last_seq)" "$work/replay.jsonl" >/dev/null 2>&1; then
		break
	fi

	sleep 0.5
done

kill "$pid_watch"
wait "$pid_watch" 2>/dev/null || true
pid_watch=""

live="$(jq -c '[.[] | {seq, kind, cause, items: [.items[]?.id]}]' "$changes")"
replay="$(jq -sc "[.[] | select(.progress != true) | select((.seq | tonumber) <= $last_seq) | {seq, kind, cause, items: [.items[]?.id]}]" "$work/replay.jsonl")"

if [[ "$live" != "$replay" ]]; then
	diff <(echo "$live" | jq .) <(echo "$replay" | jq .) >&2 || true

	fail "the replay of the log differs from what the live follow heard"
fi

summary="$(jq -r '
	"\(length) changes, seqs \(.[0].seq)..\(.[-1].seq); "
	+ "\([.[] | select(.kind == "CALLBACK_KIND_MEMORY_STORED")] | length) stored, "
	+ "\([.[] | select(.kind == "CALLBACK_KIND_MEMORY_FORGOTTEN") | .items | length] | add // 0) forgotten"
' "$changes")"

echo "PASS ($driver): $summary"
