// Copyright (C) 2026 Rootiest
// SPDX-License-Identifier: GPL-3.0-or-later

package replicate

import "context"

// InstallLockForTest takes a service's install lock as another process would.
func (f *Fallback) InstallLockForTest(ctx context.Context, service string) (func(), error) {
	return f.installLock(ctx, service, 0)
}
