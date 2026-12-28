// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

var Version = "dev"

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println(Version)
		return
	}
	if err := runCommand(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func runCommand(args []string) error {
	sys, err := appUpdateSystem()
	if err != nil {
		return err
	}
	if len(args) != 3 || args[1] != "--data-dir" || !filepath.IsAbs(args[2]) ||
		(args[0] != "run" && args[0] != "resume") {
		return errors.New("usage: nvpair-app-updater run|resume --data-dir <absolute path>")
	}
	u := updater{
		sys: sys, dataDir: filepath.Clean(args[2]), applicationsDir: filepath.Dir(installedAppPath),
		logStep: func(r Record) {
			fmt.Fprintf(os.Stderr, "app update: %s %s -> %s reason=%s\n", r.Step, r.FromVersion, r.ToVersion, r.Reason)
		},
	}
	if args[0] == "resume" {
		return u.resume()
	}
	return u.run()
}
