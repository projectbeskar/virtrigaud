#!/usr/bin/env bash
# Copyright 2026.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Testbed qualification of a real object store for the external authority
# log of the fencing authority (development builds only). It runs ONLY
# inside a disposable testbed virtual machine, against a disposable S3 store
# in it (for example a single-node MinIO started for the run), never on a
# shared host and never against a store that holds anything else.
#
# SIDE EFFECTS (none of them can be undone before the retention ends):
#   - creates a new bucket named virtrigaud-authlog-testbed-<epoch>-<pid> with
#     object lock and versioning enabled;
#   - writes WORM objects into it under COMPLIANCE retention: a qualification
#     probe (one day) and authority log records (MinLogRetention, a year and
#     a day). Nobody, the store's administrator included, can delete them
#     before then; destroying the testbed VM and its disk is the way out;
#   - places one delete marker (a DELETE without a version id) and, at the
#     end, an expiring lifecycle rule on the bucket, to check that the log
#     notices both.
#
# Guards: it refuses to run unless systemd-detect-virt reports a virtual
# machine, AUTHLOG_TESTBED_CONFIRM=disposable-testbed-writes-worm-objects is
# set, the endpoint's host is listed in AUTHLOG_TESTBED_ALLOWED_HOSTS (an
# explicit allow-list the operator writes for this testbed), the MinIO client
# (mc) and the compiled test binary are present, and the bucket does not
# exist yet. It never deletes anything.
#
# Usage: authority-log-testbed.sh
#   AUTHLOG_TESTBED_ENDPOINT       http(s)://host:port of the disposable store
#   AUTHLOG_TESTBED_ACCESS_KEY     its administrator access key
#   AUTHLOG_TESTBED_SECRET_KEY     its administrator secret key
#   AUTHLOG_TESTBED_ALLOWED_HOSTS  space-separated hosts the endpoint may name
#   AUTHLOG_TEST                   compiled test binary (default ./fencing.test), built with
#                                  go test -c -tags virtrigaud_testbed -o fencing.test ./internal/fencing
#
# What it covers: the full qualification (object lock, no GOVERNANCE default,
# versioning, no expiring lifecycle rule, atomic create-if-absent,
# read-after-write, COMPLIANCE retention at the write, the version listing,
# extend-only retention, extension), signed records appended by conditional
# create and read back, a taken position refused, a delete marker listed and
# jamming the log as masking a valid record, the store's answer to a
# conditional create over a delete marker (logged; stores differ), and an
# expiring lifecycle rule refused by the configuration check.
set -euo pipefail

die() { echo "authority-log-testbed: refusing to run: $*" >&2; exit 2; }

command -v systemd-detect-virt >/dev/null 2>&1 || die "systemd-detect-virt not found"
systemd-detect-virt --vm -q || die "not inside a virtual machine"
[ "${AUTHLOG_TESTBED_CONFIRM:-}" = disposable-testbed-writes-worm-objects ] ||
	die "set AUTHLOG_TESTBED_CONFIRM=disposable-testbed-writes-worm-objects to confirm the store is disposable"
: "${AUTHLOG_TESTBED_ENDPOINT:?set AUTHLOG_TESTBED_ENDPOINT}"
: "${AUTHLOG_TESTBED_ACCESS_KEY:?set AUTHLOG_TESTBED_ACCESS_KEY}"
: "${AUTHLOG_TESTBED_SECRET_KEY:?set AUTHLOG_TESTBED_SECRET_KEY}"
: "${AUTHLOG_TESTBED_ALLOWED_HOSTS:?set AUTHLOG_TESTBED_ALLOWED_HOSTS}"
AUTHLOG_TEST=${AUTHLOG_TEST:-./fencing.test}

case "$AUTHLOG_TESTBED_ENDPOINT" in
http://* | https://*) ;;
*) die "the endpoint must be an http:// or https:// URL" ;;
esac
hostport=${AUTHLOG_TESTBED_ENDPOINT#*://}
hostport=${hostport%%/*}
host=${hostport%:*}
allowed=no
for h in $AUTHLOG_TESTBED_ALLOWED_HOSTS; do
	[ "$h" = "$host" ] && allowed=yes
done
[ "$allowed" = yes ] || die "the endpoint's host is not in AUTHLOG_TESTBED_ALLOWED_HOSTS"
command -v mc >/dev/null 2>&1 || die "the MinIO client (mc) is not installed"
[ -x "$AUTHLOG_TEST" ] || die "the test binary $AUTHLOG_TEST is missing (see Usage)"

bucket="virtrigaud-authlog-testbed-$(date +%s)-$$"
alias="authlogtb$$"
export MC_CONFIG_DIR
MC_CONFIG_DIR=$(mktemp -d)
trap 'rm -rf -- "$MC_CONFIG_DIR"' EXIT
# mc reads the alias from MC_HOST_<alias> in its environment: the
# credentials are never on a command line (keys with URL-reserved
# characters must be percent-encoded by the operator).
scheme=${AUTHLOG_TESTBED_ENDPOINT%%://*}
export "MC_HOST_${alias}=${scheme}://${AUTHLOG_TESTBED_ACCESS_KEY}:${AUTHLOG_TESTBED_SECRET_KEY}@${hostport}"
if mc stat "$alias/$bucket" >/dev/null 2>&1; then
	die "the bucket already exists"
fi
mc mb --with-lock "$alias/$bucket"
mc version enable "$alias/$bucket" >/dev/null

echo "authority-log-testbed: qualifying and running the log on a new bucket"
AUTHLOG_TESTBED_CONFIRM=disposable-testbed-writes-worm-objects \
	AUTHLOG_TESTBED_ENDPOINT="$AUTHLOG_TESTBED_ENDPOINT" AUTHLOG_TESTBED_BUCKET="$bucket" \
	AUTHLOG_TESTBED_ACCESS_KEY="$AUTHLOG_TESTBED_ACCESS_KEY" AUTHLOG_TESTBED_SECRET_KEY="$AUTHLOG_TESTBED_SECRET_KEY" \
	"$AUTHLOG_TEST" -test.run '^TestAuthorityLogTestbed$' -test.v

echo "authority-log-testbed: an expiring lifecycle rule must make the store unqualified"
mc ilm rule add --expire-days 1 "$alias/$bucket" >/dev/null
out=$(AUTHLOG_TESTBED_CONFIRM=disposable-testbed-writes-worm-objects \
	AUTHLOG_TESTBED_ENDPOINT="$AUTHLOG_TESTBED_ENDPOINT" AUTHLOG_TESTBED_BUCKET="$bucket" \
	AUTHLOG_TESTBED_ACCESS_KEY="$AUTHLOG_TESTBED_ACCESS_KEY" AUTHLOG_TESTBED_SECRET_KEY="$AUTHLOG_TESTBED_SECRET_KEY" \
	"$AUTHLOG_TEST" -test.run '^TestAuthorityLogTestbed$' 2>&1) && {
	echo "authority-log-testbed: FAIL: the store still qualifies with an expiring lifecycle rule" >&2
	exit 1
}
case "$out" in
*"lifecycle rule"*) ;;
*)
	echo "authority-log-testbed: FAIL: the second run failed for another reason than the lifecycle rule" >&2
	exit 1
	;;
esac
echo "authority-log-testbed: PASS (bucket $bucket keeps its WORM objects until their retention ends)"
