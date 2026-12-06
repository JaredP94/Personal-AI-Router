// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import * as electron from 'electron'

export type PowerEvent =
    | 'suspend'
    | 'resume'
    | 'lock-screen'
    | 'unlock-screen'
    | 'on-battery'
    | 'on-ac'

const POWER_EVENTS: readonly PowerEvent[] = [
    'suspend',
    'resume',
    'lock-screen',
    'unlock-screen',
    'on-battery',
    'on-ac'
]

type PowerEventListener = (event: PowerEvent) => void

const listeners = new Set<PowerEventListener>()
const eventHandlers = new Map<PowerEvent, () => void>()

let bound = false
let suspended = false
let screenLocked = false
let onBattery = false

function getPowerMonitor(): Electron.PowerMonitor | undefined {
    try {
        return 'powerMonitor' in electron ? electron.powerMonitor : undefined
    } catch {
        return undefined
    }
}

function emitPowerEvent(event: PowerEvent): void {
    switch (event) {
        case 'suspend':
            suspended = true
            break
        case 'resume':
            suspended = false
            break
        case 'lock-screen':
            screenLocked = true
            break
        case 'unlock-screen':
            screenLocked = false
            break
        case 'on-battery':
            onBattery = true
            break
        case 'on-ac':
            onBattery = false
            break
    }

    for (const listener of [...listeners]) {
        listener(event)
    }
}

function bindPowerMonitor(): void {
    const pm = getPowerMonitor()
    if (bound || !pm || typeof pm.on !== 'function') return
    bound = true
    onBattery = typeof pm.isOnBatteryPower === 'function' ? pm.isOnBatteryPower() : false

    const emitter: NodeJS.EventEmitter = pm
    for (const event of POWER_EVENTS) {
        const handler = (): void => {
            emitPowerEvent(event)
        }
        eventHandlers.set(event, handler)
        emitter.on(event, handler)
    }
}

function unbindPowerMonitor(): void {
    if (!bound) return
    bound = false
    suspended = false
    screenLocked = false
    onBattery = false

    const pm = getPowerMonitor()
    if (pm) {
        const emitter: NodeJS.EventEmitter = pm
        for (const [event, handler] of eventHandlers) {
            if (typeof emitter.removeListener === 'function') {
                emitter.removeListener(event, handler)
            } else if (typeof emitter.off === 'function') {
                emitter.off(event, handler)
            }
        }
    }
    eventHandlers.clear()
}

export function subscribePowerEvents(listener: PowerEventListener): () => void {
    bindPowerMonitor()
    listeners.add(listener)
    return () => {
        if (!listeners.delete(listener)) return
        if (listeners.size === 0) unbindPowerMonitor()
    }
}

export function isSystemSuspended(): boolean {
    return suspended
}

export function isScreenLocked(): boolean {
    return screenLocked
}

export function isOnBatteryPower(): boolean {
    const pm = getPowerMonitor()
    if (!bound && pm && typeof pm.isOnBatteryPower === 'function') {
        return pm.isOnBatteryPower()
    }
    return onBattery
}
