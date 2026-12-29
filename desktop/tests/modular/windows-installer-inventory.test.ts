// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { readFileSync } from 'node:fs'
import path from 'node:path'
import { describe, expect, it } from 'vitest'

const services = path.join(process.cwd(), '..', 'services')
// A commented-out instruction does nothing, so it must not count.
function active(file: string): string {
    return readFileSync(file, 'utf8')
        .split('\n')
        .filter(line => !/^\s*[;#]/.test(line))
        .join('\n')
}

const script = active(path.join(services, 'installer/nvpair-setup.nsi'))
const desktopScript = active(path.join(process.cwd(), 'scripts/build/installer.nsh'))

function listed(source: string, pattern: RegExp): string[] {
    return Array.from(source.matchAll(pattern), match => match[1]).sort()
}

const manifest: { components: Record<string, string> } = JSON.parse(
    readFileSync(path.join(services, 'versions.json'), 'utf8')
)
const executables = Object.keys(manifest.components).sort()

describe('the Windows service installer', () => {
    it.each([
        ['stops', /taskkill \/F \/IM "([a-z-]+)\.exe"/g],
        ['installs', /^ *File "\.\.\\build\\bin\\([a-z-]+)\.exe"/gm],
        ['removes', /^ *Delete "\$INSTDIR\\bin\\([a-z-]+)\.exe"/gm]
    ])('%s every executable in versions.json', (_action, pattern) => {
        expect(listed(script, pattern)).toEqual(executables)
    })
})

describe('the Windows desktop installer', () => {
    it('stops every executable in versions.json', () => {
        const macro = /!macro pairCloseRunningProcesses\b([\s\S]*?)!macroend/.exec(desktopScript)
        expect(listed(macro?.[1] ?? '', /taskkill \/F \/T \/IM "([a-z-]+)\.exe"/g)).toEqual(
            executables
        )
    })
})
