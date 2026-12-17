#!/usr/bin/env bash
# Pull a Docker Hub image for a CI job and print the reference it pulled,
# for the job's docker run:
#
#   image="$(scripts/ci-pull-image.sh "postgres:${POSTGRES_VERSION}-alpine")"
#
# It tries mirror.gcr.io, Google's public cache of Docker Hub, then Docker
# Hub itself, five rounds with a growing pause between them. Either source
# alone has failed GitHub's hosted runners: on 2026-12-16 Docker Hub refused
# them ("authentication required - incorrect username or password") and
# mirror.gcr.io answered some pulls 429 Too Many Requests.
#
# The pull's own output goes to stderr, so stdout holds only the reference.
set -euo pipefail

if [ "$#" -ne 1 ]; then
  echo "usage: $0 IMAGE[:TAG]" >&2
  exit 2
fi

image=$1
case "$image" in
  */*) path=$image ;;
  *) path=library/$image ;;
esac

for round in 1 2 3 4 5; do
  for ref in "mirror.gcr.io/$path" "docker.io/$path"; do
    if docker pull --quiet "$ref" >&2; then
      echo "$ref"
      exit 0
    fi
    echo "ci-pull-image: round $round: could not pull $ref" >&2
  done
  if [ "$round" -lt 5 ]; then
    sleep $((round * 10))
  fi
done

echo "ci-pull-image: could not pull $image from mirror.gcr.io or Docker Hub" >&2
exit 1
