// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package main

import (
	"context"
	"fmt"
	"log"
)

func detectGPUs() []GPUInfo {
	entries, err := readDarwinIOAcceleratorEntries(context.Background())
	if err != nil {
		log.Printf("GPU detection error: %v", err)
		return nil
	}
	return staticGPUsFromEntries(entries, cachedDarwinMemoryTotal())
}

func readDarwinIOAcceleratorEntries(ctx context.Context) ([]ioRegistryEntry, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	libs, err := getDarwinLibs()
	if err != nil {
		return nil, fmt.Errorf("load darwin libraries: %w", err)
	}
	matching := libs.ioServiceMatching("IOAccelerator")
	if matching == 0 {
		return nil, fmt.Errorf("IOServiceMatching(IOAccelerator) failed")
	}
	var iter uint32
	// IOServiceGetMatchingServices always consumes matching, even on failure.
	if kr := libs.ioServiceGetMatchingServices(kIOMainPortDefault, matching, &iter); kr != kernSuccess {
		return nil, fmt.Errorf("IOServiceGetMatchingServices(IOAccelerator) failed: %d", kr)
	}
	if iter == 0 {
		return nil, nil
	}
	defer libs.ioObjectRelease(iter)

	var entries []ioRegistryEntry
	for {
		entry := libs.ioIteratorNext(iter)
		if entry == 0 {
			break
		}
		entries = append(entries, readIOAcceleratorEntry(libs, entry))
	}
	return entries, nil
}

func readIOAcceleratorEntry(libs *darwinLibs, entry uint32) ioRegistryEntry {
	defer libs.ioObjectRelease(entry)
	var out ioRegistryEntry
	_ = libs.ioRegistryEntryGetRegistryEntryID(entry, &out.EntryID)

	var nameBuf [128]byte
	if libs.ioRegistryEntryGetName(entry, &nameBuf[0]) == kernSuccess {
		out.EntryName = cStringFromBuf(nameBuf[:])
	}

	var classBuf [128]byte
	if libs.ioObjectGetClass(entry, &classBuf[0]) == kernSuccess {
		out.ObjectClass = cStringFromBuf(classBuf[:])
	}

	if modelRef := libs.ioRegistryEntryCreateCFProperty(entry, libs.keyModel, kCFAllocatorDefault, 0); modelRef != 0 {
		if s, ok := libs.readCFString(modelRef); ok {
			out.Model = s
		} else if s, ok := libs.readCFDataString(modelRef); ok {
			out.Model = s
		}
		libs.cfRelease(modelRef)
	}

	if vramTotalRef := libs.ioRegistryEntryCreateCFProperty(entry, libs.keyVRAMTotalMB, kCFAllocatorDefault, 0); vramTotalRef != 0 {
		if v, ok := libs.readCFUint64(vramTotalRef); ok {
			out.VRAMTotalMB = v
		}
		libs.cfRelease(vramTotalRef)
	}

	if perfRef := libs.ioRegistryEntryCreateCFProperty(entry, libs.keyPerfStats, kCFAllocatorDefault, 0); perfRef != 0 {
		if libs.cfGetTypeID(perfRef) == libs.cfDictionaryTypeID {
			out.Performance = ioRegistryPerformance{
				DeviceUtilization:   libs.readCFDictUint64Ptr(perfRef, libs.keyDeviceUtilization),
				GPUActivity:         libs.readCFDictUint64Ptr(perfRef, libs.keyGPUActivity),
				InUseSystemMemory:   libs.readCFDictUint64Ptr(perfRef, libs.keyInUseSystemMemory),
				VRAMUsedBytes:       libs.readCFDictUint64Ptr(perfRef, libs.keyVRAMUsedBytes),
				InUseVidMemoryBytes: libs.readCFDictUint64Ptr(perfRef, libs.keyInUseVidMemoryBytes),
				VRAMFreeBytes:       libs.readCFDictUint64Ptr(perfRef, libs.keyVRAMFreeBytes),
			}
		}
		libs.cfRelease(perfRef)
	}

	return out
}
