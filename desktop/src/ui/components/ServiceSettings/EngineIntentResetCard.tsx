// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { useEffect, useState } from 'react'
import { Button, Flex, Stack, Text } from '@nvidia/foundations-react-core'
import { ConfirmModal } from '@/ui/components/ConfirmModal'
import type { EngineIntentStatus } from '@/shared/types/engine-api'
import getErrorString from '@/shared/utils/get-error-string'
import { useErrorsStore } from '@/ui/stores/errors.store'

export default function EngineIntentResetCard() {
    const errors = useErrorsStore(state => state.errors)
    const [intentStatus, setIntentStatus] = useState<EngineIntentStatus>()
    const [refresh, setRefresh] = useState(0)
    const [confirmOpen, setConfirmOpen] = useState(false)
    const [resetting, setResetting] = useState(false)
    const [message, setMessage] = useState('')

    useEffect(() => {
        let active = true
        // Changes to the errors snapshot may signal newly damaged choices.
        void window.pairApi.engines.getIntentStatus().then(
            status => {
                if (active) setIntentStatus(status)
            },
            () => {
                if (active) setIntentStatus(undefined)
            }
        )
        return () => {
            active = false
        }
    }, [errors, refresh])

    const canReset = intentStatus?.state === 'damaged' && intentStatus.canReset
    useEffect(() => {
        if (!canReset) setConfirmOpen(false)
    }, [canReset])

    const handleReset = async () => {
        if (!canReset || resetting) return
        setResetting(true)
        setMessage('')
        try {
            const reply = await window.pairApi.engines.resetIntent()
            setMessage(reply.message)
        } catch (err) {
            setMessage(getErrorString(err))
        } finally {
            setIntentStatus(undefined)
            setRefresh(value => value + 1)
            setResetting(false)
        }
    }

    if ((!intentStatus || intentStatus.state === 'ok') && !message) return null

    return (
        <div className="pair-paper p-4">
            <Stack gap="2">
                <Flex align="center" justify="between" gap="4">
                    <Text kind="body/semibold/md">Engine startup choices</Text>
                    {canReset && (
                        <Button
                            kind="secondary"
                            size="small"
                            disabled={resetting}
                            onClick={() => setConfirmOpen(true)}
                        >
                            Reset on/off choices
                        </Button>
                    )}
                </Flex>
                {intentStatus?.state !== 'ok' && intentStatus?.message && (
                    <Text kind="body/regular/sm">{intentStatus.message}</Text>
                )}
                {message && (
                    <Text kind="body/regular/sm" role="status">
                        {message}
                    </Text>
                )}
            </Stack>
            <ConfirmModal
                open={confirmOpen && canReset}
                onOpenChange={setConfirmOpen}
                title="Reset engine on/off choices?"
                message="This forgets the saved on/off startup choices for all four engines. It starts or stops nothing, needs no computer restart, and does not delete models or settings."
                confirmLabel="Reset on/off choices"
                onConfirm={handleReset}
            />
        </div>
    )
}
