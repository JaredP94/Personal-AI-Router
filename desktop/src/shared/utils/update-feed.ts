// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

/** Where releases are published. Each version has a `v<version>` folder below it. */
export const DEFAULT_UPDATE_BASE_URL =
    'https://github.com/JaredP94/Personal-AI-Router/releases/download'

export function isLoopbackHost(hostname: string): boolean {
    return hostname === 'localhost' || hostname === '[::1]' || /^127\.\d+\.\d+\.\d+$/.test(hostname)
}

/**
 * The feed to build into the app. An override is for tests only, so it must be
 * loopback: a release can never be built to update from another server.
 */
export function updateBaseUrl(override: string | undefined): string {
    if (override === undefined) return DEFAULT_UPDATE_BASE_URL
    const url = URL.canParse(override) ? new URL(override) : null
    if (
        !url ||
        (url.protocol !== 'http:' && url.protocol !== 'https:') ||
        !isLoopbackHost(url.hostname) ||
        url.username ||
        url.password ||
        /[?#]/.test(override)
    ) {
        throw new Error(
            'PAIR_UPDATE_BASE_URL must be a loopback http or https address without credentials, query or fragment'
        )
    }
    return url.href.replace(/\/+$/, '')
}
