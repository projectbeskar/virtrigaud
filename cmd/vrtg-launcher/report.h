/*
 * Copyright 2026.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

/*
 * report.h: the launcher's fixed-size report record, written to the report
 * pipe. A ready record (kind 1) is written once every step up to the
 * seccomp load has succeeded; an error record (kind 2) names the failing
 * step and its errno, and the launcher then exits 127. A ready record
 * followed by the pipe's end means only that the exec was attempted and no
 * error was reported (the pipe is close-on-exec; a launcher that died after
 * the ready record looks the same), so the helper corroborates it with the
 * process's state; a ready record followed by an error record for step 17
 * means the exec failed. filter_sha256 names the filter the launcher was
 * compiled to load. Little-endian; decoded by
 * internal/agent/launcher/report.
 */
#ifndef VRTG_REPORT_H
#define VRTG_REPORT_H

#include <stddef.h>
#include <stdint.h>

#define VRTG_REPORT_MAGIC 0x4c545256u /* "VRTL" */
#define VRTG_REPORT_FORMAT 1
#define VRTG_REPORT_READY 1
#define VRTG_REPORT_ERROR 2
#define VRTG_REPORT_FLAG_TEST_BUILD 1u

struct vrtg_report {
	uint32_t magic;
	uint16_t format;
	uint16_t kind;
	uint32_t step;
	int32_t err;
	uint32_t launcher_version;
	uint16_t profile_id;
	uint16_t profile_version;
	uint8_t filter_sha256[32];
	uint32_t landlock_abi; /* enforced; 0 = none */
	uint32_t uid;
	uint32_t gid;
	uint32_t ngroups;
	uint32_t rlimits_applied; /* bit per RLIMIT_* resource */
	uint32_t cap_last_cap;
	uint32_t nfds;
	uint32_t flags;
	uint32_t sgid;    /* the supplementary group (ngroups 1), else 0 */
	uint32_t nassets; /* the assets handed after the profile's fds */
	uint8_t reserved[32];
};

_Static_assert(sizeof(struct vrtg_report) == 128, "the report record is 128 bytes");
_Static_assert(offsetof(struct vrtg_report, filter_sha256) == 24, "report layout");
_Static_assert(offsetof(struct vrtg_report, landlock_abi) == 56, "report layout");
_Static_assert(offsetof(struct vrtg_report, sgid) == 88, "report layout");

#endif
