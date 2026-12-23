#!/bin/sh
# Run TLC on one config and check the result it declares:
#   ./run.sh cfg/NAME.cfg [extra TLC options]
# Every config has one line
#   \* expect: exit STATUS, LINE
# STATUS is the exit status TLC must return (0: no error, 12: an invariant is
# violated) and LINE a line it must print. run.sh exits 0 only if both match, so
# a Docker or Java failure, a parse error or a different verdict fails the run,
# also for the tight-* configs whose expected result is a violation.
# TLC's output goes to out/NAME.txt.  Pins: see README.md.
set -eu
cd "$(dirname "$0")"
cfg="${1:?config path}"; shift
name=$(basename "$cfg" .cfg)
if [ "$(grep -c '^\\\* expect: ' "$cfg")" != 1 ]; then
  echo "run.sh: $cfg must have exactly one '\\* expect: exit STATUS, LINE' line" >&2
  exit 2
fi
want_status=$(sed -n 's/^\\\* expect: exit \([0-9][0-9]*\), .*/\1/p' "$cfg")
want_line=$(sed -n 's/^\\\* expect: exit [0-9][0-9]*, //p' "$cfg")
if [ -z "$want_status" ] || [ -z "$want_line" ]; then
  echo "run.sh: cannot read the expect line of $cfg" >&2
  exit 2
fi
tools="${TLA_TOOLS_DIR:-$HOME/.cache/tla-tools}"
image="${TLC_IMAGE:-eclipse-temurin@sha256:29a28010cbba870b62ada5c495c258393aef8476c9ba886059de4901024bbd6b}"
mkdir -p out
log="out/$name.txt"
status_file=$(mktemp)
trap 'rm -f "$status_file"' EXIT
# The pipeline's status is tee's, so the group writes docker's own status to a file.
{
  status=0
  docker run --rm --name "khz-snap-$name" -v "$PWD":/spec:ro -v "$tools":/tools:ro -w /tmp \
    "$image" java -Xmx3g -XX:+UseParallelGC -cp /tools/tla2tools.jar tlc2.TLC \
    -workers "${WORKERS:-4}" -deadlock -metadir /tmp/st "$@" -config "/spec/$cfg" /spec/DriftSnapshot.tla \
    2>&1 || status=$?
  echo "$status" >"$status_file"
} | tee "$log"
got_status=$(cat "$status_file")
if [ "$got_status" = "$want_status" ] && grep -qxF -- "$want_line" "$log"; then
  echo "run.sh: $name: exit $got_status and \"$want_line\", as expected"
  exit 0
fi
if grep -qxF -- "$want_line" "$log"; then seen="printed it"; else seen="did not print it"; fi
echo "run.sh: $name: expected exit $want_status and \"$want_line\"; got exit ${got_status:-none} and $seen" >&2
exit 1
