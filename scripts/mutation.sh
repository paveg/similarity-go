#!/usr/bin/env bash
# Runs gremlins mutation testing on one shard of the module, or on all of it.
#
#   scripts/mutation.sh [all|core|stats|tuning|rest] [extra gremlins flags...]
#
# Shards split internal/similarity, whose test suite every mutant there reruns, into
# three groups of similar run time, and put the packages with fast suites in a fourth.
# CI runs the shards as parallel jobs (.github/workflows/mutation.yml).
set -euo pipefail

shard="${1:-all}"
shift || true

sim='^internal/similarity/'
core="${sim}(detector|algorithm|parallel|weight_optimizer)\.go$"
stats="${sim}(statistical_validator|config_updater)\.go$"
tuning="${sim}(genetic_optimizer|codebase_benchmark|benchmark_data)\.go$"
rest='^(cmd|pkg|internal/(ast|config|worker))/'

# Never mutated: fixtures and test helpers.
excludes=('^testdata/' '^internal/testhelpers/')

case "$shard" in
all) ;;
core) excludes+=("$stats" "$tuning" "$rest") ;;
stats) excludes+=("$core" "$tuning" "$rest") ;;
tuning) excludes+=("$core" "$stats" "$rest") ;;
rest) excludes+=("$core" "$stats" "$tuning") ;;
*)
	echo "unknown shard: $shard (all|core|stats|tuning|rest)" >&2
	exit 2
	;;
esac

args=()
for pattern in "${excludes[@]}"; do
	args+=(--exclude-files "$pattern")
done

# One CPU per test run, one run per core: letting each run use every core oversubscribes
# the machine (core shard on 4 cores: 306s by default, 192s with --test-cpu 1).
exec gremlins unleash --test-cpu 1 "${args[@]}" "$@" .
