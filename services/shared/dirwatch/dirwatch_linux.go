// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package dirwatch

import (
	"context"

	"golang.org/x/sys/unix"
)

func watch(ctx context.Context, paths []string) (<-chan struct{}, bool) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, false
	}
	var pipe [2]int
	if unix.Pipe2(pipe[:], unix.O_CLOEXEC|unix.O_NONBLOCK) != nil {
		unix.Close(fd)
		return nil, false
	}
	watches := make(map[int]bool)
	syncDirs := func() {
		next := make(map[int]bool)
		for _, target := range paths {
			wd := -1
			nearest(target, func(path string) bool {
				const mask = unix.IN_ONLYDIR | unix.IN_CREATE | unix.IN_DELETE | unix.IN_MOVED_TO | unix.IN_MOVED_FROM | unix.IN_CLOSE_WRITE | unix.IN_ATTRIB | unix.IN_DELETE_SELF | unix.IN_MOVE_SELF
				id, err := unix.InotifyAddWatch(fd, path, mask)
				if err != nil {
					return false
				}
				wd = id
				watches[id] = true
				return true
			})
			if wd >= 0 {
				next[wd] = true
			}
		}
		for id := range watches {
			if !next[id] {
				unix.InotifyRmWatch(fd, uint32(id))
			}
		}
		watches = next
	}
	syncDirs()
	if len(watches) == 0 {
		unix.Close(pipe[0])
		unix.Close(pipe[1])
		unix.Close(fd)
		return nil, false
	}
	ch := make(chan struct{}, 1)
	go func() {
		defer close(ch)
		defer unix.Close(fd)
		defer unix.Close(pipe[0])
		defer wakeOnCancel(ctx, func() { unix.Close(pipe[1]) })()
		poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}, {Fd: int32(pipe[0]), Events: unix.POLLIN}}
		var buf [16384]byte
		for ctx.Err() == nil {
			_, err := unix.Poll(poll, -1)
			if err == unix.EINTR {
				continue
			}
			if err != nil || poll[1].Revents != 0 || poll[0].Revents&unix.POLLIN == 0 {
				return
			}
			// Even a queue overflow means the same thing to consumers: rescan.
			for ctx.Err() == nil {
				n, err := unix.Read(fd, buf[:])
				if err == unix.EINTR {
					continue
				}
				if err == unix.EAGAIN {
					break
				}
				if err != nil || n == 0 {
					return
				}
			}
			syncDirs()
			signal(ch)
			if len(watches) == 0 {
				return
			}
		}
	}()
	return ch, true
}
