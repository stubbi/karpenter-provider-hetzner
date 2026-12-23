#!/bin/sh
# Run TLC on one config: ./run.sh cfg/NAME.cfg [extra TLC options]
# Output goes to out/NAME.txt.  Pins: see README.md.
set -eu
cd "$(dirname "$0")"
cfg="${1:?config path}"; shift
tools="${TLA_TOOLS_DIR:-$HOME/.cache/tla-tools}"
image="${TLC_IMAGE:-eclipse-temurin@sha256:29a28010cbba870b62ada5c495c258393aef8476c9ba886059de4901024bbd6b}"
name=$(basename "$cfg" .cfg)
mkdir -p out
docker run --rm --name "khz-snap-$name" -v "$PWD":/spec:ro -v "$tools":/tools:ro -w /tmp \
  "$image" java -Xmx3g -XX:+UseParallelGC -cp /tools/tla2tools.jar tlc2.TLC \
  -workers "${WORKERS:-4}" -deadlock -metadir /tmp/st "$@" -config "/spec/$cfg" /spec/DriftSnapshot.tla \
  | tee "out/$name.txt"
