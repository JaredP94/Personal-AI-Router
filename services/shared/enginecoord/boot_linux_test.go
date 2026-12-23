// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package enginecoord

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

const (
	bootSourceEnv = "PAIR_ENGINECOORD_TEST_SOURCE"
	bootTargetEnv = "PAIR_ENGINECOORD_TEST_TARGET"
	bootParentEnv = "PAIR_ENGINECOORD_TEST_BOOT"
	kernelBootID  = "/proc/sys/kernel/random/boot_id"
	coveringID    = "11111111-2222-3333-4444-555555555555"
)

// The child owns a user and mount namespace, so its mounts reach nothing else.
// A refused namespace or mount is a failure, never a skip.
func TestBootIDRefusesCoveredValue(t *testing.T) {
	id, err := BootID()
	must(t, err)
	fakes := testParent(t)
	file := filepath.Join(fakes, "boot_id")
	must(t, os.WriteFile(file, []byte(coveringID+"\n"), 0o600))
	random := filepath.Join(fakes, "random")
	must(t, os.MkdirAll(random, 0o700))
	must(t, os.WriteFile(filepath.Join(random, "boot_id"), []byte(coveringID+"\n"), 0o600))
	proc := filepath.Join(fakes, "proc")
	must(t, os.MkdirAll(filepath.Join(proc, "sys/kernel/random"), 0o700))
	must(t, os.WriteFile(filepath.Join(proc, "sys/kernel/random/boot_id"), []byte(coveringID+"\n"), 0o600))
	for _, tc := range []struct{ name, source, target, want string }{
		{"no mount", "", "", id},
		{"file over value", file, kernelBootID, "refused"},
		{"procfs file over value", "/proc/sys/kernel/random/uuid", kernelBootID, "refused"},
		{"directory over parent", random, "/proc/sys/kernel/random", "refused"},
		{"directory over proc", proc, "/proc", "refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := helper(t, "bootmount", "")
			cmd.Args[1] = "-test.run=^TestBootMountProcess$"
			cmd.Env = append(cmd.Env, bootSourceEnv+"="+tc.source, bootTargetEnv+"="+tc.target, bootParentEnv+"="+id)
			cmd.SysProcAttr = &syscall.SysProcAttr{
				Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
				UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
				GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("mount child failed: %v %s", err, out)
			}
			if !strings.Contains(string(out), "child result "+tc.want+"\n") {
				t.Errorf("child did not report %s: %s", tc.want, out)
			}
		})
	}
	after, err := BootID()
	must(t, err)
	if after != id {
		t.Error("child mount reached the parent")
	}
}

func TestBootMountProcess(t *testing.T) {
	if os.Getenv(helperEnv) != "bootmount" {
		return
	}
	source, target := os.Getenv(bootSourceEnv), os.Getenv(bootTargetEnv)
	if source != "" {
		must(t, unix.Mount(source, target, "", unix.MS_BIND, ""))
		// The mount must be what a plain read now sees.
		path := kernelBootID
		data, err := os.ReadFile(path)
		must(t, err)
		if strings.TrimSpace(string(data)) == os.Getenv(bootParentEnv) {
			t.Fatal("mount does not cover the value")
		}
	}
	id, err := BootID()
	if err != nil {
		id = "refused"
	}
	fmt.Println("child result " + id)
}

func TestOpenProcRootRefusesOtherDirectories(t *testing.T) {
	alias := filepath.Join(testParent(t), "proc")
	must(t, os.Symlink("/proc", alias))
	for _, tc := range []struct{ name, path string }{
		{"procfs below its root", "/proc/sys"},
		{"another filesystem", testParent(t)},
		{"link to proc", alias},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fd, err := openProcRoot(tc.path)
			if err == nil {
				must(t, unix.Close(fd))
				t.Error("accepted a directory that is not the proc root")
			}
		})
	}
	fd, err := openProcRoot("/proc")
	must(t, err)
	must(t, unix.Close(fd))
}
