// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package standby

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// The home's gitea (Prometheus's, docs/rollout/second-backup.md "Compose drift"): no hooks_net, no ALLOWED_HOST_LIST, and the environment printed in another order.
const homeGiteaJSON = `{"name":"gitea","networks":{"caddy_net":{"name":"caddy_net","ipam":{},"external":true}},
 "services":{"gitea":{"networks":{"caddy_net":null},"image":"gitea/gitea:28","environment":{"USER_UID":"1000","GITEA__security__EGRESS_MODE":"lax"}}}}`

const backupGiteaJSON = `{"name":"gitea","networks":{"caddy_net":{"name":"caddy_net","ipam":{},"external":true},"hooks_net":{"name":"hooks_net","ipam":{},"external":true}},
 "services":{"gitea":{"image":"gitea/gitea:28","networks":{"caddy_net":null,"hooks_net":null},
 "environment":{"GITEA__security__EGRESS_MODE":"lax","USER_UID":"1000","GITEA__security__ALLOWED_HOST_LIST":"172.31.250.2/32"}}}}`

func TestHashesAreByKeyAndNeverValues(t *testing.T) {
	h, _ := ParseComposeJSON([]byte(homeGiteaJSON))
	b, _ := ParseComposeJSON([]byte(backupGiteaJSON))
	for _, k := range []string{"gitea.image", "gitea.environment.USER_UID", "gitea.environment.GITEA__security__EGRESS_MODE", "gitea.networks.caddy_net"} {
		if h.Hashes[k] == "" || h.Hashes[k] != b.Hashes[k] {
			t.Errorf("%s: the same on both: %q %q", k, h.Hashes[k], b.Hashes[k])
		}
	}
	if _, ok := h.Hashes["gitea.networks.hooks_net"]; ok || b.Hashes["gitea.networks.hooks_net"] == "" {
		t.Error("hooks_net only on the backup")
	}
	for k, v := range b.Hashes {
		if strings.Contains(v, "172.31") || strings.Contains(v, "lax") {
			t.Errorf("%s carries a value: %s", k, v)
		}
	}
}

// drift runs Heracles's check with the home answering home (a compose's output, "" for no answer at all) or err, gitea's compose_differs allowed.
func drift(t *testing.T, home string, err error, allowed ...string) []Result {
	t.Helper()
	c := readyHost(t)
	svc := c.M.Services["gitea"]
	svc.ComposeDiffers = allowed
	c.M.Services["gitea"] = svc
	inner := c.Compose
	c.Compose = func(ctx context.Context, dir string) (Compose, error) {
		if strings.HasSuffix(dir, "/gitea") {
			return ParseComposeJSON([]byte(backupGiteaJSON))
		}
		return inner(ctx, dir)
	}
	c.HomeCompose = func(_ context.Context, service string) (map[string]string, error) {
		if err != nil || home == "" {
			return nil, err
		}
		if service != "gitea" {
			return nil, nil
		}
		h, _ := ParseComposeJSON([]byte(home))
		return h.Hashes, nil
	}
	rep, rerr := c.Run(context.Background())
	if rerr != nil {
		t.Fatal(rerr)
	}
	var out []Result
	for _, r := range rep.Results {
		if r.Check == "drift" {
			out = append(out, r)
		}
	}
	return out
}

func TestABackupsComposeDriftingFromTheHomesIsReported(t *testing.T) {
	r := drift(t, homeGiteaJSON, nil)
	if len(r) != 1 || r[0].Status != Warn || r[0].Service != "gitea" ||
		!strings.Contains(r[0].Detail, "gitea.networks.hooks_net (only here)") || !strings.Contains(r[0].Detail, "gitea.environment.GITEA__security__ALLOWED_HOST_LIST (only here)") ||
		strings.Contains(r[0].Detail, "USER_UID") || strings.Contains(r[0].Detail, "172.31") {
		t.Errorf("both differences, by key only: %+v", r)
	}
	r = drift(t, homeGiteaJSON, nil, "gitea.networks.hooks_net", "gitea.environment.GITEA__security__ALLOWED_HOST_LIST")
	if len(r) != 1 || r[0].Status != OK || !strings.Contains(r[0].Detail, "allowed to differ by compose_differs: gitea.environment.GITEA__security__ALLOWED_HOST_LIST, gitea.networks.hooks_net") {
		t.Errorf("the needed differences, listed, are no warning: %+v", r)
	}
	r = drift(t, strings.Replace(homeGiteaJSON, `"1000"`, `"1001"`, 1), nil, "gitea.networks.hooks_net", "gitea.environment.GITEA__security__ALLOWED_HOST_LIST")
	if len(r) != 1 || r[0].Status != Warn || !strings.Contains(r[0].Detail, "gitea.environment.USER_UID (differs)") {
		t.Errorf("a value that differs: %+v", r)
	}
	if r = drift(t, "", errors.New("timeout")); len(r) != 3 || r[0].Status != Warn || !strings.Contains(r[0].Detail, "drift is not judged") {
		t.Errorf("a home that cannot be asked: %+v", r)
	}
	if r = drift(t, "", nil); len(r) != 0 {
		t.Errorf("a home with nothing to give (an older build): no word: %+v", r)
	}
}
