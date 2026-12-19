// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package stack

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Значения секретов и тела объектов S3 из манифеста нужны, только пока шаг
// не выполнен. После этого они живут в Secret Manager / Object Storage, а на
// диске (~/.evo/stack-jobs/*.json) оставались открытым текстом
// навсегда — в том числе после stack_destroy.

const (
	secretValue = "s3cr3t-db-password-0123456789"
	s3Body      = "API_TOKEN=tok-0123456789abcdef"
)

func secJob(t *testing.T) *Job {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return Plan(Manifest{
		Name:    "app",
		Secrets: []SecretSpec{{Path: "app/db", Value: secretValue}},
		S3:      []S3Spec{{Bucket: "b", Key: ".env", Content: s3Body}},
	})
}

func jobFile(t *testing.T, j *Job) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(mustJobsDir(t), j.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func stepByKey(j *Job, key string) *Step {
	for _, s := range j.Steps {
		if s.Key == key {
			return s
		}
	}
	return nil
}

func TestJobSave_PendingSecretKeptForApply(t *testing.T) {
	j := secJob(t)
	if err := j.Save(); err != nil {
		t.Fatal(err)
	}
	got, err := LoadJob(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := stepByKey(got, "secret:0").Args["value"].(string); v != secretValue {
		t.Fatalf("значение ещё не созданного секрета потеряно: %q", v)
	}
	if v, _ := stepByKey(got, "s3:0").Args["content"].(string); v != s3Body {
		t.Fatalf("тело ещё не загруженного объекта потеряно: %q", v)
	}
}

func TestJobSave_DoneStepsDropSecretValues(t *testing.T) {
	j := secJob(t)
	stepByKey(j, "secret:0").Status = "done"
	stepByKey(j, "s3:0").Status = "done"
	if err := j.Save(); err != nil {
		t.Fatal(err)
	}
	data := jobFile(t, j)
	for _, leak := range []string{secretValue, s3Body} {
		if strings.Contains(data, leak) {
			t.Fatalf("на диске осталось %q после выполнения шага:\n%s", leak, data)
		}
	}
	// Путь секрета и ключ объекта нужны stack_destroy.
	got, err := LoadJob(j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Manifest.Secrets[0].Path != "app/db" || got.Manifest.S3[0].Key != ".env" {
		t.Fatalf("stack_destroy не найдёт что удалять: %+v %+v", got.Manifest.Secrets, got.Manifest.S3)
	}
}

func TestJobSave_DestroyedJobDropsEverything(t *testing.T) {
	j := secJob(t)
	j.Status = "destroyed"
	if err := j.Save(); err != nil {
		t.Fatal(err)
	}
	data := jobFile(t, j)
	for _, leak := range []string{secretValue, s3Body} {
		if strings.Contains(data, leak) {
			t.Fatalf("на диске осталось %q после stack_destroy", leak)
		}
	}
}

func TestJobSave_PrivateModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("права Unix")
	}
	j := secJob(t)
	if err := j.Save(); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(mustJobsDir(t))
	if err != nil {
		t.Fatal(err)
	}
	if m := st.Mode().Perm(); m&0o077 != 0 {
		t.Fatalf("каталог stack-jobs с правами %04o: имена и манифесты видны другим", m)
	}
	fst, err := os.Stat(filepath.Join(mustJobsDir(t), j.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if m := fst.Mode().Perm(); m != 0o600 {
		t.Fatalf("job с правами %04o", m)
	}
}

func mustJobsDir(t *testing.T) string {
	t.Helper()
	dir, err := jobsDir()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// R2-3, same class: without a home directory the jobs (which hold the
// manifest's secret values) went to .evo/stack-jobs of the working
// directory. Now Save refuses and nothing is written there.
func TestJobs_NoHomeNeverRelative(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	if _, err := os.UserHomeDir(); err == nil {
		t.Skip("this OS still has a home directory")
	}
	cwd := t.TempDir()
	t.Chdir(cwd)
	j := &Job{ID: "stk-0123456789"}
	if err := j.Save(); err == nil {
		t.Fatal("Save without a home directory succeeded")
	}
	if _, err := LoadJob(j.ID); err == nil {
		t.Fatal("LoadJob without a home directory succeeded")
	}
	if entries, _ := os.ReadDir(cwd); len(entries) != 0 {
		t.Errorf("files written into the working directory: %v", entries)
	}
}

func TestLoadJobRejectsSymlink(t *testing.T) {
	job := secJob(t)
	if err := job.Save(); err != nil {
		t.Fatal(err)
	}
	if got, err := LoadJob(job.ID); err != nil || got.ID != job.ID {
		t.Fatalf("load regular job: %v, %v", got, err)
	}
	path := filepath.Join(mustJobsDir(t), job.ID+".json")
	target := filepath.Join(t.TempDir(), "job.json")
	if err := os.Rename(path, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("cannot create a symlink on this runner: %v", err)
		}
		t.Fatal(err)
	}
	if got, err := LoadJob(job.ID); err == nil || got != nil {
		t.Fatal("loaded job through a symlink")
	}
}

func TestFindResourcefulJobs_PreservesRawResourceIDInJSON(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	const vpcID = "00000000-0000-4000-8000-000000000001"
	j := Plan(Manifest{Name: "compat", VPC: &VPCSpec{Name: "v"}})
	j.Status = "done"
	j.Steps[0].Status = "done"
	j.Steps[0].ResourceID = vpcID
	if err := j.Save(); err != nil {
		t.Fatal(err)
	}

	orphans := FindResourcefulJobs("compat", "")
	if len(orphans) != 1 {
		t.Fatalf("FindResourcefulJobs = %+v, want 1 orphan", orphans)
	}
	raw, err := json.Marshal(orphans)
	if err != nil {
		t.Fatal(err)
	}
	var decoded []OrphanRef
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	want := "vpc=" + vpcID
	if len(decoded) != 1 || len(decoded[0].Resources) != 1 || decoded[0].Resources[0] != want {
		t.Fatalf("decoded resources = %q, want %q", decoded[0].Resources, want)
	}
}

func TestJobDirectoryLinksRefusedBeforeLock(t *testing.T) {
	for _, parent := range []bool{false, true} {
		j := secJob(t)
		if err := j.Save(); err != nil {
			t.Fatal(err)
		}
		dir := mustJobsDir(t)
		link := dir
		if parent {
			link = filepath.Dir(dir)
		}
		target := link + "-external"
		if err := os.Rename(link, target); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadJob(j.ID); err == nil {
			t.Error("read a job through a parent link")
		}
		if unlock, err := LockJob(j.ID, 0); err == nil {
			unlock()
			t.Error("locked a job through a parent link")
		}
		if parent {
			target = filepath.Join(target, "stack-jobs")
		}
		if _, err := os.Lstat(filepath.Join(target, j.ID+".lock")); !os.IsNotExist(err) {
			t.Errorf("external lock: %v", err)
		}
	}
}
