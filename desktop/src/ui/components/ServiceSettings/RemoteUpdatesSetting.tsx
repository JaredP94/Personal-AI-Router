// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { useCallback, useEffect, useState } from 'react'
import { Flex, Stack, Switch, Text } from '@nvidia/foundations-react-core'
import { InlineErrorBanner } from '@/ui/components/InlineErrorBanner'

const TITLE = 'Allow paired nodes to update PAIR'
const SAVE_FAILED = "PAIR couldn't save this setting."

export default function RemoteUpdatesSetting() {
    // null: not offered on this computer. allowed is null while the saved value is unread.
    const [setting, setSetting] = useState<{ allowed: boolean | null } | null>(null)
    const [saving, setSaving] = useState(false)
    const [failed, setFailed] = useState(false)

    useEffect(() => {
        window.windowApi.update
            .getRemoteAllowed()
            .then(setSetting)
            .catch(() => {})
    }, [])

    const save = useCallback(async (next: boolean) => {
        setSaving(true)
        setFailed(false)
        setSetting({ allowed: next })
        let saved: boolean | null = null
        try {
            saved = await window.windowApi.update.setRemoteAllowed(next)
        } catch {
            // Unsaved, below.
        }
        setSetting({ allowed: saved })
        setFailed(saved !== next)
        setSaving(false)
    }, [])

    if (setting === null) return null

    return (
        <Stack gap="3">
            {failed && <InlineErrorBanner severity="error" message={SAVE_FAILED} />}
            <Flex justify="between" align="center" gap="4">
                <Stack gap="1" className="flex-1">
                    <Text kind="body/semibold/sm">{TITLE}</Text>
                    <Text kind="body/regular/sm" className="text-subtle-color">
                        Any paired node can restart PAIR on this Mac into the latest published
                        release. Engines stop during the restart.
                    </Text>
                </Stack>
                <Switch
                    size="small"
                    checked={setting.allowed === true}
                    disabled={saving || setting.allowed === null}
                    onCheckedChange={next => void save(next)}
                    aria-label={TITLE}
                />
            </Flex>
        </Stack>
    )
}
