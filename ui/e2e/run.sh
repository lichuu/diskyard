#!/bin/sh
set -eu
DISKYARD_TEST_DIR=$(mktemp -d)
export DISKYARD_TEST_DIR
trap 'rm -rf -- "$DISKYARD_TEST_DIR"' EXIT
playwright test "$@"
