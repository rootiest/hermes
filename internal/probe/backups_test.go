// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package probe

import (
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

func TestDiffBackups(t *testing.T) {
	mk := func(epoch, src string) string {
		return `{"service":"git","source":"` + src + `","destination":"Backblaze","last_backup_epoch":` + epoch + `}`
	}
	base := func(extra map[string]string) map[string]string {
		m := map[string]string{"/": "ok\n", "/problems": "", "/checks": "", "/vitals": ""}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	k := "/backup/git.json"
	cases := []struct {
		name     string
		old, new map[string]string
		want     string // substring, "" for no difference
	}{
		{"identical", base(map[string]string{k: mk("100", "Atlas")}), base(map[string]string{k: mk("100", "Atlas")}), ""},
		{"the new side is newer (the old copy refreshes every 15 minutes)", base(map[string]string{k: mk("100", "Atlas")}), base(map[string]string{k: mk("200", "Atlas")}), ""},
		{"the new side is older", base(map[string]string{k: mk("200", "Atlas")}), base(map[string]string{k: mk("100", "Atlas")}), "older than the old one"},
		{"identity differs", base(map[string]string{k: mk("100", "Atlas")}), base(map[string]string{k: mk("100", "Heracles")}), "identity differs"},
		{"only in old", base(map[string]string{k: mk("100", "Atlas")}), base(nil), "/backup/git.json: only in old"},
		{"only in new", base(nil), base(map[string]string{k: mk("100", "Atlas")}), "/backup/git.json: only in new"},
		{"not JSON", base(map[string]string{k: "x"}), base(map[string]string{k: mk("1", "Atlas")}), "not valid JSON"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := strings.Join(Diff(tc.old, tc.new), "\n")
			if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Errorf("got %q, want it to contain %q", got, tc.want)
			}
		})
	}
}

func TestProblemsListsOfflineRunners(t *testing.T) {
	snap := &catalog.Snapshot{Runners: []catalog.Runner{{Name: "racknerd-2", LastOnline: "2026-10-16 11:50"}}}
	got := Problems(snap, Rules{})
	if len(got) != 1 || got[0] != "runner racknerd-2 offline in Gitea since 2026-10-16 11:50 UTC" {
		t.Errorf("got %q", got)
	}
}
