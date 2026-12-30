// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { useCallback, useEffect, useState } from 'react'
import { Flex, Stack, Switch, Text } from '@nvidia/foundations-react-core'
import { InlineErrorBanner } from '@/ui/components/InlineErrorBanner'

const TITLE = 'Allow paired nodes to update PAIR'
const SAVE_FAILED = "PAIR couldn't save this setting."
const UNREADABLE = "PAIR can't read this setting right now."
const READ_AGAIN_MS = 5_000

export default function RemoteUpdatesSetting() {
    // False where this computer can't take requests.
    const [offered, setOffered] = useState(false)
    // null while the saved value can't be read.
    const [saved, setSaved] = useState<boolean | null>(null)
    // The last known value, which the switch keeps showing while it can't be read.
    const [position, setPosition] = useState(false)
    // The value of a save that did not take.
    const [wanted, setWanted] = useState<boolean | null>(null)
    const [saving, setSaving] = useState(false)
    // True while the last read got no answer at all.
    const [unanswered, setUnanswered] = useState(false)

    const apply = useCallback((value: boolean | null) => {
        setSaved(value)
        if (value !== null) setPosition(value)
    }, [])

    const read = useCallback(async () => {
        try {
            const result = await window.windowApi.update.getRemoteAllowed()
            setUnanswered(false)
            if (!result) return
            setOffered(true)
            apply(result.allowed)
        } catch {
            setUnanswered(true)
        }
    }, [apply])

    useEffect(() => {
        void read()
    }, [read])

    const unreadable = offered && saved === null && !saving

    const readAgain = unreadable || (!offered && unanswered)

    useEffect(() => {
        if (!readAgain) return
        const timer = setInterval(() => void read(), READ_AGAIN_MS)
        return () => clearInterval(timer)
    }, [readAgain, read])

    const save = useCallback(
        async (next: boolean) => {
            const before = position
            setSaving(true)
            setWanted(null)
            setPosition(next)
            let result: boolean | null = null
            try {
                result = await window.windowApi.update.setRemoteAllowed(next)
            } catch {
                // Unsaved, below.
            }
            setSaved(result)
            setPosition(result ?? before)
            setWanted(result === next ? null : next)
            setSaving(false)
        },
        [position]
    )

    if (!offered) return null

    return (
        <Stack gap="3">
            {wanted !== null && saved !== wanted && (
                <InlineErrorBanner severity="error" message={SAVE_FAILED} />
            )}
            <Flex justify="between" align="center" gap="4">
                <Stack gap="1" className="flex-1">
                    <Text kind="body/semibold/sm">{TITLE}</Text>
                    <Text kind="body/regular/sm" className="text-subtle-color">
                        Any paired node can restart PAIR on this Mac into the latest published
                        release. Engines stop during the restart.
                    </Text>
                    {unreadable && <Text kind="body/regular/sm">{UNREADABLE}</Text>}
                </Stack>
                <Switch
                    size="small"
                    checked={position}
                    disabled={saving || saved === null}
                    onCheckedChange={next => void save(next)}
                    aria-label={TITLE}
                />
            </Flex>
        </Stack>
    )
}
