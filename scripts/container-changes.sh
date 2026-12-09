#!/usr/bin/env bash
# Prints the files changed between two commits that can change what runs on
# ECS: the code and data built into the Docker images, the Dockerfile, go.mod
# and the CI/CD workflow. Prints nothing when only documentation, scripts,
# Terraform, the command-line client or local-only files changed. (Terraform
# changes to the task definitions are found on ECS itself by the deploy job.)
#
#   scripts/container-changes.sh FROM [TO]      TO defaults to HEAD
#
# Used by the deploy job in .github/workflows/ci-cd.yml to skip the rollout
# when the containers would come out the same.
set -euo pipefail

if [ $# -lt 1 ] || [ $# -gt 2 ]; then
  echo "usage: $0 FROM [TO]" >&2
  exit 2
fi

# -z keeps unusual file names exact; --no-renames lists both sides of a move,
# so a file moved out of a built folder still counts as a change there.
git diff -z --name-only --no-renames "$1" "${2:-HEAD}" -- |
  while IFS= read -r -d '' f; do
    case "$f" in
      docs/* | scripts/* | infra/* | cmd/client/*) ;; # never built into an image
      */*) printf '%s\n' "$f" ;;                       # code, data, the workflow, anything new
      *.md | .gitignore | docker-compose.yml) ;;       # top-level docs, local-only files
      *) printf '%s\n' "$f" ;;                         # Dockerfile, .dockerignore, go.mod, go.sum, ...
    esac
  done
