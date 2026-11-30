// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"git.rootiest.dev/rootiest/hermes/internal/catalog"
)

const report = `{"service":"git","last_backup":"2026-10-16T12:37:38Z","last_backup_epoch":1792154258,"source":"Atlas","destination":"Backblaze","docs":0,"bytes":6194675077}`

func getBackup(b *Backups, path string) (int, string) {
	rec := httptest.NewRecorder()
	b.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Code, rec.Body.String()
}

func TestBackupsServeReportsAndKeepTheLastGoodCopy(t *testing.T) {
	d := t.TempDir()
	path := filepath.Join(d, "git.json")
	b := NewBackups([]BackupReport{{ID: "git", Path: path}, {ID: "absent", Path: filepath.Join(d, "absent.json")}})

	if code, _ := getBackup(b, "/backup/git.json"); code != 404 {
		t.Errorf("no file yet and never seen: %d, want 404", code)
	}
	os.WriteFile(path, []byte(report), 0o644)
	if code, body := getBackup(b, "/backup/git.json"); code != 200 || body != report {
		t.Errorf("a valid report is passed on as it is: %d %q", code, body)
	}
	os.WriteFile(path, []byte(`{"last_backup_epoch":`), 0o644) // being rewritten
	if code, body := getBackup(b, "/backup/git.json"); code != 200 || body != report {
		t.Errorf("an unreadable rewrite serves the last good copy: %d %q", code, body)
	}
	os.WriteFile(path, []byte(`{"service":"git"}`), 0o644) // parses, but has no time
	if _, body := getBackup(b, "/backup/git.json"); body != report {
		t.Errorf("a report without last_backup_epoch is not accepted: %q", body)
	}
	os.Remove(path)
	if code, _ := getBackup(b, "/backup/git.json"); code != 200 {
		t.Errorf("a deleted file still serves the last good copy (it goes stale on the status page, which is the point): %d", code)
	}
	if code, _ := getBackup(b, "/backup/absent.json"); code != 404 {
		t.Errorf("a configured report that never existed: %d", code)
	}
	for _, p := range []string{"/backup/other.json", "/backup/git", "/backup/git.json/x", "/backup/../git.json", "/backup/"} {
		if code, _ := getBackup(b, p); code != 404 {
			t.Errorf("%s: %d, want 404", p, code)
		}
	}
	rec := httptest.NewRecorder()
	b.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/backup/git.json", nil))
	if rec.Code != 404 {
		t.Errorf("only GET is served: %d", rec.Code)
	}
}

func TestBackupsAddTheCopyTime(t *testing.T) {
	d := t.TempDir()
	path, cp := filepath.Join(d, "git.json"), filepath.Join(d, "restic-copy.json")
	os.WriteFile(path, []byte(report), 0o644)
	b := NewBackups([]BackupReport{{ID: "git", Path: path}})
	b.Copy = cp
	if _, body := getBackup(b, "/backup/git.json"); body != report {
		t.Errorf("no copy file yet: the report as it is: %q", body)
	}
	os.WriteFile(cp, []byte(`{"last_copy":"2026-10-18T03:40:00Z","last_copy_epoch":1792294800}`), 0o644)
	var got map[string]any
	_, body := getBackup(b, "/backup/git.json")
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	if got["last_copy"] != "2026-10-18T03:40:00Z" || got["last_copy_epoch"] != float64(1792294800) || got["bytes"] != float64(6194675077) ||
		got["last_backup_epoch"] != float64(1792154258) {
		t.Errorf("the copy's fields are added, the report's kept: %s", body)
	}
	if !strings.Contains(body, `"last_copy_epoch":1792294800`) {
		t.Errorf("the epoch stays an integer: %s", body)
	}
	os.WriteFile(cp, []byte(`{"last_copy":`), 0o644) // being rewritten
	if _, again := getBackup(b, "/backup/git.json"); again != body {
		t.Errorf("an unreadable copy file: the last good one is used: %q", again)
	}
	os.WriteFile(path, []byte(`{"service":"git"}`), 0o644)
	if _, again := getBackup(b, "/backup/git.json"); again != body {
		t.Errorf("an unreadable report: its last good copy, with the copy time: %q", again)
	}
}

func TestBackupRoutesAreMountedOnTheServer(t *testing.T) {
	d := t.TempDir()
	os.WriteFile(filepath.Join(d, "git.json"), []byte(report), 0o644)
	s := &Server{Source: &fakeSource{}, Backups: NewBackups([]BackupReport{{ID: "git", Path: filepath.Join(d, "git.json")}})}
	if code, body := serve(t, s, "/backup/git.json"); code != 200 || body != report {
		t.Errorf("%d %q", code, body)
	}
	if code, _ := serve(t, &Server{Source: &fakeSource{}}, "/backup/git.json"); code != 404 {
		t.Errorf("without reports configured: %d", code)
	}
}

func TestProblemsListsOfflineRunners(t *testing.T) {
	snap := &catalog.Snapshot{Runners: []catalog.Runner{{Name: "heracles", LastOnline: "2026-10-16 11:50"}}}
	got := Problems(snap, Rules{})
	if len(got) != 1 || got[0] != "runner heracles offline in Gitea since 2026-10-16 11:50 UTC" {
		t.Errorf("got %q", got)
	}
}
