// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package dirwatch

import (
	"context"
	"syscall"

	"golang.org/x/sys/unix"
)

func register(kq int, event unix.Kevent_t) error {
	for {
		_, err := unix.Kevent(kq, []unix.Kevent_t{event}, nil, nil)
		if err != unix.EINTR {
			return err
		}
	}
}

func watch(ctx context.Context, paths []string) (<-chan struct{}, bool) {
	// Darwin has no Kqueue1/Pipe2; don't leak descriptors to a concurrent exec.
	syscall.ForkLock.RLock()
	kq, err := unix.Kqueue()
	if err != nil {
		syscall.ForkLock.RUnlock()
		return nil, false
	}
	unix.CloseOnExec(kq)
	var pipe [2]int
	err = unix.Pipe(pipe[:])
	if err == nil {
		unix.CloseOnExec(pipe[0])
		unix.CloseOnExec(pipe[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		unix.Close(kq)
		return nil, false
	}
	dirs := make(map[string]int)
	closeDirs := func() {
		for path, fd := range dirs {
			unix.Close(fd)
			delete(dirs, path)
		}
	}
	cleanup := func() {
		closeDirs()
		unix.Close(pipe[0])
		unix.Close(kq)
	}
	syncDirs := func() {
		// A renamed ancestor can strand a descendant's otherwise valid vnode.
		// Reopen paths before signalling consumers so their rescan also covers
		// changes made while the new registrations were being installed.
		closeDirs()
		wanted := make(map[string]bool)
		attach := func(path string) bool {
			if _, ok := dirs[path]; ok {
				return true
			}
			fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_EVTONLY, 0)
			if err != nil {
				return false
			}
			if register(kq, unix.Kevent_t{Ident: uint64(fd), Filter: unix.EVFILT_VNODE, Flags: unix.EV_ADD | unix.EV_CLEAR, Fflags: unix.NOTE_WRITE | unix.NOTE_DELETE | unix.NOTE_RENAME | unix.NOTE_ATTRIB | unix.NOTE_REVOKE}) != nil {
				unix.Close(fd)
				return false
			}
			dirs[path] = fd
			return true
		}
		for _, target := range paths {
			wanted[nearest(target, attach)] = true
		}
		for path, fd := range dirs {
			if !wanted[path] {
				unix.Close(fd)
				delete(dirs, path)
			}
		}
	}
	syncDirs()
	if len(dirs) == 0 || register(kq, unix.Kevent_t{Ident: uint64(pipe[0]), Filter: unix.EVFILT_READ, Flags: unix.EV_ADD}) != nil {
		unix.Close(pipe[1])
		cleanup()
		return nil, false
	}
	ch := make(chan struct{}, 1)
	go func() {
		defer close(ch)
		defer cleanup()
		defer wakeOnCancel(ctx, func() { unix.Close(pipe[1]) })()
		var events [16]unix.Kevent_t
		for ctx.Err() == nil {
			n, err := unix.Kevent(kq, nil, events[:], nil)
			if err == unix.EINTR {
				continue
			}
			if err != nil {
				return
			}
			for _, ev := range events[:n] {
				if ev.Filter == unix.EVFILT_READ || ev.Flags&unix.EV_ERROR != 0 {
					return
				}
			}
			syncDirs()
			signal(ch)
			if len(dirs) == 0 {
				return
			}
		}
	}()
	return ch, true
}
