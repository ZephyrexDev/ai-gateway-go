#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
# A throwaway Postgres on a Unix socket for the pgusage integration test.
#   pg-test-db.sh start DIR   initdb + start under DIR, print the DSN for AI_GATEWAY_PG_TEST_DSN
#   pg-test-db.sh stop DIR    stop it and remove DIR
# Runs as a non-root user (initdb refuses root); in a root CI container use
#   runuser -u postgres -- bash -s start DIR < scripts/pg-test-db.sh
set -euo pipefail
cmd=${1:?start|stop} dir=${2:?DIR}
bin=$(ls -d /usr/lib/postgresql/*/bin 2>/dev/null | sort -V | tail -1)
[ -n "$bin" ] || { echo "no /usr/lib/postgresql/*/bin" >&2; exit 1; }
case $cmd in
start)
	rm -rf "$dir"
	mkdir -p "$dir"
	"$bin/initdb" -D "$dir/data" -A trust -U postgres >/dev/null
	"$bin/pg_ctl" -D "$dir/data" -l "$dir/log" -w -o "-k $dir -c listen_addresses=" start >/dev/null
	echo "host=$dir user=postgres dbname=postgres"
	;;
stop)
	"$bin/pg_ctl" -D "$dir/data" -m fast -w stop >/dev/null 2>&1 || true
	rm -rf "$dir"
	;;
*)
	echo "usage: $0 start|stop DIR" >&2
	exit 2
	;;
esac
