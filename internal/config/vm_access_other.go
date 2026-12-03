// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package config

import "errors"

var errPrivateFile = errors.New("owner-only VM access files require Unix")

func createVMAccess(_, _, _ string) (*VMAccess, error) { return nil, errPrivateFile }
func checkVMAccess(string) error                       { return errPrivateFile }
