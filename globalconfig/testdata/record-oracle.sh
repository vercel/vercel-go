#!/bin/sh
set -eu

here=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
STORAGE_CHECKOUT=${STORAGE_CHECKOUT:-"$HOME/github.com/vercel/storage"}
export STORAGE_CHECKOUT
revision=8b782e8051680dd933a73f35a5eae438e86f98e7
if [ "$(git -C "$STORAGE_CHECKOUT" rev-parse HEAD)" != "$revision" ]; then
  echo "storage checkout must be at $revision" >&2
  exit 1
fi
if [ -n "$(git -C "$STORAGE_CHECKOUT" status --porcelain -- packages/global-config packages/global-config-fs)" ]; then
  echo 'storage oracle packages must be clean' >&2
  exit 1
fi
exec node --no-warnings=ExperimentalWarning --experimental-strip-types --loader "$here/oracle-loader.mjs" "$here/record-oracle.mjs" "$@"
