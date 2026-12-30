#!/usr/bin/env bash
# The Go modules' build, vet and tests in shards, for CI's go job.
#
# One job that built, vetted and tested the eleven modules in turn took
# most of an hour, the root module's tests most of that: go test runs a
# module's packages a few at a time, and one package, internal/sqlmigrate,
# ran on alone for a quarter of an hour after the rest. The go job runs
# the shards in jobs of their own instead, and this script says what a
# shard runs, so that the shards together run what the one loop ran
# (`make go-build go-vet go-test` still runs it whole).
#
# Usage:
#   scripts/go-test-shard.sh <shard>          # run the shard
#   scripts/go-test-shard.sh --print <shard>  # print the packages it tests
#   scripts/go-test-shard.sh --shards         # print the shards' names
#
# The shards:
#   sqlmigrate, loader, generators-rust, generators, cli
#             the root module's tests under the directories named below;
#             generators has what generator-N, generators-rust and
#             generators-servergen-N leave;
#   generator-1 .. generator-N
#             the tests of the one package internal/generator, dealt out
#             among GENERATOR_PARTS shards in the order go test -list
#             prints them;
#   generators-servergen-1 .. generators-servergen-N
#             the tests of the one package internal/generator/servergen,
#             shared among SERVERGEN_PARTS shards by how long they take
#             (SERVERGEN_SECONDS);
#   modules   the tests of the ten other modules;
#   rest      go build and go vet of every module, then the tests of every
#             root package no other shard names. A new package lands here,
#             and none is left out. It builds every module, so its build
#             cache is the one CI saves for the others to start from.
#
# A named shard whose patterns match no package fails the script: the
# directory moved, and its tests would run in rest unnoticed.
#
# GO_TEST_TIMEOUT (go test's default when unset) and GO_TEST_SHORT (false)
# are the go job's. CGO_LDFLAGS is the caller's to set (the Makefile and
# the go job say how).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

# The modules beside the root one, as the Makefile's GO_MODULES has them
# less the three that link an archive of their own, which have jobs of
# their own (versiongraph; rules-go runs runtime/rules/go and
# runtime/rules-handler/go).
MODULES="ir runtime/schema/go runtime/http/go runtime/formulas/go runtime/migrate/go extensions/gcp extensions/gke extensions/cloudflare extensions/tailscale extensions/embedded extensions/resolvers extensions/keyauth extensions/lake extensions/oidc extensions/kubernetes extensions/workerd extensions/pulumi extensions/topcoat cmd/superschematic cmd/superschematic-net-tailscale"

# The full tier's generator tests compile and run generated Go, Rust and
# TypeScript modules, and one shard of them all outgrew its job: on a
# four-core runner the packages' cargo builds queue on one target
# directory, and internal/generator, whose tests run one at a time, went
# past go test's ninety minutes in the release candidate of 23935c028
# (#1150), its tests having doubled in the two weeks before. A shard is a
# runner of its own, with its own cores and its own target directory, so
# the generator packages run in six: internal/generator in
# GENERATOR_PARTS parts; rustgen, rustrestgen and rustsdkgen, whose tests
# are mostly cargo builds, in generators-rust; servergen, the longest of
# the others, in SERVERGEN_PARTS parts, since beside them it took fifty-eight
# minutes on one runner and passed the ninety on a slower one, and on a
# runner of its own still took fifty-five to eighty; and the rest of
# internal/generator/... in generators. cli has a shard of its own: its
# stack dev tests wait a fixed time for the servers they build with
# cargo build --release, and beside servergen and ormgen on four cores
# TestStackDevRunsARustServer ran out of its ten minutes.
GENERATOR_PARTS=2
GENERATOR_PACKAGE=./internal/generator

SERVERGEN_PARTS=2
SERVERGEN_PACKAGE=./internal/generator/servergen

# The servergen tests that take ten seconds or more in the full tier, and
# the seconds each took: go test -v's on 2026-12-29 at b1ce71642, on four
# cores of a Mac from empty target directories, since CI's log has the
# package's time alone. They are weights to share the tests out by, so
# what matters is their size beside one another and not a runner's speed,
# and they are rough: the first test that needs a crate pays for its build.
# The two parts they give took 28 and 30 minutes there. The other tests
# take under a second each on average. Add a test here that compiles a
# generated crate or builds an image, or its shard grows unnoticed.
SERVERGEN_SECONDS="
392 TestTheTypeScriptDockerfileBuildsAnImageThatServes
270 TestRustFormulasServerSettlesOnPostgres
240 TestRustFormulasServerSettlesOnSQLite
222 TestRustServerModerates
205 TestTheRustJobAndWorkerDockerfilesBuildImagesThatRun
156 TestRustJobAndWorkerRunOnPostgres
156 TestTheRustDockerfileBuildsAnImageThatServes
129 TestRustContentAddressedBucketCompiles
127 TestTenancyRustServerAndWorkerCargoCheck
108 TestAppEntrypointCompiles
106 TestImporterServerAndWorkerInTenants
83 TestImporterServerAndWorker
82 TestRustServerErases
80 TestTypeScriptEventSinksBehaviorWorkerEntrypoint
79 TestTheDockerfileWithImageAdditionsBuildsAnImageThatServes
74 TestRustIdentityServerRunsMcpTasksOnSQLite
72 TestGoRustTableDeriverOnSQLite
67 TestEmbeddedBinaryServesTheUserModel
54 TestEmbeddedCrateBuilds
49 TestRustEntrypointCompilesAndServes
46 TestEmbeddedCrateWithABehaviorWorker
44 TestRustWiringRunsOnSQLite
40 TestEntrypointCompilesAndServes
38 TestTypeScriptDurableMCPTasksServe
32 TestRustTableOperationsServerBuilds
30 TestRustSchedulesBehaviorWorkerEntrypoint
24 TestRustTableOperationsServerOpensItsFieldKeys
24 TestRustWiringRunsOnPostgres
22 TestRustServerServesItsMCPEndpoint
21 TestTheReleaseDockerfileBuildsAnImageThatServes
20 TestRustBehaviorWorkerEntrypointOnSQLite
16 TestGoIdempotentServerRunsAnOperationOnce
16 TestTypeScriptCollaborativeServerPublishesSignals
16 TestTypeScriptServersBuildInAnyOutputRoot
14 TestGoOperationsActAsTheirCallerAndWorkersAsTheSystem
12 TestALocalGoBuildLinksTheArchivesTheReleaseFetches
12 TestRustServersBuildInAnyOutputRoot
12 TestTypeScriptCronEntrypointCompilesAndBundles
11 TestCloudSQLEntrypointConnectsBothWays
10 TestIdentityEntrypointServes
10 TestMemoryStoresOnRedis
"

# numbered_shards prints <name>-1 to <name>-<parts>.
numbered_shards() {
  local i
  for i in $(seq 1 "$2"); do echo "$1-$i"; done
}

NAMED="sqlmigrate loader $({
  numbered_shards generator "$GENERATOR_PARTS"
  numbered_shards generators-servergen "$SERVERGEN_PARTS"
} | tr '\n' ' ')generators-rust generators cli"
SHARDS="$NAMED modules rest"

# patterns prints a named shard's package patterns in the root module.
patterns() {
  case "$1" in
    sqlmigrate) echo "./internal/sqlmigrate/..." ;;
    loader) echo "./loader/... ./registry/... ./internal/loader/... ./internal/registry/..." ;;
    generator-*) echo "$GENERATOR_PACKAGE" ;;
    generators-rust) echo "./internal/generator/rustgen/... ./internal/generator/rustrestgen/... ./internal/generator/rustsdkgen/..." ;;
    generators-servergen-*) echo "$SERVERGEN_PACKAGE" ;;
    generators) echo "./internal/generator/..." ;;
    cli) echo "./cli/..." ;;
    *) return 1 ;;
  esac
}

# pattern_packages prints a named shard's packages before any carve-out,
# and fails when one of its patterns matches none.
pattern_packages() {
  local pattern found
  for pattern in $(patterns "$1"); do
    found="$(go list "$pattern" 2>/dev/null || true)"
    if [ -z "$found" ]; then
      echo "go-test-shard: shard $1 names $pattern, which matches no package" >&2
      return 1
    fi
    echo "$found"
  done
}

# named_packages prints a named shard's packages. generators is what its
# patterns match less what generator-N, generators-rust and
# generators-servergen-N take.
named_packages() {
  if [ "$1" != "generators" ]; then
    pattern_packages "$1"
    return
  fi
  local all carved
  all="$(pattern_packages generators)" || return 1
  carved="$(pattern_packages generator-1 && pattern_packages generators-rust && pattern_packages generators-servergen-1)" || return 1
  comm -23 <(echo "$all" | LC_ALL=C sort -u) <(echo "$carved" | LC_ALL=C sort -u)
}

# package_tests prints the top-level tests of a package, in the order go
# test -list prints them.
package_tests() {
  local listed
  listed="$(go test -list '^Test' "$1" | grep -E '^Test')" || {
    echo "go-test-shard: go test -list $1 listed no test" >&2
    return 1
  }
  echo "$listed"
}

# generator_tests prints the top-level tests of internal/generator that
# shard generator-<part> runs: every GENERATOR_PARTS-th of go test -list's,
# from the part-th. Neighbours in a file are often alike (a Go and a Rust
# server of one fixture), so dealing them out keeps the parts alike.
generator_tests() {
  local part="$1" listed
  listed="$(package_tests "$GENERATOR_PACKAGE")" || return 1
  echo "$listed" | awk -v parts="$GENERATOR_PARTS" -v part="$part" '(NR - 1) % parts == part - 1'
}

# servergen_tests prints the top-level tests of internal/generator/servergen
# that shard generators-servergen-<part> runs. The tests SERVERGEN_SECONDS
# names go first, the longest first, then the others at a second each, and
# each goes to the part with the least time so far. A test nobody timed
# lands in one part, and none is left out. A name in SERVERGEN_SECONDS that
# the package has no test of fails the script: the test was renamed or
# removed, and its time counts for nothing.
servergen_tests() {
  local part="$1" listed
  listed="$(package_tests "$SERVERGEN_PACKAGE")" || return 1
  awk -v parts="$SERVERGEN_PARTS" -v part="$part" '
    function give(name, cost,   i, least) {
      least = 1
      for (i = 2; i <= parts; i++) if (total[i] < total[least]) least = i
      total[least] += cost
      if (least == part) print name
    }
    NR == FNR { if (NF) { timed[++n] = $2; seconds[$2] = $1 }; next }
    { listed[$1] = 1; order[++m] = $1 }
    END {
      for (i = 1; i <= n; i++) if (!(timed[i] in listed)) {
        print "go-test-shard: SERVERGEN_SECONDS names " timed[i] ", which is no test of servergen" > "/dev/stderr"
        exit 1
      }
      for (i = 1; i <= n; i++) give(timed[i], seconds[timed[i]])
      for (i = 1; i <= m; i++) if (!(order[i] in seconds)) give(order[i], 1)
    }' <(echo "$SERVERGEN_SECONDS" | LC_ALL=C sort -k1,1nr -k2) <(echo "$listed")
}

# run_part runs the tests named on stdin, part $2 of $3 of the package $1.
run_part() {
  local tests
  tests="$(cat)"
  if [ -z "$tests" ]; then
    echo "go-test-shard: $shard has no test of $1" >&2
    return 1
  fi
  echo "==> go test . ($1, part $2 of $3: $(echo "$tests" | wc -l | tr -d ' ') tests)"
  go_test -run "^($(echo "$tests" | paste -sd'|' -))\$" "$1"
}

# rest_packages prints the root packages no named shard has.
rest_packages() {
  local shard named
  named="$(for shard in $NAMED; do named_packages "$shard"; done)"
  comm -23 <(go list ./... | LC_ALL=C sort -u) <(echo "$named" | LC_ALL=C sort -u)
}

packages() {
  case "$1" in
    rest) rest_packages ;;
    modules)
      local m
      for m in $MODULES; do (cd "$m" && go list ./...); done
      ;;
    *) named_packages "$1" ;;
  esac
}

go_test() {
  go test -count=1 ${GO_TEST_TIMEOUT:+-timeout "$GO_TEST_TIMEOUT"} -short="${GO_TEST_SHORT:-false}" "$@"
}

print=0
if [ "${1:-}" = "--shards" ]; then
  for shard in $SHARDS; do echo "$shard"; done
  exit 0
fi
if [ "${1:-}" = "--print" ]; then
  print=1
  shift
fi
shard="${1:-}"
case " $SHARDS " in
  *" $shard "*) ;;
  *)
    echo "usage: scripts/go-test-shard.sh [--print] <shard>, a shard one of: $SHARDS" >&2
    exit 2
    ;;
esac

if [ "$print" = "1" ]; then
  packages "$shard"
  exit 0
fi

case "$shard" in
  modules)
    for m in $MODULES; do
      echo "==> go test $m"
      (cd "$m" && go_test ./...)
    done
    ;;
  generator-*)
    part="${shard#generator-}"
    tests="$(generator_tests "$part")"
    run_part "$GENERATOR_PACKAGE" "$part" "$GENERATOR_PARTS" <<<"$tests"
    ;;
  generators-servergen-*)
    part="${shard#generators-servergen-}"
    tests="$(servergen_tests "$part")"
    run_part "$SERVERGEN_PACKAGE" "$part" "$SERVERGEN_PARTS" <<<"$tests"
    ;;
  rest)
    for m in . $MODULES; do
      echo "==> go build, go vet $m"
      (cd "$m" && go build ./... && go vet ./...)
    done
    echo "==> go test . (the packages no other shard names)"
    # shellcheck disable=SC2046 # one argument a package
    go_test $(rest_packages)
    ;;
  *)
    echo "==> go test . ($(patterns "$shard"))"
    # shellcheck disable=SC2046 # one argument a package
    go_test $(named_packages "$shard")
    ;;
esac
