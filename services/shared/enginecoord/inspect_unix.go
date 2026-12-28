// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package enginecoord

import (
	"errors"
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

func peekStore(parent string, resource Resource) ([]byte, error) {
	name, err := resource.storeName()
	if err != nil {
		return nil, err
	}
	p, err := walkDirectory(parent, true)
	if p < 0 || err != nil {
		return nil, err // a missing component on a supported filesystem is clear
	}
	defer unix.Close(p)
	if err := checkFilesystem(p); err != nil {
		return nil, err
	}
	if err := validateParent(p); err != nil {
		return nil, err
	}
	data, err := peekStoreData(p, name)
	if err != nil {
		return nil, err
	}
	control, err := unix.Openat(p, controlName, dirFlags, 0)
	if errors.Is(err, unix.ENOENT) {
		return data, nil
	}
	if err != nil {
		return nil, namespaceOpenError(p, controlName, "open control directory", err)
	}
	defer unix.Close(control)
	if err := checkEntryIdentity(p, controlName, control, controlDirectory); err != nil {
		return nil, err
	}
	if err := checkFilesystem(control); err != nil {
		return nil, err
	}
	marker, err := openReadStoreEntry(control, name+".initialized", false)
	if err != nil {
		return nil, err
	}
	if marker == nil {
		return data, nil
	}
	defer marker.Close()
	var st unix.Stat_t
	if err := unix.Fstat(int(marker.Fd()), &st); err != nil {
		return nil, fmt.Errorf("stat initialization marker: %w", err)
	}
	if st.Size != 0 {
		return nil, unsafe(UnsafeOther, "unexpected initialization marker contents")
	}
	if data != nil {
		return data, nil
	}
	// First publication can place the marker and rename the data between the
	// initial reads. Read the data once more before calling it damaged.
	data, err = peekStoreData(p, name)
	if data == nil && err == nil {
		err = errStoreMissing
	}
	return data, err
}

func peekStoreData(parent int, name string) ([]byte, error) {
	file, err := openReadStoreEntry(parent, name, false)
	if file == nil || err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) {
			err = pathErr.Err
		}
		return nil, fmt.Errorf("read store: %w", err)
	}
	return data, nil
}
