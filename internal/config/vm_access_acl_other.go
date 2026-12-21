// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build unix && !darwin

package config

// CheckExtendedACL is a no-op on Unix systems without Darwin extended ACLs.
func CheckExtendedACL(int) error { return nil }

func checkVMAccessACL(int) error { return nil }
