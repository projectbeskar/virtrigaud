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
 * mutations.h: every VRTG_MUT_* macro switches one launcher check off. Each
 * is accepted only in a mutation build (VRTG_MUTATION), which is a test
 * build, and never in the shipped build. A Go test fails when a VRTG_MUT_
 * macro used anywhere in the launcher's sources has no refusal here, and
 * hack/launcher.sh check compiles the shipped build once per macro and
 * expects each compile to fail.
 */
#ifndef VRTG_MUTATIONS_H
#define VRTG_MUTATIONS_H

#if defined(VRTG_MUTATION) && !defined(VRTG_LAUNCHER_TEST_BUILD)
#error "a mutation build is a test build"
#endif
#if defined(VRTG_LAUNCHER_SHIPPED) && (defined(VRTG_LAUNCHER_TEST_BUILD) || defined(VRTG_MUTATION))
#error "the shipped launcher build never carries the test build or a mutation"
#endif

#if defined(VRTG_MUT_GATE_LATE) && !defined(VRTG_MUTATION)
#error "VRTG_MUT_GATE_LATE outside a mutation build"
#endif
#if defined(VRTG_MUT_STEP0_CREDS) && !defined(VRTG_MUTATION)
#error "VRTG_MUT_STEP0_CREDS outside a mutation build"
#endif
#if defined(VRTG_MUT_STEP0_FDS) && !defined(VRTG_MUTATION)
#error "VRTG_MUT_STEP0_FDS outside a mutation build"
#endif
#if defined(VRTG_MUT_STEP2_RANGE) && !defined(VRTG_MUTATION)
#error "VRTG_MUT_STEP2_RANGE outside a mutation build"
#endif
#if defined(VRTG_MUT_STEP3_DIGEST) && !defined(VRTG_MUTATION)
#error "VRTG_MUT_STEP3_DIGEST outside a mutation build"
#endif
#if defined(VRTG_MUT_STEP3_ASSET) && !defined(VRTG_MUTATION)
#error "VRTG_MUT_STEP3_ASSET outside a mutation build"
#endif
#if defined(VRTG_MUT_STEP2_SGID) && !defined(VRTG_MUTATION)
#error "VRTG_MUT_STEP2_SGID outside a mutation build"
#endif
#if defined(VRTG_MUT_STEP0_SOCKET) && !defined(VRTG_MUTATION)
#error "VRTG_MUT_STEP0_SOCKET outside a mutation build"
#endif
#if defined(VRTG_MUT_STEP4_SETSID) && !defined(VRTG_MUTATION)
#error "VRTG_MUT_STEP4_SETSID outside a mutation build"
#endif
#if defined(VRTG_MUT_STEP4_SIGNALS) && !defined(VRTG_MUTATION)
#error "VRTG_MUT_STEP4_SIGNALS outside a mutation build"
#endif
#if defined(VRTG_MUT_STEP5_CLOEXEC) && !defined(VRTG_MUTATION)
#error "VRTG_MUT_STEP5_CLOEXEC outside a mutation build"
#endif
#if defined(VRTG_MUT_STEP13_LANDLOCK) && !defined(VRTG_MUTATION)
#error "VRTG_MUT_STEP13_LANDLOCK outside a mutation build"
#endif
#if defined(VRTG_MUT_STEP16_OUTGOING) && !defined(VRTG_MUTATION)
#error "VRTG_MUT_STEP16_OUTGOING outside a mutation build"
#endif
#if defined(VRTG_MUT_STEP17_REPORT) && !defined(VRTG_MUTATION)
#error "VRTG_MUT_STEP17_REPORT outside a mutation build"
#endif
#if defined(VRTG_MUT_WRITE_ONLY_R) && !defined(VRTG_MUTATION)
#error "VRTG_MUT_WRITE_ONLY_R outside a mutation build"
#endif

#endif
