// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package config

import "errors"

func vmAccessSupported() bool                          { return false }
func createVMAccess(_, _, _ string) (*VMAccess, error) { return nil, errors.ErrUnsupported }
func checkVMAccess(string) error                       { return errors.ErrUnsupported }
