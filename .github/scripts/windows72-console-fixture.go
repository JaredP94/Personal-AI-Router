// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"
)

func main() {
	if len(os.Args) != 2 || os.Args[1] != "probe-stdio" {
		os.Exit(81)
	}
	k := syscall.NewLazyDLL("kernel32.dll")
	var ids [16]uint32
	n, _, _ := k.NewProc("GetConsoleProcessList").Call(uintptr(unsafe.Pointer(&ids[0])), uintptr(len(ids)))
	hwnd, _, _ := k.NewProc("GetConsoleWindow").Call()
	var mode uint32
	x, _, _ := k.NewProc("GetConsoleMode").Call(uintptr(syscall.Stdin), uintptr(unsafe.Pointer(&mode)))
	if n == 0 || n > uintptr(len(ids)) || hwnd == 0 || x == 0 || mode&1 == 0 {
		os.Exit(82)
	}
	s := make(chan os.Signal, 1)
	signal.Notify(s, os.Interrupt)
	defer signal.Stop(s)
	fmt.Println("PAIR #72 disposable visible Ctrl-C console")
	data, _ := json.Marshal(map[string]any{"console_pids": ids[:n], "hwnd": hwnd, "pid": os.Getpid()})
	dir := os.Getenv("PAIR_CONSOLE_EVIDENCE")
	if err := os.WriteFile(filepath.Join(dir, "ready-tmp"), data, 0600); err != nil {
		panic(err)
	}
	if err := os.Rename(filepath.Join(dir, "ready-tmp"), filepath.Join(dir, "ready.json")); err != nil {
		panic(err)
	}
	select {
	case got := <-s:
		if got != os.Interrupt {
			os.Exit(83)
		}
		if err := os.WriteFile(filepath.Join(dir, "interrupt"), []byte("os.Interrupt"), 0600); err != nil {
			panic(err)
		}
		os.Exit(73)
	case <-time.After(time.Minute):
		os.Exit(84)
	}
}
