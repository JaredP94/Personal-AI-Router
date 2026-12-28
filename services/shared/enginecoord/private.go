// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package enginecoord

import "runtime"

// MakePrivate is for PAIR's own data or engine folder only. When that existing
// directory is owned by the current user and has any group, other or special
// mode bits, it is set to 0700, synced and checked; a private one is left
// unchanged. It never creates a directory or touches a parent or child.
//
// dir follows the path and volume rules of TryLock. MakePrivate returns
// ErrUnsafe without a change for a missing or non-directory path, a symlink,
// another owner, the user's home or configuration directory, or any ancestor of
// either, and ErrUnsupported on unsupported platforms and volumes. It also
// returns ErrUnsafe when the home or configuration directory cannot be
// determined, has a ".." component or goes through a dangling link, or when the
// owner cannot read dir. An error from the sync or the final
// check can come after the mode changed. Access control lists are not checked.
func MakePrivate(dir string) error {
	if !supportedPlatform(runtime.GOOS, runtime.GOARCH) {
		return ErrUnsupported
	}
	return makePrivate(dir, nil)
}
