#!/bin/bash
# Runs the new build's `emissio backfill-x-ids` on the live database, after
# the guard-check and before anything is installed.
#
#   backfill-x-ids-before-install.sh BINARY DATABASE USER DIR [ENVFILE]
#
# An X verification is keyed on the X account's numeric id. A verified X row
# that records none cannot be told apart from a new request by the same X
# account under another name, and while any is left, every new X
# verification waits for a reviewer. This step gives such rows their ids,
# read again from their posts, before the new revision starts. It opens the
# database as the new build does on start (adding the column and its index,
# which the running revision ignores), as USER, never as root, from a copy
# of BINARY in DIR that is removed again. EMISSIO_X is taken from ENVFILE
# when that sets it. It prints each row it filled and each one a reviewer
# must look at (a post X no longer serves, an id already vouching for
# another row: withdraw one); those do not stop the deploy. A database it
# cannot open does: it exits non-zero, and the install stops with the old
# revision running. A box with no database yet has nothing to fill.
set -euo pipefail

if [ $# -lt 4 ] || [ $# -gt 5 ]; then
    echo "usage: $0 BINARY DATABASE USER DIR [ENVFILE]" >&2
    exit 2
fi
bin=$1 db=$2 user=$3 dir=$4 envfile=${5:-}

if [ ! -e "$db" ]; then
    echo "no database at $db yet: nothing to fill"
    exit 0
fi

xbase=()
if [ -n "$envfile" ] && [ -r "$envfile" ]; then
    line=$(grep -E '^EMISSIO_X=' "$envfile" | tail -n 1 || true)
    if [ -n "$line" ]; then
        xbase=("$line")
    fi
fi

run="$dir/emissio.backfill"
trap 'rm -f "$run"' EXIT
install -m 755 "$bin" "$run"

if [ "$(id -un)" = "$user" ]; then
    as_user=()
else
    as_user=(runuser -u "$user" --)
fi
if ! ${as_user[@]+"${as_user[@]}"} env EMISSIO_DB="$db" ${xbase[@]+"${xbase[@]}"} "$run" backfill-x-ids; then
    echo "backfill-x-ids could not run on the database: the new revision is not installed." >&2
    exit 1
fi
