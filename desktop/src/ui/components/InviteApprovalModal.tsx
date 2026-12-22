// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { useEffect, useLayoutEffect, useRef, useState } from 'react'
import {
    Button,
    Flex,
    ModalContent,
    ModalDialog,
    ModalRoot,
    Stack,
    Text,
    TextInput
} from '@nvidia/foundations-react-core'
import { DialogHeader } from './DialogHeader'
import { InlineErrorBanner } from './InlineErrorBanner'
import { useBlurOnOpen } from '@/ui/hooks/useBlurOnOpen'
import { formatInboundInviteFailure } from '@/ui/utils/cluster-invite-error'
import type { Invite } from '@/shared/types/cluster'
import { useClusterInvitationsStore } from '@/ui/stores/cluster-invitations.store'

export function InviteApprovalModal() {
    const invite = useClusterInvitationsStore(
        state =>
            state.failedInvite ??
            state.pendingInvites.find(i => i.inviteId === state.activeInviteId)
    )
    // Only a selection change remounts the form; rebuilding a pending snapshot
    // must not reset digits entered for the same invite.
    return invite ? (
        <InviteApprovalForm key={`${invite.inviteId}:${invite.state}`} invite={invite} />
    ) : null
}

function InviteApprovalForm({ invite }: { invite: Invite }) {
    const inviteId = invite.inviteId
    const terminal = invite.state === 'failed'
    const processing = useClusterInvitationsStore(state => state.respondingInvites.has(inviteId))
    const [pin, setPin] = useState('')
    const [error, setError] = useState<string | null>(null)
    const inputRef = useRef<HTMLInputElement>(null)
    const mounted = useRef(false)
    const statusRead = useRef(false)
    useBlurOnOpen(true)

    useLayoutEffect(() => {
        mounted.current = true
        return () => {
            mounted.current = false
        }
    }, [])

    useEffect(() => {
        if (terminal || statusRead.current) return
        statusRead.current = true
        // Main reconciles only an existing inbound cache entry and pushes the
        // result. Do not reset local input or retry a submission from this read.
        void window.pairApi.cluster.inviteStatus(inviteId).catch(() => {})
    }, [inviteId, terminal])

    useEffect(() => {
        if (terminal || processing) return
        const id = requestAnimationFrame(() => inputRef.current?.focus())
        return () => cancelAnimationFrame(id)
    }, [terminal, processing])

    async function respond(accept: boolean) {
        const store = useClusterInvitationsStore.getState()
        if (terminal || store.activeInviteId !== inviteId || store.respondingInvites.has(inviteId))
            return
        if (accept && pin.length !== 6) return
        setError(null)
        try {
            const result = await store.respondToInvite(inviteId, accept, accept ? pin : undefined)
            if (
                !mounted.current ||
                useClusterInvitationsStore.getState().activeInviteId !== inviteId
            )
                return
            if (
                accept &&
                result?.inviteId === inviteId &&
                result.state === 'pending' &&
                result.attemptsRemaining !== undefined
            ) {
                setPin('')
            }
            // Main's snapshot and failure push own terminal outcomes and the
            // displayed count; a late result cannot overwrite either of them.
        } catch {
            if (
                mounted.current &&
                useClusterInvitationsStore.getState().activeInviteId === inviteId
            ) {
                if (accept) {
                    setError('Could not respond to the invitation.')
                } else {
                    // A worker outage must not block access to Settings. Only
                    // dismiss the form; the pending card belongs to main.
                    store.clearActiveInvite()
                }
            }
        }
    }

    function dismiss() {
        if (terminal) useClusterInvitationsStore.getState().clearActiveInvite()
        else void respond(false)
    }

    return (
        <ModalRoot open onOpenChange={next => !next && dismiss()} hideCloseButton>
            <ModalDialog
                closeOnClickOutside={false}
                onEscapeKeyDown={event => event.preventDefault()}
            >
                <ModalContent className="no-drag-elements max-content-modal">
                    <DialogHeader onClose={dismiss}>Cluster invitation</DialogHeader>
                    <Stack gap="4" className="pt-2">
                        {terminal ? (
                            <InlineErrorBanner
                                message={formatInboundInviteFailure(invite.reason)}
                            />
                        ) : (
                            error && (
                                <InlineErrorBanner message={error} onClose={() => setError(null)} />
                            )
                        )}
                        <Text kind="body/regular/sm">You have been invited to join a cluster:</Text>
                        <Flex align="center" gap="2">
                            <Text kind="body/semibold/sm" className="min-w-15">
                                From
                            </Text>
                            <Text kind="body/regular/sm">
                                {invite.fromNodeName || invite.fromNodeId}
                            </Text>
                        </Flex>
                        {!terminal && (
                            <Stack gap="1">
                                {invite.attemptsRemaining !== undefined && (
                                    <Text kind="body/regular/sm" role="status">
                                        Incorrect PIN. {invite.attemptsRemaining}{' '}
                                        {invite.attemptsRemaining === 1 ? 'attempt' : 'attempts'}{' '}
                                        remaining.
                                    </Text>
                                )}
                                <Text kind="body/regular/sm" className="text-subtle-color">
                                    Enter the 6-digit PIN shown on{' '}
                                    {invite.fromNodeName || 'the inviting node'}.
                                </Text>
                                <TextInput
                                    ref={inputRef}
                                    value={pin}
                                    onValueChange={value =>
                                        setPin(value.replace(/\D/g, '').slice(0, 6))
                                    }
                                    placeholder="000000"
                                    inputMode="numeric"
                                    maxLength={6}
                                    disabled={processing}
                                    onKeyDown={event => {
                                        if (event.key === 'Enter') void respond(true)
                                    }}
                                    style={{ fontFamily: 'monospace', letterSpacing: '0.3em' }}
                                />
                            </Stack>
                        )}
                        <Flex justify="end" gap="2">
                            {terminal ? (
                                <Button kind="primary" size="small" color="brand" onClick={dismiss}>
                                    Close
                                </Button>
                            ) : (
                                <>
                                    <Button
                                        kind="secondary"
                                        size="small"
                                        onClick={() => void respond(false)}
                                        disabled={processing}
                                    >
                                        Decline
                                    </Button>
                                    <Button
                                        kind="primary"
                                        size="small"
                                        color="brand"
                                        onClick={() => void respond(true)}
                                        disabled={processing || pin.length !== 6}
                                    >
                                        {processing ? (
                                            <span
                                                className="spinner-element"
                                                role="status"
                                                aria-label=""
                                            />
                                        ) : (
                                            'Join cluster'
                                        )}
                                    </Button>
                                </>
                            )}
                        </Flex>
                    </Stack>
                </ModalContent>
            </ModalDialog>
        </ModalRoot>
    )
}
