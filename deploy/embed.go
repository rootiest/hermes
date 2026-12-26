// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

// Package deploy holds the files that install a release on a host, inside the binary they install: the signature on the binary covers them too, so a host
// that installs a release over the API (docs/passkey-deploys.md) runs nothing that was not signed.
package deploy

import "embed"

// Files are install-on-host.sh and what it needs beside the binary and the manifest, and under haos/ what a Home Assistant OS host needs instead.
//
//go:embed install-on-host.sh run-install.sh hermes.service hermes-job haos/install-haos.sh haos/config.yaml haos/Dockerfile
var Files embed.FS
