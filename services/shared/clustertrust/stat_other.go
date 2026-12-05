// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package clustertrust

import (
	"io/fs"
	"os"
	"time"
)

// statTrustAge ensures files written within the same coarse filesystem mtime
// tick are still re-read before relying on metadata-only stat matching.
const statTrustAge = 2 * time.Second

type fileStamp struct {
	exists      bool
	size        int64
	modTimeNano int64
	mode        fs.FileMode
}

func statFile(path string) (fileStamp, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return fileStamp{}, nil
		}
		return fileStamp{}, err
	}
	return fileStamp{
		exists:      true,
		size:        info.Size(),
		modTimeNano: info.ModTime().UnixNano(),
		mode:        info.Mode(),
	}, nil
}

func (s fileStamp) isSettled(at time.Time) bool {
	return s.exists && at.Sub(time.Unix(0, s.modTimeNano)) > statTrustAge
}

func (s fileStamp) stableMatch(other fileStamp, now time.Time) bool {
	if !s.exists || !other.exists || s != other {
		return false
	}
	return other.isSettled(now)
}
