#!/usr/bin/env bash
#
# Run govulncheck over every Go module in the repository and fail on any vulnerability the code
# actually reaches, less a short list of reviewed exceptions.
#
# A wrapper rather than a bare `govulncheck ./...` for two reasons. The repository is six modules,
# and `./...` from the root never descends into the five under integrations/, each of which has a
# dependency tree of its own. And govulncheck has no way to suppress a finding: a report that has
# been read and judged not to apply would otherwise hold the build red until the dependency moves,
# and a gate that is red for a known reason is a gate people stop reading.
#
# Only symbol-level findings fail the run - a vulnerable function the call graph reaches - which is
# what govulncheck's own exit status counts. A vulnerable module that is merely required, or a
# vulnerable package that is imported but whose affected function is never called, is not.
#
# An exception must say why it does not apply, and it expires on its own: when the advisory stops
# being reported (the dependency was bumped), the run fails until the entry is deleted, so the list
# cannot quietly accumulate entries nobody needs.
#
# The scheduled `govulncheck` workflow runs the same scan daily and uploads it to code scanning, so
# a vulnerability published while nothing is being pushed still raises an alert. Neither Dependabot
# nor CodeQL would: Dependabot reads only the GitHub Advisory Database and never treats the Go
# toolchain as a dependency, so a standard-library advisory reaches nobody. Its two modes below keep
# the module list and the exceptions here, in one place, rather than copied into the workflow.
#
# Usage:
#   scripts/govulncheck.sh                          the gate: every module, a summary per module
#   scripts/govulncheck.sh --modules                the module list as a JSON array (a CI matrix)
#   scripts/govulncheck.sh --sarif <module> <file>  one module's reachable, unexcepted findings as
#                                                   SARIF for code scanning; exits 1 if there are any
#
# Needs govulncheck on the PATH (`go install golang.org/x/vuln/cmd/govulncheck@<version>`) and jq.

set -euo pipefail

cd "$(dirname "$0")/.."

modules=(
	.
	integrations/mcp
	integrations/cli
	integrations/eventsource
	integrations/ingestor
	integrations/objectstore
)

# Reviewed exceptions: one line per advisory id, "<id> <why it does not apply here>". A list rather
# than an associative array because macOS still ships bash 3.2. Empty today.
exceptions='
'

# exception prints the reason an advisory is excepted, or nothing.
exception() {
	awk -v id="$1" '$1 == id { $1 = ""; sub(/^ /, ""); print }' <<<"${exceptions}"
}

# sarif writes one module's scan to $2 as SARIF, keeping only what the gate fails on: results at
# level "error" (a vulnerable symbol the call graph reaches - "warning" and "note" are an imported
# package or a required module) whose advisory is not excepted. Each result's go.mod location is
# made relative to the repository rather than the module, or every module's alerts would point at
# the root go.mod; and each rule is tagged "security", which is how code scanning tells a security
# finding from a code-quality one.
sarif() {
	local module="$1" out="$2" status=0 report excepted

	report="$(cd "${module}" && govulncheck -format sarif ./...)" || status=$?

	# As with -format json below: govulncheck exits 0 whatever it finds, so non-zero is a failed scan.
	if [[ "${status}" -ne 0 ]]; then
		echo "error: govulncheck failed for ${module} (exit ${status}) - nothing was scanned" >&2

		exit 2
	fi

	if ! jq -e '.runs[0].tool.driver.name == "govulncheck"' <<<"${report}" >/dev/null 2>&1; then
		echo "error: govulncheck produced no SARIF report for ${module}" >&2

		exit 2
	fi

	excepted="$(awk 'NF { print $1 }' <<<"${exceptions}" | jq -R . | jq -s .)"

	jq --arg module "${module#./}" --argjson excepted "${excepted}" '
		.runs |= map(
			.tool.driver.rules |= map(.properties.tags = ((.properties.tags // []) + ["security"]))
			| .results |= map(
				select(.level == "error" and (.ruleId | IN($excepted[]) | not))
				| .locations |= map(
					.physicalLocation.artifactLocation.uri |=
						(if $module == "." or $module == "" then . else "\($module)/\(.)" end)
				)
			)
		)
	' <<<"${report}" >"${out}"

	local count
	count="$(jq '[.runs[].results[]] | length' "${out}")"

	if [[ "${count}" -gt 0 ]]; then
		echo "${module}: ${count} reachable finding(s):"
		jq -r '.runs[].results[] | "    \(.ruleId): \(.message.text)"' "${out}"

		exit 1
	fi

	echo "${module}: no reachable vulnerabilities"

	exit 0
}

case "${1:-}" in

"--modules")
	printf '%s\n' "${modules[@]}" | jq -R . | jq -cs .

	exit 0
	;;

"--sarif")
	if [[ $# -ne 3 ]]; then
		echo "usage: $0 --sarif <module> <output file>" >&2

		exit 2
	fi

	;;

"") ;;

*)
	echo "usage: $0 [--modules | --sarif <module> <output file>]" >&2

	exit 2
	;;

esac

for cmd in govulncheck jq; do
	if ! command -v "${cmd}" >/dev/null; then
		echo "error: ${cmd} is not on the PATH" >&2

		exit 2
	fi
done

if [[ "${1:-}" == "--sarif" ]]; then
	sarif "$2" "$3"
fi

seen=" "
failed=0

for module in "${modules[@]}"; do
	echo "==> ${module}"

	# With -format json govulncheck exits 0 WHATEVER it finds - the findings are judged below - so a
	# non-zero exit means the scan itself failed. Its config record is no proof of a scan: it is
	# written before the vulnerability database is fetched, and a run with vuln.go.dev unreachable
	# printed one, scanned nothing, and passed as "no reachable vulnerabilities" until this checked
	# the status as well.
	status=0
	report="$(cd "${module}" && govulncheck -format json ./...)" || status=$?

	if [[ "${status}" -ne 0 ]]; then
		echo "error: govulncheck failed for ${module} (exit ${status}) - nothing was scanned" >&2

		exit 2
	fi

	if ! jq -e 'select(.config) | .config' <<<"${report}" >/dev/null; then
		echo "error: govulncheck produced no report for ${module}" >&2

		exit 2
	fi

	reached="$(jq -r 'select(.finding) | select(.finding.trace[0].function) | .finding.osv' \
		<<<"${report}" | sort -u)"

	for id in ${reached}; do
		seen="${seen}${id} "
		reason="$(exception "${id}")"

		if [[ -n "${reason}" ]]; then
			echo "    ${id}: excepted (${reason})"

			continue
		fi

		echo "    ${id}: REACHABLE - https://pkg.go.dev/vuln/${id}"

		# What it is and what moves it: the advisory's summary, then each vulnerable module version
		# the call graph reaches and the version that fixes it. A bare id says none of that, and the
		# fix - a toolchain patch release or a dependency bump - is what the reader needs.
		jq -r --arg id "${id}" 'select(.osv.id == $id) | "        \(.osv.summary)"' \
			<<<"${report}" | head -n 1
		jq -r --arg id "${id}" '
			select(.finding.osv == $id) | select(.finding.trace[0].function) | .finding
			| "        \(.trace[0].module)@\(.trace[0].version), fixed in \(.fixed_version // "no release yet")"
		' <<<"${report}" | sort -u
		failed=1
	done

	if [[ -z "${reached}" ]]; then
		echo "    no reachable vulnerabilities"
	fi
done

for id in $(awk 'NF { print $1 }' <<<"${exceptions}"); do
	if [[ "${seen}" != *" ${id} "* ]]; then
		echo "error: exception ${id} is no longer reported by any module; delete it from $0" >&2
		failed=1
	fi
done

exit "${failed}"
