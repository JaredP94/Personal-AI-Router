// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// isolatedCommandRegistry hands bundled manifests to tests that run real
// installs and uninstalls. Redirecting HOME confines the "~" paths, but a
// bundled manifest also names absolute ones: oMLX's uninstall removes
// /Applications/oMLX.app. Every path such a test could create or delete has to
// sit inside the isolation root, and the vendor's own uninstall command must
// not be runnable at all, or running the suite deletes the developer's
// installed engine.
func TestIsolatedCommandRegistryConfinesEveryPath(t *testing.T) {
	for _, engine := range []string{"omlx", "lmstudio"} {
		t.Run(engine, func(t *testing.T) {
			resolutionRoot(t)
			root, err := os.UserHomeDir()
			if err != nil {
				t.Fatal(err)
			}
			reg := isolatedCommandRegistry(t, engine, root)
			manifest, ok := reg.Get(engine)
			if !ok {
				t.Fatalf("isolated registry has no %s", engine)
			}
			platform, ok := manifest.Platforms[runtime.GOOS+"/"+runtime.GOARCH]
			if !ok {
				t.Fatal("isolated registry has no host platform block")
			}

			paths := map[string][]string{
				"detect":          platform.Detect,
				"detect_requires": platform.DetectRequires,
				"models_dir":      {platform.ModelsDir},
			}
			if install := platform.Install; install != nil {
				paths["install.creates"] = []string{install.Creates}
				if install.DiskImage != nil {
					paths["install.disk_image.into"] = []string{install.DiskImage.Into}
				}
			}
			if uninstall := platform.Uninstall; uninstall != nil {
				paths["uninstall.remove"] = uninstall.Remove
				paths["uninstall.cli_roots"] = uninstall.CLIRoots
				if len(uninstall.Run) != 0 {
					t.Errorf("uninstall.run = %q: the vendor's uninstall command is still runnable", uninstall.Run)
				}
			}
			for field, values := range paths {
				for _, value := range values {
					if value == "" || strings.Contains(value, "{") {
						continue // unset, or resolved by the executor under its own base directory
					}
					resolved := filepath.Clean(expandPath(value))
					if resolved != root && !strings.HasPrefix(resolved, root+string(filepath.Separator)) {
						t.Errorf("%s names %q, outside the isolation root %q", field, resolved, root)
					}
				}
			}
		})
	}
}
