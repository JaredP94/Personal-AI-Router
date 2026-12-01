// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { execFileSync } from 'node:child_process'
import { chmodSync, existsSync, readdirSync } from 'node:fs'
import { join, resolve } from 'node:path'
import { signAsync, type SignOptions } from '@electron/osx-sign'
import type { AfterPackContext, BuildResult } from 'electron-builder'
// electron-builder loads this hook through jiti (via electron-builder.config.ts),
// and jiti does not resolve the `@/*` alias, so shared modules are imported by
// relative path here. See the same note at the top of electron-builder.config.ts.
import { INFERENCE_DISPATCHER_RESOURCE_DIR } from '../../../src/shared/constants/inference-dispatcher'

function findAppBundle(appOutDir: string): string {
    const entries = readdirSync(appOutDir, { withFileTypes: true })
    const app = entries.find(e => e.isDirectory() && e.name.endsWith('.app'))
    if (!app) {
        throw new Error(`No .app bundle found in ${appOutDir}`)
    }
    return join(appOutDir, app.name)
}

/**
 * extraResources directories holding loose Go binaries: the services workers in
 * `cli-bin` and the `inference-dispatcher` client in
 * INFERENCE_DISPATCHER_RESOURCE_DIR.
 */
const GO_BINARY_RESOURCE_DIRS = ['cli-bin', INFERENCE_DISPATCHER_RESOURCE_DIR]

/**
 * The `.dmg` has no installer step (unlike the old `.pkg` postinstall that ran
 * `chmod a+rx` as root), so the bundled Go subprocess binaries must carry exec
 * bits in the shipped bundle. The build scripts already chmod them, but we
 * re-assert it here so a copy that dropped the mode bit can never produce a
 * non-executable binary in a release.
 */
function ensureGoBinaryExecBits(appPath: string): void {
    for (const dirName of GO_BINARY_RESOURCE_DIRS) {
        const dir = join(appPath, 'Contents/Resources', dirName)
        if (!existsSync(dir)) continue
        for (const entry of readdirSync(dir, { withFileTypes: true })) {
            if (!entry.isFile() || entry.name.includes('.')) continue
            chmodSync(join(dir, entry.name), 0o755)
        }
    }
}

// Run before the outer bundle signature is applied; never repair a sealed app.
export async function macAfterPack(context: AfterPackContext): Promise<void> {
    if (context.electronPlatformName !== 'darwin') return
    const appPath = findAppBundle(context.appOutDir)
    ensureGoBinaryExecBits(appPath)
}

// 26.15.3 searches keychain names by substring (even for '-') before falling
// back to ad hoc. Never pass an unexpectedly matched identity to codesign.
export async function signPublicArm64(options: SignOptions): Promise<void> {
    if (options.identity !== '-' || options.keychain || options.provisioningProfile) {
        throw new Error('Public macOS arm64 signing requires ad hoc identity without credentials')
    }
    // osx-sign sorts by path depth. Signing Contents/MacOS/PAIR can seal the
    // bundle before its same-depth Swift helpers are reached. Sign the staged
    // universal files first; their x86_64 slices have no linker signature.
    const ignore = options.ignore
    if (typeof ignore !== 'function') throw new Error('Missing electron-builder signing filter')
    const helpers = ['com.nvidia.nvpair.helper', 'nvpair-helper-ctl'].map(name =>
        resolve(options.app, 'Contents/MacOS', name)
    )
    execFileSync('/usr/bin/codesign', ['--force', '--sign', '-', '--timestamp=none', ...helpers])
    execFileSync('/usr/bin/codesign', ['--verify', '--strict', '--all-architectures', ...helpers])
    await signAsync({
        ...options,
        // Do not re-sign these helpers with Electron's inherited entitlements.
        // Retain the builder filter (including the byte-preserving Go policy).
        ignore: file => helpers.includes(file) || ignore(file),
        preEmbedProvisioningProfile: false
    })
}

export async function macAfterAllArtifactBuild(buildResult: BuildResult): Promise<string[]> {
    function artifact(extension: string): string {
        const matches = buildResult.artifactPaths.filter(file => file.endsWith(extension))
        if (matches.length !== 1) throw new Error(`Expected one final ${extension} artifact`)
        return matches[0]
    }
    execFileSync(
        '/usr/bin/python3',
        [
            join(__dirname, 'verify-arm64.py'),
            join(buildResult.outDir, 'mac-arm64', 'PAIR.app'),
            artifact('.zip'),
            artifact('.dmg'),
            '--inputs',
            process.cwd()
        ],
        { stdio: 'inherit' }
    )
    return [] // Verification creates no artifacts to publish.
}
