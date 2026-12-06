// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { Invite } from '@/shared/types/cluster'

class SimpleEmitter {
    private listeners = new Map<string, Array<(...args: never[]) => void>>()

    on(event: string, listener: (...args: never[]) => void): this {
        const list = this.listeners.get(event) ?? []
        list.push(listener)
        this.listeners.set(event, list)
        return this
    }

    emit(event: string): void {
        for (const listener of [...(this.listeners.get(event) ?? [])]) {
            listener()
        }
    }
}

class FakeTrayWindow extends SimpleEmitter {
    visible = false
    destroyed = false
    webContents = {
        isDestroyed: () => this.destroyed,
        send: vi.fn()
    }
    show = vi.fn(() => {
        this.visible = true
        this.emit('show')
    })
    hide = vi.fn(() => {
        this.visible = false
        this.emit('hide')
    })
    focus = vi.fn()
    destroy = vi.fn(() => {
        this.destroyed = true
        this.visible = false
        this.emit('closed')
    })
    isDestroyed = () => this.destroyed
    isVisible = () => this.visible
    setBounds = vi.fn()
    setWindowButtonVisibility = vi.fn()
    setAlwaysOnTop = vi.fn()
    setFullScreenable = vi.fn()
}

const mocks = vi.hoisted(() => {
    const trayListeners = new Map<string, Array<() => void>>()
    const state = {
        trayWin: null as FakeTrayWindow | null,
        trayDestroy: vi.fn(),
        emitTrayClick: () => {
            for (const fn of [...(trayListeners.get('click') ?? [])]) fn()
        },
        resetTray: () => {
            trayListeners.clear()
            state.trayWin = null
        },
        trayListeners,
        createOverviewWindow: vi.fn(),
        createTrayWindow: vi.fn(),
        wakeNodeInfoPoller: vi.fn(),
        stopBadge: vi.fn()
    }
    return state
})

vi.mock('electron', () => ({
    app: {
        whenReady: () => Promise.resolve(),
        focus: vi.fn(),
        quit: vi.fn()
    },
    BrowserWindow: {},
    Menu: {
        buildFromTemplate: () => ({})
    },
    nativeImage: {
        createFromBitmap: () => ({
            setTemplateImage: vi.fn(),
            resize: () => ({})
        })
    },
    screen: {
        getCursorScreenPoint: () => ({ x: 100, y: 10 }),
        getDisplayNearestPoint: () => ({
            workArea: { x: 0, y: 0, width: 1440, height: 900 }
        }),
        getPrimaryDisplay: () => ({
            workArea: { x: 0, y: 0, width: 1440, height: 900 }
        }),
        on: vi.fn(),
        removeListener: vi.fn()
    },
    Tray: class {
        on(event: string, listener: () => void) {
            const list = mocks.trayListeners.get(event) ?? []
            list.push(listener)
            mocks.trayListeners.set(event, list)
            return this
        }
        setToolTip = vi.fn()
        setImage = vi.fn()
        setContextMenu = vi.fn()
        setIgnoreDoubleClickEvents = vi.fn()
        popUpContextMenu = vi.fn()
        getBounds = () => ({ x: 100, y: 0, width: 22, height: 22 })
        destroy = mocks.trayDestroy
    }
}))

vi.mock('@/electron/window', () => ({
    createOverviewWindow: mocks.createOverviewWindow,
    getTrayWindow: () => (mocks.trayWin && !mocks.trayWin.isDestroyed() ? mocks.trayWin : null),
    createTrayWindow: () => {
        mocks.createTrayWindow()
        const win = new FakeTrayWindow()
        mocks.trayWin = win
        return win
    }
}))

vi.mock('@/electron/service-bridge/modular-state', () => ({
    getModularBridgeState: () => ({
        getWorkloads: () => ({})
    })
}))

vi.mock('@/electron/service-bridge/node-info-poller', () => ({
    wakeNodeInfoPoller: mocks.wakeNodeInfoPoller
}))

vi.mock('@/electron/tray-badge', () => ({
    startTrayBadge: () => mocks.stopBadge
}))

vi.mock('@/shared/utils/log', () => ({
    createStructuredLogger: () => ({
        info: vi.fn(),
        warn: vi.fn(),
        error: vi.fn(),
        verbose: vi.fn()
    })
}))

vi.mock('@/shared/utils/platform', () => ({
    currentPlatform: () => 'darwin'
}))

import { destroyTray, initTray } from '@/electron/tray'
import { publishPush } from '@/electron/service-bridge/push-bus'

function inviteFixture(state: Invite['state']): Invite {
    return {
        inviteId: 'inv-1',
        fromNodeId: 'peer-1',
        fromNodeUuid: 'uuid-peer-1',
        fromNodeName: 'Peer One',
        toNodeId: 'self-1',
        clusterId: 'cluster-1',
        clusterFriendlyName: 'Cluster',
        pin: null,
        state,
        reason: '',
        createdAt: 1_000,
        respondedAt: null
    }
}

describe('tray lazy window lifecycle and main-process invite opening', () => {
    beforeEach(() => {
        vi.useFakeTimers()
        mocks.resetTray()
        mocks.createOverviewWindow.mockReset()
        mocks.createTrayWindow.mockReset()
        mocks.wakeNodeInfoPoller.mockReset()
        mocks.stopBadge.mockReset()
        mocks.trayDestroy.mockReset()
    })

    afterEach(() => {
        destroyTray()
        vi.clearAllTimers()
        vi.useRealTimers()
    })

    it('defers tray window creation until first tray click and opens Overview on pending invites', async () => {
        await initTray()
        expect(mocks.createTrayWindow).not.toHaveBeenCalled()

        // A pending inbound invite opens Overview even while trayWindow does not exist.
        publishPush('cluster:invite-received', inviteFixture('failed'))
        expect(mocks.createOverviewWindow).not.toHaveBeenCalled()
        publishPush('cluster:invite-received', inviteFixture('pending'))
        expect(mocks.createOverviewWindow).toHaveBeenCalledTimes(1)

        // First tray click creates and shows the tray window lazily.
        mocks.emitTrayClick()
        expect(mocks.createTrayWindow).toHaveBeenCalledTimes(1)
        const win = mocks.trayWin
        if (!win) throw new Error('Expected tray window')
        expect(win.show).toHaveBeenCalledTimes(1)

        // Hiding cancels nothing early, then destroys after 60s of inactivity.
        win.hide()
        await vi.advanceTimersByTimeAsync(30_000)
        expect(win.destroy).not.toHaveBeenCalled()

        // Re-showing before 60s cancels the pending destruction.
        win.show()
        await vi.advanceTimersByTimeAsync(60_000)
        expect(win.destroy).not.toHaveBeenCalled()

        // Hiding for a full 60s destroys the idle tray window.
        win.hide()
        await vi.advanceTimersByTimeAsync(60_000)
        expect(win.destroy).toHaveBeenCalledTimes(1)
    })
})
