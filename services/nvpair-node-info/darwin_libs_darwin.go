// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package main

import (
	"fmt"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

const (
	coreFoundationFrameworkPath = "/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation"
	ioKitFrameworkPath          = "/System/Library/Frameworks/IOKit.framework/IOKit"
	libSystemPath               = "/usr/lib/libSystem.B.dylib"

	kCFAllocatorDefault   uintptr = 0
	kCFStringEncodingUTF8 uint32  = 0x08000100
	kCFNumberSInt64Type   int64   = 4
	kIOMainPortDefault    uint32  = 0
	kernSuccess           int32   = 0
	notifyStatusOK        uint32  = 0
)

// darwinLibs holds process-wide purego library handles and pre-registered
// symbols for macOS frameworks. Handles are loaded once and never closed so Go
// runtime / GC activity cannot race with unloaded dylibs.
type darwinLibs struct {
	cfHandle     uintptr
	ioKitHandle  uintptr
	systemHandle uintptr

	cfGetTypeID                    func(cf uintptr) uint64
	cfStringGetTypeID              func() uint64
	cfDataGetTypeID                func() uint64
	cfNumberGetTypeID              func() uint64
	cfDictionaryGetTypeID          func() uint64
	cfStringCreateWithCString      func(alloc uintptr, cStr string, encoding uint32) uintptr
	cfStringGetLength              func(s uintptr) int64
	cfStringGetMaximumSizeEncoding func(length int64, encoding uint32) int64
	cfStringGetCString             func(s uintptr, buf *byte, bufSize int64, encoding uint32) bool
	cfDataGetLength                func(data uintptr) int64
	cfDataGetBytePtr               func(data uintptr) *byte
	cfNumberGetValue               func(num uintptr, numberType int64, valuePtr unsafe.Pointer) bool
	cfDictionaryGetValue           func(dict, key uintptr) uintptr
	cfRelease                      func(cf uintptr)

	ioServiceMatching                 func(name string) uintptr
	ioServiceGetMatchingServices      func(mainPort uint32, matching uintptr, existing *uint32) int32
	ioIteratorNext                    func(iter uint32) uint32
	ioObjectRelease                   func(obj uint32) int32
	ioObjectGetClass                  func(obj uint32, className *byte) int32
	ioRegistryEntryGetName            func(entry uint32, name *byte) int32
	ioRegistryEntryGetRegistryEntryID func(entry uint32, entryID *uint64) int32
	ioRegistryEntryCreateCFProperty   func(entry uint32, key, allocator uintptr, options uint32) uintptr
	iopsCopyPowerSourcesInfo          func() uintptr
	iopsGetProvidingPowerSourceType   func(snapshot uintptr) uintptr

	notifyRegisterCheck func(name string, outToken *int32) uint32
	notifyGetState      func(token int32, state *uint64) uint32
	notifyCancel        func(token int32) uint32

	cfStringTypeID     uint64
	cfDataTypeID       uint64
	cfNumberTypeID     uint64
	cfDictionaryTypeID uint64

	// Pre-interned CoreFoundation property keys (retained for process lifetime).
	keyModel               uintptr
	keyVRAMTotalMB         uintptr
	keyPerfStats           uintptr
	keyDeviceUtilization   uintptr
	keyGPUActivity         uintptr
	keyInUseSystemMemory   uintptr
	keyVRAMUsedBytes       uintptr
	keyInUseVidMemoryBytes uintptr
	keyVRAMFreeBytes       uintptr
}

var (
	darwinLibsOnce sync.Once
	darwinLibsInst *darwinLibs
	darwinLibsErr  error
)

func getDarwinLibs() (*darwinLibs, error) {
	darwinLibsOnce.Do(func() {
		darwinLibsInst, darwinLibsErr = initDarwinLibs()
	})
	return darwinLibsInst, darwinLibsErr
}

func initDarwinLibs() (*darwinLibs, error) {
	cfHandle, err := purego.Dlopen(coreFoundationFrameworkPath, purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, fmt.Errorf("dlopen CoreFoundation: %w", err)
	}
	ioKitHandle, err := purego.Dlopen(ioKitFrameworkPath, purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, fmt.Errorf("dlopen IOKit: %w", err)
	}
	systemHandle, err := purego.Dlopen(libSystemPath, purego.RTLD_LAZY|purego.RTLD_GLOBAL)
	if err != nil {
		return nil, fmt.Errorf("dlopen libSystem: %w", err)
	}

	libs := &darwinLibs{
		cfHandle:     cfHandle,
		ioKitHandle:  ioKitHandle,
		systemHandle: systemHandle,
	}

	purego.RegisterLibFunc(&libs.cfGetTypeID, cfHandle, "CFGetTypeID")
	purego.RegisterLibFunc(&libs.cfStringGetTypeID, cfHandle, "CFStringGetTypeID")
	purego.RegisterLibFunc(&libs.cfDataGetTypeID, cfHandle, "CFDataGetTypeID")
	purego.RegisterLibFunc(&libs.cfNumberGetTypeID, cfHandle, "CFNumberGetTypeID")
	purego.RegisterLibFunc(&libs.cfDictionaryGetTypeID, cfHandle, "CFDictionaryGetTypeID")
	purego.RegisterLibFunc(&libs.cfStringCreateWithCString, cfHandle, "CFStringCreateWithCString")
	purego.RegisterLibFunc(&libs.cfStringGetLength, cfHandle, "CFStringGetLength")
	purego.RegisterLibFunc(&libs.cfStringGetMaximumSizeEncoding, cfHandle, "CFStringGetMaximumSizeForEncoding")
	purego.RegisterLibFunc(&libs.cfStringGetCString, cfHandle, "CFStringGetCString")
	purego.RegisterLibFunc(&libs.cfDataGetLength, cfHandle, "CFDataGetLength")
	purego.RegisterLibFunc(&libs.cfDataGetBytePtr, cfHandle, "CFDataGetBytePtr")
	purego.RegisterLibFunc(&libs.cfNumberGetValue, cfHandle, "CFNumberGetValue")
	purego.RegisterLibFunc(&libs.cfDictionaryGetValue, cfHandle, "CFDictionaryGetValue")
	purego.RegisterLibFunc(&libs.cfRelease, cfHandle, "CFRelease")

	purego.RegisterLibFunc(&libs.ioServiceMatching, ioKitHandle, "IOServiceMatching")
	purego.RegisterLibFunc(&libs.ioServiceGetMatchingServices, ioKitHandle, "IOServiceGetMatchingServices")
	purego.RegisterLibFunc(&libs.ioIteratorNext, ioKitHandle, "IOIteratorNext")
	purego.RegisterLibFunc(&libs.ioObjectRelease, ioKitHandle, "IOObjectRelease")
	purego.RegisterLibFunc(&libs.ioObjectGetClass, ioKitHandle, "IOObjectGetClass")
	purego.RegisterLibFunc(&libs.ioRegistryEntryGetName, ioKitHandle, "IORegistryEntryGetName")
	purego.RegisterLibFunc(&libs.ioRegistryEntryGetRegistryEntryID, ioKitHandle, "IORegistryEntryGetRegistryEntryID")
	purego.RegisterLibFunc(&libs.ioRegistryEntryCreateCFProperty, ioKitHandle, "IORegistryEntryCreateCFProperty")
	purego.RegisterLibFunc(&libs.iopsCopyPowerSourcesInfo, ioKitHandle, "IOPSCopyPowerSourcesInfo")
	purego.RegisterLibFunc(&libs.iopsGetProvidingPowerSourceType, ioKitHandle, "IOPSGetProvidingPowerSourceType")

	purego.RegisterLibFunc(&libs.notifyRegisterCheck, systemHandle, "notify_register_check")
	purego.RegisterLibFunc(&libs.notifyGetState, systemHandle, "notify_get_state")
	purego.RegisterLibFunc(&libs.notifyCancel, systemHandle, "notify_cancel")

	libs.cfStringTypeID = libs.cfStringGetTypeID()
	libs.cfDataTypeID = libs.cfDataGetTypeID()
	libs.cfNumberTypeID = libs.cfNumberGetTypeID()
	libs.cfDictionaryTypeID = libs.cfDictionaryGetTypeID()

	libs.keyModel = libs.cfStringCreateWithCString(kCFAllocatorDefault, "model", kCFStringEncodingUTF8)
	libs.keyVRAMTotalMB = libs.cfStringCreateWithCString(kCFAllocatorDefault, "VRAM,totalMB", kCFStringEncodingUTF8)
	libs.keyPerfStats = libs.cfStringCreateWithCString(kCFAllocatorDefault, "PerformanceStatistics", kCFStringEncodingUTF8)
	libs.keyDeviceUtilization = libs.cfStringCreateWithCString(kCFAllocatorDefault, "Device Utilization %", kCFStringEncodingUTF8)
	libs.keyGPUActivity = libs.cfStringCreateWithCString(kCFAllocatorDefault, "GPU Activity(%)", kCFStringEncodingUTF8)
	libs.keyInUseSystemMemory = libs.cfStringCreateWithCString(kCFAllocatorDefault, "In use system memory", kCFStringEncodingUTF8)
	libs.keyVRAMUsedBytes = libs.cfStringCreateWithCString(kCFAllocatorDefault, "vramUsedBytes", kCFStringEncodingUTF8)
	libs.keyInUseVidMemoryBytes = libs.cfStringCreateWithCString(kCFAllocatorDefault, "inUseVidMemoryBytes", kCFStringEncodingUTF8)
	libs.keyVRAMFreeBytes = libs.cfStringCreateWithCString(kCFAllocatorDefault, "vramFreeBytes", kCFStringEncodingUTF8)

	return libs, nil
}

func (l *darwinLibs) readCFString(ref uintptr) (string, bool) {
	if ref == 0 || l.cfGetTypeID(ref) != l.cfStringTypeID {
		return "", false
	}
	length := l.cfStringGetLength(ref)
	if length < 0 {
		return "", false
	}
	if length == 0 {
		return "", true
	}
	bufSize := l.cfStringGetMaximumSizeEncoding(length, kCFStringEncodingUTF8) + 1
	if bufSize <= 1 || bufSize > 64*1024 {
		return "", false
	}
	buf := make([]byte, bufSize)
	if !l.cfStringGetCString(ref, &buf[0], bufSize, kCFStringEncodingUTF8) {
		return "", false
	}
	return cStringFromBuf(buf), true
}

func (l *darwinLibs) readCFDataString(ref uintptr) (string, bool) {
	if ref == 0 || l.cfGetTypeID(ref) != l.cfDataTypeID {
		return "", false
	}
	length := l.cfDataGetLength(ref)
	if length <= 0 || length > 4096 {
		return "", false
	}
	ptr := l.cfDataGetBytePtr(ref)
	if ptr == nil {
		return "", false
	}
	raw := string(unsafe.Slice(ptr, int(length)))
	return cStringFromBuf([]byte(raw)), true
}

func (l *darwinLibs) readCFUint64(ref uintptr) (uint64, bool) {
	if ref == 0 || l.cfGetTypeID(ref) != l.cfNumberTypeID {
		return 0, false
	}
	var val int64
	if !l.cfNumberGetValue(ref, kCFNumberSInt64Type, unsafe.Pointer(&val)) || val < 0 {
		return 0, false
	}
	return uint64(val), true
}

// readCFDictUint64Ptr reads an integer counter from dict. CFDictionaryGetValue
// returns a borrowed reference under CoreFoundation's Get Rule, so the caller
// must not CFRelease the value ref.
func (l *darwinLibs) readCFDictUint64Ptr(dict, key uintptr) *uint64 {
	if dict == 0 || key == 0 {
		return nil
	}
	valRef := l.cfDictionaryGetValue(dict, key)
	if valRef == 0 {
		return nil
	}
	u, ok := l.readCFUint64(valRef)
	if !ok {
		return nil
	}
	return &u
}

func cStringFromBuf(buf []byte) string {
	for i, b := range buf {
		if b == 0 {
			return string(buf[:i])
		}
	}
	return string(buf)
}
