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

/* sha256.h: a small SHA-256 (FIPS 180-4) for the workload digest check. */
#ifndef VRTG_SHA256_H
#define VRTG_SHA256_H

#include <stddef.h>
#include <stdint.h>

struct vrtg_sha256 {
	uint32_t h[8];
	uint64_t len;
	uint8_t buf[64];
	size_t nbuf;
};

void vrtg_sha256_init(struct vrtg_sha256 *s);
void vrtg_sha256_update(struct vrtg_sha256 *s, const void *data, size_t n);
void vrtg_sha256_final(struct vrtg_sha256 *s, uint8_t out[32]);

#endif
