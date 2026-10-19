// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package failback

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/api"
	"git.rootiest.dev/rootiest/hermes/internal/replicate"

	_ "modernc.org/sqlite"
)

type host struct{ name string }

func (h host) Identify(*http.Request) (api.Identity, bool) {
	return api.Identity{Name: h.name, Kind: "host"}, true
}

func file(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The backup's plan lends, the home's stages, both from the same manifest: what the home stages is the backup's standby copies.
func TestTheHomeStagesWhatTheBackupLends(t *testing.T) {
	ctx := context.Background()
	m := load(t, fleet)
	backup, home := t.TempDir(), t.TempDir()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(backup, "docker/gitea/data/gitea/gitea.db"))
	os.MkdirAll(filepath.Join(backup, "docker/gitea/data/gitea"), 0o755)
	if err == nil {
		_, err = db.Exec("CREATE TABLE repo (name); INSERT INTO repo VALUES ('hermes')")
		db.Close()
	}
	if err != nil {
		t.Fatal(err)
	}
	file(t, backup, "docker/gitea/data/gitea/conf/app.ini", "the backup's")
	file(t, backup, "docker/gitea/data/gitea/queues/q", "not lent")
	file(t, backup, "docker/portainer/standby-data/portainer.db", "bolt")
	file(t, backup, "docker/portainer/standby-data/certs/cert.pem", "pem")
	file(t, home, "docker/gitea/data/gitea/conf/app.ini", "the home's")
	file(t, home, "docker/gitea/data/gitea/queues/q", "the home's queue")

	l := &replicate.Lender{Out: filepath.Join(backup, "lend")}
	srv := httptest.NewServer((&api.Server{Auth: host{"atlas"}, Lend: l}).Handler())
	defer srv.Close()
	lend := Lend(l, m, "a", "atlas", backup, time.Minute)
	if err := lend.Do(ctx); err != nil {
		t.Fatal(err)
	}
	st := &replicate.Stager{From: srv.URL, Dir: StageDir(home, "a"), Wait: time.Second}
	stage := Stage(st, m, "a", home)
	if err := stage.Do(ctx); err != nil {
		t.Fatal(err)
	}
	got := func(rel string) string {
		b, err := os.ReadFile(filepath.Join(st.Dir, rel))
		if err != nil {
			return "<" + err.Error() + ">"
		}
		return string(b)
	}
	if got("gitea/d1/gitea/conf/app.ini") != "the backup's" || got("portainer/d0") != "bolt" || got("portainer/d1/certs/cert.pem") != "pem" {
		t.Error("the backup's copies")
	}
	if _, err := os.Stat(filepath.Join(st.Dir, "gitea/d1/gitea/queues")); err == nil {
		t.Error("excluded data is neither lent nor staged")
	}
	if _, err := os.Stat(filepath.Join(st.Dir, "gitea/d0.db")); err != nil {
		t.Error("gitea's database")
	}
	if b, _ := os.ReadFile(filepath.Join(home, "docker/gitea/data/gitea/conf/app.ini")); string(b) != "the home's" {
		t.Error("the home's own data is untouched")
	}
	// undone: the staging folder goes, the home's data stays
	if err := stage.Undo(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(st.Dir); err == nil {
		t.Error("the staging folder is removed")
	}
	if _, err := os.Stat(filepath.Join(home, "docker/gitea/data/gitea/queues/q")); err != nil {
		t.Error("the home's data stays")
	}
	// the window closes: staging again fails
	if err := EndLend(l).Do(ctx); err != nil {
		t.Fatal(err)
	}
	if err := stage.Do(ctx); err == nil {
		t.Error("nothing is staged once the window is closed")
	}
}
