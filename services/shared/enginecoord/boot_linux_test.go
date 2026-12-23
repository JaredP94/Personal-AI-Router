// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package enginecoord

import (
	"bytes"
	"errors"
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

	bootPreflightEnv = "PAIR_ENGINECOORD_TEST_PREFLIGHT"
)

// The child owns a user and mount namespace, so its mounts reach nothing else.
// The test skips only when a preflight child or its harmless mount is refused,
// as where unprivileged user namespaces are forbidden. After the preflight a
// refused namespace or mount is a failure.
func TestBootIDRefusesCoveredValue(t *testing.T) {
	id, err := BootID()
	must(t, err)
	fakes := testParent(t)
	requireMountNamespace(t, fakes)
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
			cmd.SysProcAttr = mountNamespace()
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

func mountNamespace() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
}

// requireMountNamespace skips the test if this system refuses the namespaces or
// a bind mount inside them, and fails it on any other problem.
func requireMountNamespace(t *testing.T, scratch string) {
	t.Helper()
	source, target := filepath.Join(scratch, "preflight-source"), filepath.Join(scratch, "preflight-target")
	must(t, os.WriteFile(source, nil, 0o600))
	must(t, os.WriteFile(target, nil, 0o600))
	cmd := helper(t, "bootmount", "")
	cmd.Args[1] = "-test.run=^TestBootMountProcess$"
	cmd.Env = append(cmd.Env, bootPreflightEnv+"=1", bootSourceEnv+"="+source, bootTargetEnv+"="+target)
	cmd.SysProcAttr = mountNamespace()
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		var errno syscall.Errno
		if errors.As(err, &errno) && refused(errno) {
			t.Skipf("namespaces refused: %v", errno)
		}
		t.Fatalf("preflight child did not start: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("preflight child failed: %v %s", err, out.String())
	}
	line, _, _ := strings.Cut(out.String(), "\n")
	var errno int
	if _, err := fmt.Sscanf(line, "preflight mount errno %d", &errno); err != nil {
		t.Fatalf("preflight child did not report: %s", out.String())
	}
	if errno == 0 {
		return
	}
	if refused(syscall.Errno(errno)) {
		t.Skipf("mount in a namespace refused: %v", syscall.Errno(errno))
	}
	t.Fatalf("preflight mount failed: %v", syscall.Errno(errno))
}

func refused(errno syscall.Errno) bool {
	switch errno {
	case syscall.EPERM, syscall.EACCES, syscall.ENOSYS, syscall.EINVAL, syscall.ENOSPC, syscall.EUSERS:
		return true
	}
	return false
}

func TestBootMountProcess(t *testing.T) {
	if os.Getenv(helperEnv) != "bootmount" {
		return
	}
	source, target := os.Getenv(bootSourceEnv), os.Getenv(bootTargetEnv)
	if os.Getenv(bootPreflightEnv) != "" {
		var errno syscall.Errno
		if err := unix.Mount(source, target, "", unix.MS_BIND, ""); err != nil && !errors.As(err, &errno) {
			t.Fatal(err)
		}
		fmt.Printf("preflight mount errno %d\n", int(errno))
		return
	}
	if source != "" {
		must(t, unix.Mount(source, target, "", unix.MS_BIND, ""))
		// The mount must be what a plain read now sees.
		data, err := os.ReadFile(kernelBootID)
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
