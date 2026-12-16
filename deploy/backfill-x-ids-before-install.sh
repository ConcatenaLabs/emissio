#!/bin/bash
# Runs the new build's `emissio backfill-x-ids` on the database, after
# the guard-check and stopping the service, before anything is installed.
#
#   backfill-x-ids-before-install.sh BINARY DATABASE USER DIR [ENVFILE]
#
# An X verification is keyed on the X account's numeric id. A verified X row
# that records none cannot be told apart from a new request by the same X
# account under another name, and while any is left, no X verification is
# approved. This step gives such rows their ids, read again from their posts,
# before the new revision starts. It opens the database as the build does on
# start, as USER, never as root, from a copy of BINARY in DIR that is removed
# again. EMISSIO_X is taken from ENVFILE when that sets it, with optional
# surrounding quotes stripped as systemd EnvironmentFile= does. It prints each
# row it filled and each one a reviewer must look at (a post X no longer
# serves, an id already vouching for another row: withdraw one); those do not
# stop the deploy. A database it cannot open or query does: it exits non-zero,
# and install-on-box.sh restarts the previous unit without installing. A box
# with no database yet has nothing to fill.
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
    line=$(grep -E '^[[:blank:]]*EMISSIO_X=' "$envfile" | tail -n 1 || true)
    if [ -n "$line" ]; then
        val=${line#*=}
        while [[ "$val" == [[:blank:]]* ]]; do val=${val#?}; done
        while [[ "$val" == *[[:blank:]] || "$val" == *$'\r' ]]; do val=${val%?}; done
        if [[ "$val" == \"*\" && ${#val} -ge 2 ]]; then
            val=${val#\"}
            val=${val%\"}
        elif [[ "$val" == \'*\' && ${#val} -ge 2 ]]; then
            val=${val#\'}
            val=${val%\'}
        fi
        xbase=("EMISSIO_X=$val")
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
