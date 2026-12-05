// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"strings"
	"testing"
)

// The HTTP policy names a refused kubectl flag or misplaced argument by its
// position and gives a safe next step without repeating any flag value or
// unknown word (#2353, #2410).
func TestKubectlCheck_NamesTheFlagNotItsValue(t *testing.T) {
	const (
		secret  = "s3cr3tHTTP27183650904512"
		secret2 = "s3cr3tSecond99887766"
	)
	origBin := binaryAvailable
	binaryAvailable = func(string) bool { return true }
	t.Cleanup(func() { binaryAvailable = origBin })

	for _, w := range []wording{httpWording, readOnlyWording} {
		for _, f := range []string{
			"--" + secret + "file=x", "--" + secret + "-dir=x", "--" + secret + "_file",
			"--" + secret + "_file=x", "--" + secret + "file", "--token=" + secret,
			"--kubeconfig=" + secret, "--server=https://" + secret, "-s" + secret,
			"--password=" + secret, "--client-key=" + secret, "--edit=" + secret,
			"--v=" + secret, "-v" + secret,
			"--json=" + secret, "--yes=" + secret, "-y=" + secret,
			"--verbose=" + secret, "--no-color=" + secret, "--project-id=" + secret, "--region=" + secret,
		} {
			for _, tc := range []struct {
				fields   []string
				wantWord string
				wantStep string
			}{
				{[]string{"get", "pods", f}, "word 3", ""},
				{[]string{f, "get", "pods"}, "word 1", "put the kubectl command first, flags after it"},
				{[]string{"-n", secret2, f, "get", "pods"}, "word 1", "put the kubectl command first, flags after it"},
			} {
				err := kubectlCheck(tc.fields, false, w)
				if err == nil {
					t.Fatalf("%v: want a refusal", tc.fields)
				}
				low := strings.ToLower(err.Error())
				if strings.Contains(low, "s3cr3t") {
					t.Errorf("%v: the refusal repeats the value: %v", tc.fields, err)
				}
				if !strings.Contains(err.Error(), tc.wantWord) {
					t.Errorf("%v: want %q in %q", tc.fields, tc.wantWord, err.Error())
				}
				if tc.wantStep != "" && !strings.Contains(err.Error(), tc.wantStep) {
					t.Errorf("%v: want safe step %q in %q", tc.fields, tc.wantStep, err.Error())
				}
			}
		}
		// Non-flag unknown word first, and -o with file or secret format:
		// named by word position, never echoed.
		for _, tc := range []struct {
			fields   []string
			wantWord string
			wantStep string
		}{
			{[]string{secret, "get", "pods"}, "word 1", "put the command first, flags after it"},
			{[]string{"token=" + secret, "get", "pods"}, "word 1", "put the command first, flags after it"},
			{[]string{"get", "pods", "-o", "go-template-file=" + secret}, "word 4", "use -o json, -o yaml, -o wide or -o name"},
			{[]string{"get", "pods", "-oJSONPATH-FILE=" + secret}, "word 3", "use -o json, -o yaml, -o wide or -o name"},
			{[]string{"get", "pods", "-o", secret}, "word 4", "use -o json, -o yaml, -o wide or -o name"},
			{[]string{"get", "pods", "-o" + secret}, "word 3", "use -o json, -o yaml, -o wide or -o name"},
			{[]string{"get", "pods", "--output=" + secret}, "word 3", "use -o json, -o yaml, -o wide or -o name"},
			{[]string{"get", "pods", "-o"}, "word 3", "use -o json, -o yaml, -o wide or -o name"},
			{[]string{"get", "secret", "db", "-o", "jsonpath={.data." + secret + "}"}, "word 5", "use -o name or -o wide"},
		} {
			err := kubectlCheck(tc.fields, false, w)
			if err == nil {
				t.Fatalf("%v: want a refusal", tc.fields)
			}
			if strings.Contains(strings.ToLower(err.Error()), "s3cr3t") {
				t.Errorf("%v: the refusal repeats the value: %v", tc.fields, err)
			}
			if !strings.Contains(err.Error(), tc.wantWord) || !strings.Contains(err.Error(), tc.wantStep) {
				t.Errorf("%v: want %q and %q in %q", tc.fields, tc.wantWord, tc.wantStep, err.Error())
			}
		}
		// A flag of the closed list is still named, its value is not.
		err := kubectlCheck([]string{"get", "pods", "--kubeconfig=" + secret}, false, w)
		if err == nil || !strings.Contains(err.Error(), "--kubeconfig") || !strings.Contains(err.Error(), "word 3") || strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("--kubeconfig: want the flag and word 3 named without its value: %v", err)
		}
	}

	// End-to-end through the HTTP policy handler: synthetic credentials before
	// the command never appear anywhere in the JSON tool result.
	s := newTestServer(t)
	s.restrictForHTTP(false)
	for _, rawArgs := range []string{
		"--token=" + secret + " get pods",
		"-n " + secret2 + " --kubeconfig=" + secret + " get pods",
		"--server=https://" + secret + ".example.invalid get pods",
	} {
		text, isErr := call(s, "k8s_kubectl", map[string]any{
			"cluster_id": "00000000-0000-4000-8000-0000000000c1",
			"args":       rawArgs,
		})
		if !isErr {
			t.Fatalf("%q: expected error over HTTP, got: %s", rawArgs, text)
		}
		low := strings.ToLower(text)
		if strings.Contains(low, "s3cr3t") {
			t.Errorf("%q: marker leaked in HTTP response: %s", rawArgs, text)
		}
		if !strings.Contains(text, "word 1") || !strings.Contains(text, "put the kubectl command first, flags after it") {
			t.Errorf("%q: missing position or safe next step in HTTP response: %s", rawArgs, text)
		}
	}
}
