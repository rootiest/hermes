// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"os"
	"time"

	"git.rootiest.dev/rootiest/hermes/internal/digest"
	"git.rootiest.dev/rootiest/hermes/internal/state"
)

// collectHistory is this host's history for GET /v1/history (docs/digest.md). A host without a state database has none: it is not created here.
func collectHistory(ctx context.Context, path, self string, since, now time.Time, problems func(context.Context) []string) (*digest.History, error) {
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("this host has no state database")
		}
		return nil, err
	}
	db, err := state.Open(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return digest.Collect(ctx, db, self, since, now, problems)
}
