// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { app, dialog, session } from 'electron'
import { electronApp, is } from '@electron-toolkit/utils'

import { buildCspHeader } from '@/electron/csp'
import { registerApplicationIconMenu } from '@/electron/application-icon-menu'
import { createOverviewWindow } from '@/electron/window'
import { registerWindowShortcuts } from '@/electron/window-shortcuts'
import { initTray, destroyTray } from '@/electron/tray'
import { createStructuredLogger } from '@/shared/utils/log'
import {
    loadUiConfig,
    isMacHelperSetupComplete,
    setMacHelperSetupComplete
} from '@/electron/config/ui-config'
import { currentPlatform } from '@/shared/utils/platform'
import { APP_DISPLAY_NAME, APP_EXIT_ARGUMENT, APP_ID } from '@/shared/constants/app'
import { migrateAppData } from '@/electron/path'
import { macPrivilege } from '@/electron/services/mac-privilege-service'
import { runMacHelperSetup } from '@/electron/services/mac-helper-setup'

import { registerAllIpc } from '@/electron/ipc'
import {
    destroyConnector,
    destroyConnectorSync,
    getConnectorStatus,
    initializeConnector
} from '@/electron/connector'
import { initializeUpdater } from '@/electron/updater'
import { initializeRemoteUpdates, stopRemoteUpdates } from '@/electron/updater/remote-update'
import { ensureNvpairOnPath } from '@/electron/nvpair-command'
import { isAppDataWipeScheduled } from '@/electron/app-data-wipe-orchestrator'
import { destroyInferenceDemoSync, stopInferenceDemo } from '@/electron/inference-demo'
import { startEventLoopMonitor } from '@/electron/event-loop-monitor'
import { getModularSupervisor } from '@/electron/service-bridge/modular-supervisor'
import {
    type StartupAction,
    confirmUpdateWhenHealthy,
    handleUnfinishedUpdate,
    reportUpdateOutcome
} from '@/electron/updater/mac-recovery'

const gotTheLock = app.requestSingleInstanceLock()
const exitRequested = process.argv.includes(APP_EXIT_ARGUMENT)
const startupAction: StartupAction =
    gotTheLock && !exitRequested && app.isPackaged && currentPlatform() === 'darwin'
        ? handleUnfinishedUpdate(app.getPath('userData'), app.getVersion())
        : 'continue'

if (startupAction !== 'exit') {
    if (is.dev || process.env.NVPAIR_DEBUG_ELECTRON === '1') {
        app.commandLine.appendSwitch('enable-logging')
        app.commandLine.appendSwitch('disable-http-cache')
    }

    if (currentPlatform() === 'win32') {
        // This prevents the GPU process crash on Windows
        // app.commandLine.appendSwitch('disable-gpu-sandbox')
        // But we still want hardware acceleration, so we add:
        // app.commandLine.appendSwitch('enable-unsafe-webgpu')
        // And this fixes the DirectX initialization race condition
        // app.commandLine.appendSwitch('use-angle', 'gl')
    }
}

if (!gotTheLock || exitRequested) {
    // A launched Exit action should stop here instead of initializing a new app.
    app.quit()
} else if (startupAction === 'exit') {
    // Do not register listeners or touch settings while the helper is working.
    app.exit(0)
} else {
    // Handle the event when a second instance is launched
    app.on('second-instance', (_event, commandLine, _workingDirectory, _additionalData) => {
        if (commandLine.includes(APP_EXIT_ARGUMENT)) {
            app.quit()
            return
        }
        createOverviewWindow()
    })

    // macOS fires `activate` when the Dock/Launchpad icon is clicked on an
    // already-running app — no new process, so `second-instance` never fires.
    // Without this the overview window never reopens after being closed, because
    // the tray keeps the process alive (`window-all-closed` is a no-op).
    // `createOverviewWindow` focuses the existing window if one is open, so this
    // is safe to call unconditionally.
    app.on('activate', () => {
        createOverviewWindow()
    })

    // Started before the app does any work so startup, runtime, and teardown are
    // all covered — a stall during any of them makes every other timing in the log
    // untrustworthy.
    startEventLoopMonitor()

    // Only the single-instance lock owner migrates the pre-rename app data, so
    // two concurrent launches can never move the same directory. Runs before any
    // user-data read (loadUiConfig below).
    migrateAppData()

    loadUiConfig()

    app.whenReady().then(async () => {
        if (app.isPackaged) {
            electronApp.setAppUserModelId(APP_ID)
        } else if (currentPlatform() === 'win32') {
            // Windows toast notifications in dev require the running exe as AUMID.
            // https://www.electronjs.org/docs/latest/tutorial/notifications#windows
            app.setAppUserModelId(process.execPath)
        } else {
            electronApp.setAppUserModelId(APP_ID)
        }

        registerApplicationIconMenu()

        app.on('browser-window-created', (_, window) => {
            registerWindowShortcuts(window)
        })

        session.defaultSession.setPermissionRequestHandler((_webContents, permission, callback) => {
            callback(permission === 'media')
        })

        session.defaultSession.webRequest.onHeadersReceived((details, callback) => {
            const isHtml =
                details.responseHeaders?.['content-type']?.some(v => v.includes('text/html')) ||
                details.responseHeaders?.['Content-Type']?.some(v => v.includes('text/html'))
            if (!isHtml) {
                callback({})
                return
            }
            const csp = buildCspHeader()
            callback({
                responseHeaders: {
                    ...details.responseHeaders,
                    'Content-Security-Policy': [csp]
                }
            })
        })

        registerAllIpc()
        initializeUpdater()
        reportUpdateOutcome()
        // Before the broker starts, so no request arrives unhandled.
        initializeRemoteUpdates()

        // Bound startup on authoritative broker + proxy readiness before opening
        // the normal Overview. A failure queues Overview navigation to
        // Settings > Service, then rejects so startup can continue with retry
        // and log controls available instead of an indefinite loading screen.
        try {
            await initializeConnector()
        } catch (err) {
            log.error({ sublevel: 'lifecycle', message: `Connector failed: ${err}` })
        }
        // Initial readiness can time out without releasing the broker. Keep
        // trying confirmation while it can still become connected.
        void confirmUpdateWhenHealthy(async () => {
            if (getConnectorStatus() !== 'connected') return []
            const workers = await getModularSupervisor().readWorkersSnapshot()
            return getConnectorStatus() === 'connected' ? workers : []
        })

        // Make `nvpair` reachable from any terminal by generating a launcher for
        // the bundled terminal UI.
        ensureNvpairOnPath()

        createOverviewWindow()
        initTray()

        void runMacPrivilegedSetup()
    })

    // Keep app alive in tray -- don't quit when all windows are closed
    app.on('window-all-closed', () => {
        // no-op: tray keeps the process alive
    })

    const log = createStructuredLogger('app')

    // macOS only: register the SMAppService privileged helper that owns one-time
    // root setup (Application Firewall config) and keep it current across app
    // updates. The Electron app never runs as root — it only spawns the signed
    // nvpair-helper-ctl. The first run explains the macOS approval before it appears;
    // subsequent launches reconcile silently (version-aware reinstall).
    async function runMacPrivilegedSetup(): Promise<void> {
        await runMacHelperSetup({
            isSupported: () => macPrivilege.isSupported(),
            trust: () => macPrivilege.trust(),
            isSetupComplete: () => isMacHelperSetupComplete(),
            setSetupComplete: (value: boolean) => setMacHelperSetupComplete(value),
            ensureConfigured: (forceFirewall: boolean) =>
                macPrivilege.ensureConfigured(forceFirewall),
            explainFirstRun: async () => {
                await dialog.showMessageBox({
                    type: 'info',
                    buttons: ['Continue'],
                    defaultId: 0,
                    message: `${APP_DISPLAY_NAME} needs administrator permission to complete setup.`,
                    detail: 'macOS will ask you to approve a background helper that configures the firewall for local AI traffic. You only need to do this once.'
                })
            },
            explainApproval: async () => {
                await dialog.showMessageBox({
                    type: 'warning',
                    buttons: ['OK'],
                    message: `Approve the ${APP_DISPLAY_NAME} helper`,
                    detail: `Open System Settings > General > Login Items & Extensions, enable the ${APP_DISPLAY_NAME} background item, then relaunch the app to finish setup.`
                })
            }
        })
    }

    let isCleaningUp = false
    app.on('before-quit', event => {
        if (isAppDataWipeScheduled()) {
            return
        }
        if (isCleaningUp) {
            event.preventDefault()
            return
        }
        log.info({ sublevel: 'lifecycle', message: 'App quitting' })
        isCleaningUp = true
        event.preventDefault()
        destroyTray()
        // Cancel any pending demo submissions before we start tearing down.
        // Requests already in flight are reaped by destroyInferenceDemoSync on exit.
        stopInferenceDemo()
        stopRemoteUpdates()
        destroyConnector()
            .catch(() => {})
            .finally(() => {
                log.info({ sublevel: 'lifecycle', message: 'App shut down' })
                app.exit(0)
                process.exit(0)
            })
    })

    for (const signal of ['SIGINT', 'SIGTERM'] as const) {
        process.on(signal, () => {
            log.info({ sublevel: 'lifecycle', message: `Received ${signal}` })
            destroyTray()
            stopInferenceDemo()
            destroyConnector()
                .catch(() => {})
                .finally(() => {
                    log.info({ sublevel: 'lifecycle', message: 'App shut down' })
                    process.exit(0)
                })
        })
    }

    // Last-resort sync cleanup — fires even on force quit / crash.
    // Only synchronous code runs here; kill child processes immediately.
    process.on('exit', () => {
        destroyInferenceDemoSync()
        destroyConnectorSync()
    })
}
