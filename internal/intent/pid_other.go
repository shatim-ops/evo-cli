// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !linux && !darwin && !windows

package intent

import "time"

func processStartedAt(int) time.Time { return time.Time{} }
