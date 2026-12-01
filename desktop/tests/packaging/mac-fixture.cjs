// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Drive the public config against ONLY the synthetic app and build inputs in cwd.
const assert = require('node:assert/strict')
const path = require('node:path')
const { createJiti } = require('jiti')
const { MacTargetHelper } = require('app-builder-lib/out/mac/MacTargetHelper')

async function main() {
    const [mode, app, ...artifacts] = process.argv.slice(2)
    process.argv.push('--mac', '--arm64')
    const config = createJiti(__filename, { fsCache: false })(
        path.resolve(__dirname, '../../electron-builder.config.ts')
    ).default
    if (mode === 'verify') {
        await config.afterAllArtifactBuild({
            outDir: path.dirname(path.dirname(app)),
            artifactPaths: artifacts
        })
        return
    }
    // Never request a keychain identity, even if the config regresses.
    assert.equal(config.mac.identity, '-')
    assert.equal(config.mac.notarize, false)
    if (mode === 'unexpected-identity') {
        // No certificate or keychain operation should even be attempted.
        await assert.rejects(() => config.mac.sign({ app, identity: 'fixture-only' }), /ad hoc/)
        return
    }
    const helper = new MacTargetHelper({
        config,
        resourceList: [],
        platformSpecificBuildOptions: config.mac
    })
    const opts = await helper.buildSignOptions(
        app,
        { name: '-' },
        'distribution',
        false,
        config.mac
    )
    await config.mac.sign(opts)
}
main().catch(error => {
    console.error(error)
    process.exitCode = 1
})
