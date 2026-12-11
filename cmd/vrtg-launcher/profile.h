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
 * profile.h: the shape of the compiled profile table. The data is generated
 * from the Go profiles (internal/agent/launcher/profile) into
 * profiles_gen.h; nothing about a profile is read at run time.
 */
#ifndef VRTG_PROFILE_H
#define VRTG_PROFILE_H

#include <stddef.h>
#include <stdint.h>

#define VRTG_FD_REGULAR 1
#define VRTG_FD_PIPE 2
#define VRTG_FD_SOCKET 3 /* a listening AF_UNIX stream socket */
#define VRTG_FD_DIR 4    /* a directory, read-only: a Landlock rule beneath it */

#define VRTG_GROUP_NONE 0
#define VRTG_GROUP_KVM 1 /* the helper's --sgid: the group of /dev/kvm */

#define VRTG_SLOT_DECIMAL 1
#define VRTG_SLOT_ENUM 2

/* One profile file descriptor (3, 4, ... in order). */
struct vrtg_fd {
	uint8_t kind;      /* VRTG_FD_* */
	uint8_t access;    /* O_RDONLY, O_WRONLY or O_RDWR */
	uint64_t landlock; /* rights of the rule keyed on it (0: none) */
};

/* One typed parameter, given as --p-<name>=<value>. */
struct vrtg_slot {
	const char *name;
	uint8_t type; /* VRTG_SLOT_* */
	uint64_t min, max;
	const char *const *values;
	uint8_t nvalues;
};

/* One argv element: a literal, followed by a slot's value when slot >= 0,
 * then the suffix (NULL: none). */
struct vrtg_arg {
	const char *literal;
	int8_t slot;
	const char *suffix;
};

/* One rlimit (soft = hard): a fixed value, or (slot << shift) + value for a
 * decimal slot. */
struct vrtg_rlimit {
	uint8_t resource;
	int8_t slot;
	uint64_t value;
	uint8_t shift;
};

/* One asset: a file the launcher opens from its compiled path, verifies
 * like the workload (mode 0644 or 0444) and hands to the workload at the
 * fd after the profile's. */
struct vrtg_asset {
	const char *path;
	const char *base; /* its last component (the test build's lookup) */
	const uint8_t (*digests)[32];
	uint8_t ndigests;
	uint64_t landlock; /* rights of the rule keyed on its fd */
};

/* One Landlock rule on a fixed path. */
struct vrtg_path_rule {
	const char *path;
	uint64_t rights;
};

/* One profile. */
struct vrtg_profile {
	const char *name;
	uint16_t version, id;
	const char *workload;      /* compiled absolute path */
	const char *workload_base; /* its last component */
	const uint8_t (*digests)[32];
	uint8_t ndigests;
	const struct vrtg_fd *fds;
	uint8_t nfds;
	const struct vrtg_asset *assets;
	uint8_t nassets;
	uint8_t group; /* VRTG_GROUP_* */
	const struct vrtg_slot *slots;
	uint8_t nslots;
	const struct vrtg_arg *argv;
	uint8_t nargv;
	const char *const *env;
	uint8_t nenv;
	const struct vrtg_rlimit *rlimits;
	uint8_t nrlimits;
	uint8_t landlock_required;
	const struct vrtg_path_rule *paths;
	uint8_t npaths;
	const uint8_t *filter; /* struct sock_filter array */
	uint16_t filter_len;   /* instructions */
	const uint8_t *filter_sha256;
};

#endif
