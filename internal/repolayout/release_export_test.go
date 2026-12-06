// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package repolayout

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"
)

const (
	exportRootNoticePath  = "NOTICE"
	exportFontNoticePath  = "internal/login/fonts/NOTICE.md"
	exportLoginPagesPath  = "internal/login/pages.html"
	woff2MinHeaderSize    = 48
	woff2SignatureMagic   = "wOF2"
	expectedExportWOFF2Ct = 4
)

// requiredExportFontFiles are the four WOFF2 faces embedded into the login pages.
var requiredExportFontFiles = []string{
	"internal/login/fonts/SBSansDisplayRegular.woff2",
	"internal/login/fonts/SBSansDisplaySemiBold.woff2",
	"internal/login/fonts/SBSansText.woff2",
	"internal/login/fonts/SBSansTextSemiBold.woff2",
}

var (
	noticeURLRe      = regexp.MustCompile(`https?://\S+`)
	noticeSeeRefRe   = regexp.MustCompile(`(?i)\bsee\s+([A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)*/?)`)
	noticeSlashRefRe = regexp.MustCompile(`(?:^|[\s(\[` + "`" + `'"«])([A-Za-z0-9_.-]+/(?:[A-Za-z0-9_.-]+/)*[A-Za-z0-9_.-]*)`)
	pagesFontURLRe   = regexp.MustCompile(`url\(/fonts/([^)/]+\.woff2)\)`)
	exportIncludeRe  = regexp.MustCompile(`(?m)^include=\(([^)]+)\)`)
)

// noticeReferencedPaths extracts sorted, deduplicated local file and directory
// paths referenced by a root NOTICE file.
func noticeReferencedPaths(text string) []string {
	cleaned := noticeURLRe.ReplaceAllString(text, " ")
	seen := map[string]bool{}
	add := func(raw string) {
		ref := strings.TrimRight(raw, ".,;:")
		if ref == "" || strings.HasPrefix(ref, "/") || strings.Contains(ref, "..") {
			return
		}
		seen[ref] = true
	}
	for _, m := range noticeSeeRefRe.FindAllStringSubmatch(cleaned, -1) {
		add(m[1])
	}
	for _, m := range noticeSlashRefRe.FindAllStringSubmatch(cleaned, -1) {
		add(m[1])
	}
	refs := make([]string, 0, len(seen))
	for ref := range seen {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	return refs
}

// validateReleaseExportNoticesAndFonts is the single validation rule for the
// notice and font bundle of an exported release snapshot:
//  1. root NOTICE exists as a non-empty regular UTF-8 file;
//  2. every local path referenced in root NOTICE exists and is accessible;
//  3. the nested font notice (internal/login/fonts/NOTICE.md) exists as a
//     non-empty regular UTF-8 file;
//  4. all four WOFF2 font files exist, are non-empty, carry the wOF2 magic
//     signature, and match the total length declared in their WOFF2 header.
func validateReleaseExportNoticesAndFonts(root string) error {
	var errs []string
	recorded := map[string]bool{}
	addErr := func(msg string) {
		if !recorded[msg] {
			recorded[msg] = true
			errs = append(errs, msg)
		}
	}

	noticeBytes, err := readRegularUTF8File(root, exportRootNoticePath)
	if err != nil {
		addErr(err.Error())
	} else {
		refs := noticeReferencedPaths(string(noticeBytes))
		if len(refs) == 0 {
			addErr(fmt.Sprintf("root %s contains no local file references", exportRootNoticePath))
		}
		for _, ref := range refs {
			if err := checkSnapshotRef(root, ref); err != nil {
				addErr(fmt.Sprintf("referenced by %s: %v", exportRootNoticePath, err))
			}
		}
	}

	if _, err := readRegularUTF8File(root, exportFontNoticePath); err != nil {
		addErr(fmt.Sprintf("nested font notice: %v", err))
	}

	fontSet := map[string]bool{}
	for _, f := range requiredExportFontFiles {
		fontSet[f] = true
	}
	if pagesBytes, err := readRegularUTF8File(root, exportLoginPagesPath); err == nil {
		matches := pagesFontURLRe.FindAllStringSubmatch(string(pagesBytes), -1)
		if len(matches) != expectedExportWOFF2Ct {
			addErr(fmt.Sprintf("%s declares %d WOFF2 font URLs, want %d", exportLoginPagesPath, len(matches), expectedExportWOFF2Ct))
		}
		for _, m := range matches {
			fontSet["internal/login/fonts/"+m[1]] = true
		}
	}
	if len(fontSet) != expectedExportWOFF2Ct {
		addErr(fmt.Sprintf("expected %d WOFF2 font files, got %d", expectedExportWOFF2Ct, len(fontSet)))
	}
	fonts := make([]string, 0, len(fontSet))
	for f := range fontSet {
		fonts = append(fonts, f)
	}
	sort.Strings(fonts)
	for _, fontRel := range fonts {
		if err := checkWOFF2File(root, fontRel); err != nil {
			addErr(err.Error())
		}
	}

	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

func readRegularUTF8File(root, rel string) ([]byte, error) {
	p := filepath.Join(root, filepath.FromSlash(rel))
	info, err := os.Lstat(p)
	if err != nil {
		return nil, fmt.Errorf("missing required file %s", rel)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("required file %s is not a regular file", rel)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, fmt.Errorf("unreadable required file %s: %v", rel, err)
	}
	if !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0 {
		return nil, fmt.Errorf("required file %s is not valid UTF-8 text", rel)
	}
	if strings.TrimSpace(string(b)) == "" {
		return nil, fmt.Errorf("required file %s is empty", rel)
	}
	return b, nil
}

func checkSnapshotRef(root, ref string) error {
	if strings.HasSuffix(ref, "/") {
		dirRel := strings.TrimSuffix(ref, "/")
		p := filepath.Join(root, filepath.FromSlash(dirRel))
		info, err := os.Lstat(p)
		if err != nil {
			return fmt.Errorf("missing directory %s", ref)
		}
		if !info.IsDir() {
			return fmt.Errorf("path %s is not a directory", ref)
		}
		entries, err := os.ReadDir(p)
		if err != nil {
			return fmt.Errorf("unreadable directory %s: %v", ref, err)
		}
		if len(entries) == 0 {
			return fmt.Errorf("directory %s is empty", ref)
		}
		return nil
	}
	p := filepath.Join(root, filepath.FromSlash(ref))
	info, err := os.Lstat(p)
	if err != nil {
		return fmt.Errorf("missing file %s", ref)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("path %s is not a regular file", ref)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return fmt.Errorf("unreadable file %s: %v", ref, err)
	}
	if len(b) == 0 {
		return fmt.Errorf("file %s is empty", ref)
	}
	return nil
}

func checkWOFF2File(root, rel string) error {
	p := filepath.Join(root, filepath.FromSlash(rel))
	info, err := os.Lstat(p)
	if err != nil {
		return fmt.Errorf("missing required WOFF2 file %s", rel)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("WOFF2 path %s is not a regular file", rel)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return fmt.Errorf("unreadable WOFF2 file %s: %v", rel, err)
	}
	if len(b) == 0 {
		return fmt.Errorf("WOFF2 file %s is empty", rel)
	}
	if len(b) < woff2MinHeaderSize || !bytes.HasPrefix(b, []byte(woff2SignatureMagic)) {
		return fmt.Errorf("WOFF2 file %s has invalid header", rel)
	}
	declaredLen := binary.BigEndian.Uint32(b[8:12])
	if uint64(declaredLen) != uint64(len(b)) {
		return fmt.Errorf("WOFF2 file %s length mismatch: header declares %d bytes, got %d", rel, declaredLen, len(b))
	}
	return nil
}

// copyExportBundle copies the repository's notice and font artifacts into dst
// so validator positive and negative tests run deterministically on every OS.
func copyExportBundle(t *testing.T, srcRoot, dstRoot string) {
	t.Helper()
	filesToCopy := []string{
		exportRootNoticePath,
		"LICENSE",
		"go.mod",
		exportLoginPagesPath,
		exportFontNoticePath,
	}
	filesToCopy = append(filesToCopy, requiredExportFontFiles...)
	for _, rel := range filesToCopy {
		data, err := os.ReadFile(filepath.Join(srcRoot, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		target := filepath.Join(dstRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", rel, err)
		}
		if err := os.WriteFile(target, data, 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
}

func TestReleaseExport_ScriptIncludesNoticeAndBundleInputs(t *testing.T) {
	root := filepath.Join("..", "..")
	scriptPath := filepath.Join(root, ".github", "scripts", "release_export.sh")
	raw, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatalf("read release_export.sh: %v", err)
	}
	text := string(raw)
	m := exportIncludeRe.FindStringSubmatch(text)
	if len(m) != 2 {
		t.Fatal("release_export.sh: include=(...) list not found")
	}
	included := strings.Fields(m[1])
	for _, want := range []string{"NOTICE", "LICENSE", "go.mod", "internal"} {
		if !slices.Contains(included, want) {
			t.Errorf("release_export.sh: include list %v misses required entry %q", included, want)
		}
	}
	if !strings.Contains(text, "NOTICE*") {
		t.Error("release_export.sh: text_doc() does not cover root NOTICE*")
	}
}

func TestReleaseExport_NoticesAndFontsValidator(t *testing.T) {
	repoRoot := filepath.Join("..", "..")
	snap := t.TempDir()
	copyExportBundle(t, repoRoot, snap)

	if err := validateReleaseExportNoticesAndFonts(snap); err != nil {
		t.Fatalf("complete snapshot bundle failed validation: %v", err)
	}

	// Verify the exact local references parsed from the repository's NOTICE.
	noticeBytes, err := os.ReadFile(filepath.Join(snap, exportRootNoticePath))
	if err != nil {
		t.Fatalf("read NOTICE: %v", err)
	}
	gotRefs := noticeReferencedPaths(string(noticeBytes))
	for _, wantRef := range []string{
		"LICENSE",
		"go.mod",
		"internal/login/fonts/",
		exportFontNoticePath,
		exportLoginPagesPath,
	} {
		if !slices.Contains(gotRefs, wantRef) {
			t.Errorf("noticeReferencedPaths(NOTICE) = %v, missing %q", gotRefs, wantRef)
		}
	}

	// Negative control (R4): removing any required notice, NOTICE-referenced
	// file, nested font notice, or WOFF2 font must fail and explicitly name
	// the missing path.
	removeCases := []struct {
		name   string
		remove string
	}{
		{"missing_root_NOTICE", exportRootNoticePath},
		{"missing_NOTICE_ref_LICENSE", "LICENSE"},
		{"missing_NOTICE_ref_go_mod", "go.mod"},
		{"missing_NOTICE_ref_pages_html", exportLoginPagesPath},
		{"missing_nested_font_NOTICE", exportFontNoticePath},
		{"missing_woff2_display_regular", "internal/login/fonts/SBSansDisplayRegular.woff2"},
		{"missing_woff2_display_semibold", "internal/login/fonts/SBSansDisplaySemiBold.woff2"},
		{"missing_woff2_text_regular", "internal/login/fonts/SBSansText.woff2"},
		{"missing_woff2_text_semibold", "internal/login/fonts/SBSansTextSemiBold.woff2"},
	}
	for _, tc := range removeCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			copyExportBundle(t, repoRoot, dir)
			if err := os.Remove(filepath.Join(dir, filepath.FromSlash(tc.remove))); err != nil {
				t.Fatalf("remove %s: %v", tc.remove, err)
			}
			err := validateReleaseExportNoticesAndFonts(dir)
			if err == nil {
				t.Fatalf("expected validation failure when %s is missing", tc.remove)
			}
			if !strings.Contains(err.Error(), tc.remove) {
				t.Fatalf("validation error %q does not name missing file %q", err.Error(), tc.remove)
			}
			t.Logf("R4 failure: %v", err)
		})
	}

	t.Run("empty_woff2_file", func(t *testing.T) {
		dir := t.TempDir()
		copyExportBundle(t, repoRoot, dir)
		target := requiredExportFontFiles[0]
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(target)), nil, 0o644); err != nil {
			t.Fatalf("truncate %s: %v", target, err)
		}
		err := validateReleaseExportNoticesAndFonts(dir)
		if err == nil {
			t.Fatalf("expected validation failure when %s is empty", target)
		}
		if !strings.Contains(err.Error(), target) {
			t.Fatalf("validation error %q does not name empty file %q", err.Error(), target)
		}
		t.Logf("R4 failure: %v", err)
	})

	t.Run("corrupted_woff2_file", func(t *testing.T) {
		dir := t.TempDir()
		copyExportBundle(t, repoRoot, dir)
		target := requiredExportFontFiles[1]
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(target)), bytes.Repeat([]byte("X"), 64), 0o644); err != nil {
			t.Fatalf("corrupt %s: %v", target, err)
		}
		err := validateReleaseExportNoticesAndFonts(dir)
		if err == nil {
			t.Fatalf("expected validation failure when %s is corrupted", target)
		}
		if !strings.Contains(err.Error(), target) {
			t.Fatalf("validation error %q does not name corrupted file %q", err.Error(), target)
		}
		t.Logf("R4 failure: %v", err)
	})

	t.Run("dangling_reference_in_NOTICE", func(t *testing.T) {
		dir := t.TempDir()
		copyExportBundle(t, repoRoot, dir)
		const missingRef = "docs/missing-notice-target.md"
		noticePath := filepath.Join(dir, exportRootNoticePath)
		orig, err := os.ReadFile(noticePath)
		if err != nil {
			t.Fatal(err)
		}
		updated := append(orig, []byte("\nSee "+missingRef+".\n")...)
		if err := os.WriteFile(noticePath, updated, 0o644); err != nil {
			t.Fatal(err)
		}
		err = validateReleaseExportNoticesAndFonts(dir)
		if err == nil {
			t.Fatalf("expected validation failure for dangling NOTICE reference %s", missingRef)
		}
		if !strings.Contains(err.Error(), missingRef) {
			t.Fatalf("validation error %q does not name missing reference %q", err.Error(), missingRef)
		}
		t.Logf("R4 failure: %v", err)
	})
}
