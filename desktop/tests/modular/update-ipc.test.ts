// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { registerUpdateIpc } from '@/electron/ipc/update.ipc'
import { canAcceptRemoteUpdates } from '@/electron/updater/mac-update-files'

const mocks = vi.hoisted(() => ({
    packaged: true,
    handlers: new Map<string, () => Promise<object | null>>()
}))
vi.mock('electron', () => ({
    app: {
        get isPackaged() {
            return mocks.packaged
        }
    }
}))
vi.mock('@/electron/ipc/safe-handle', () => ({
    safeHandle: (channel: string, handler: () => Promise<object | null>) =>
        mocks.handlers.set(channel, handler)
}))
vi.mock('@/electron/updater', () => ({
    checkForUpdates: vi.fn(),
    downloadUpdate: vi.fn(),
    getUpdateStatus: vi.fn(),
    quitAndInstallUpdate: vi.fn()
}))
vi.mock('@/electron/service-bridge/modular-supervisor', () => ({
    getModularSupervisor: () => ({ remoteUpdatesSetting: async () => true })
}))

const INSTALLED = '/Applications/PAIR.app/Contents/MacOS/PAIR'
const ELSEWHERE = '/Users/me/Downloads/PAIR.app/Contents/MacOS/PAIR'
const original = (['platform', 'arch', 'execPath'] as const).map(
    name => [name, Object.getOwnPropertyDescriptor(process, name)] as const
)

function mac(platform: string, arch: string, execPath: string, packaged: boolean): void {
    Object.defineProperty(process, 'platform', { value: platform, configurable: true })
    Object.defineProperty(process, 'arch', { value: arch, configurable: true })
    Object.defineProperty(process, 'execPath', { value: execPath, configurable: true })
    mocks.packaged = packaged
}

beforeEach(() => {
    mocks.handlers.clear()
    registerUpdateIpc()
})

afterEach(() => {
    for (const [name, descriptor] of original)
        if (descriptor) Object.defineProperty(process, name, descriptor)
})

describe.each([
    ['darwin', 'arm64', INSTALLED, true, true, true],
    ['darwin', 'arm64', ELSEWHERE, true, false, true],
    ['darwin', 'arm64', INSTALLED, false, false, false],
    ['darwin', 'x64', INSTALLED, true, false, false],
    ['linux', 'arm64', INSTALLED, true, false, false],
    ['win32', 'arm64', INSTALLED, true, false, false]
])('on %s %s at %s, packaged %s', (platform, arch, execPath, packaged, accepts, offers) => {
    beforeEach(() => mac(platform, arch, execPath, packaged))

    it(`takes requests: ${accepts}`, () => {
        expect(canAcceptRemoteUpdates()).toBe(accepts)
    })

    it(`offers the switch: ${offers}`, async () => {
        await expect(mocks.handlers.get('update:get-remote-allowed')?.()).resolves.toEqual(
            offers ? { allowed: true } : null
        )
    })
})
