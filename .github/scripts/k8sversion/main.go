// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

// k8sversion selects the initial cluster version and its upgrade target for CI.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/mk8s"
)

// Explicit three-part SemVer, matching the k8s_upgrade input contract.
const number = "(0|[1-9][0-9]*)"
const preID = "(?:0|[1-9][0-9]*|[0-9A-Za-z-]*[A-Za-z-][0-9A-Za-z-]*)"

var version = regexp.MustCompile(`^v?` + number + `\.` + number + `\.` + number +
	`(?:-` + preID + `(?:\.` + preID + `)*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)

func sortedVersions(values []string) []string {
	valid := slices.DeleteFunc(slices.Clone(values), func(v string) bool { return !version.MatchString(v) })
	slices.SortFunc(valid, func(a, b string) int {
		if c := mk8s.CompareVersions(a, b); c != 0 {
			return c
		}
		return strings.Compare(a, b) // deterministic among equal-precedence builds
	})
	return valid
}

type pair struct {
	Base string `json:"base,omitempty"`
	To   string `json:"to,omitempty"`
}

func basePair(versions []string) pair {
	ordered := sortedVersions(versions)
	if len(ordered) == 0 {
		return pair{}
	}
	to := ordered[len(ordered)-1]
	newest := version.FindStringSubmatch(to)
	minor, err := strconv.Atoi(newest[2])
	if err == nil && minor > 0 {
		previous := strconv.Itoa(minor - 1)
		for _, v := range slices.Backward(ordered) {
			parts := version.FindStringSubmatch(v)
			if parts[1] == newest[1] && parts[2] == previous {
				return pair{Base: v, To: to}
			}
		}
	}
	return pair{To: to}
}

func catalog() bool {
	var options struct {
		Channels map[string][]string `json:"versions_by_channel"`
	}
	if json.NewDecoder(os.Stdin).Decode(&options) != nil {
		return false
	}
	var stable, all []string
	for channel, vs := range options.Channels {
		all = append(all, vs...)
		if strings.Contains(channel, "STABLE") {
			stable = append(stable, vs...)
		}
	}
	pick := basePair(stable)
	if pick.Base == "" {
		pick = basePair(all)
	}
	return json.NewEncoder(os.Stdout).Encode(pick) == nil
}

func target(current, controlPlane string) bool {
	var available []string
	if !version.MatchString(current) || json.NewDecoder(os.Stdin).Decode(&available) != nil {
		return false
	}
	for _, v := range slices.Backward(sortedVersions(available)) {
		// Precedence excludes downgrades. Exact identity determines whether this
		// build is already installed and whether it is the control plane build.
		build := strings.TrimPrefix(v, "v")
		if mk8s.CompareVersions(v, current) >= 0 && build != strings.TrimPrefix(current, "v") &&
			(controlPlane == "" || build == strings.TrimPrefix(controlPlane, "v")) {
			_, err := fmt.Println(v)
			return err == nil
		}
	}
	return false
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "catalog" && catalog() {
		return
	}
	if len(os.Args) == 4 && os.Args[1] == "target" && target(os.Args[2], os.Args[3]) {
		return
	}
	os.Exit(1)
}
