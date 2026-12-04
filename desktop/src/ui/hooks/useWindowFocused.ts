// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { useSyncExternalStore } from 'react'

function subscribe(onChange: () => void): () => void {
    window.addEventListener('focus', onChange)
    window.addEventListener('blur', onChange)
    return () => {
        window.removeEventListener('focus', onChange)
        window.removeEventListener('blur', onChange)
    }
}

function hasFocus(): boolean {
    return document.hasFocus()
}

/**
 * Whether this window has OS focus.
 *
 * Chromium only stops rendering a window that is hidden or fully covered. A
 * window that is merely in the background (beside another app, or in the Stage
 * Manager strip on macOS) keeps drawing every frame, so decorative animations
 * that loop forever use this to pause while nobody is working in the window.
 */
export function useWindowFocused(): boolean {
    return useSyncExternalStore(subscribe, hasFocus)
}
