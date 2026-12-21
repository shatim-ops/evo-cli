// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package testrules

// inheritedErrorText only shrinks. Closes by 1.10 (D6: error and hint text
// in the CLI's language; cloud status envelopes only in internal/errors).
// File, function, kind and exact text identify each legacy occurrence;
// any new occurrence or stale entry fails the test.
var inheritedErrorText = map[string]int{}
