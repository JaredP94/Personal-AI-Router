// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { readFileSync } from 'node:fs'
import path from 'node:path'
import { describe, expect, it } from 'vitest'

const services = path.join(process.cwd(), '..', 'services')
const script = readFileSync(path.join(services, 'installer/nvpair-setup.nsi'), 'utf8')

function listed(pattern: RegExp): string[] {
    return Array.from(script.matchAll(pattern), (match) => match[1]).sort()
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
        expect(listed(pattern)).toEqual(executables)
    })
})
