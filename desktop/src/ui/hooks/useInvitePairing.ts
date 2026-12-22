// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { useCallback, useEffect, useRef, useState } from 'react'
import type { Invite } from '@/shared/types/cluster'
import { MODULAR_INVITE_STATUS_POLL_INTERVAL_MS } from '@/shared/constants/modular-runtime'
import getErrorString from '@/shared/utils/get-error-string'
import { formatClusterInviteError } from '@/ui/utils/cluster-invite-error'

interface InvitePairing {
    /** The outbound invite (carries the PIN to display) once started; null before. */
    invite: Invite | null
    /** True while the initial `cluster:invite-node` request is in flight. */
    submitting: boolean
    error: string | null
    /** Begin PIN pairing with a node, then poll its status until it resolves. */
    start: (ipAddress: string) => Promise<void>
    /**
     * Cancel a still-pending outbound invite: tell the backend to tear down the
     * pairing session (invalidating the PIN so a remote user can no longer
     * complete the join), dissolve any throwaway solo cluster, then clear local
     * state. Falls back to a local reset when there is no live invite.
     */
    cancel: () => Promise<void>
    /** Clear the invite and stop polling (local only; does not tell the backend). */
    reset: () => void
}

// Shared by every consumer: a newer exchange anywhere supersedes an older cancel cleanup.
let latestExchange = 0

/**
 * Drives an outbound PIN-pairing session: fires `cluster:invite-node`, surfaces
 * the returned PIN, and polls `cluster:invite-status` until the invite leaves the
 * `pending` state (paired / declined / expired / failed).
 */
export function useInvitePairing(): InvitePairing {
    const [invite, setInvite] = useState<Invite | null>(null)
    const [submitting, setSubmitting] = useState(false)
    const [error, setError] = useState<string | null>(null)
    const pollRef = useRef<ReturnType<typeof setInterval> | null>(null)
    const inviteIdRef = useRef<string | null>(null)
    const exchangeRef = useRef(0)
    const cancelRef = useRef<Promise<void> | null>(null)
    const generation = useRef(0)

    const stopPolling = useCallback(() => {
        if (pollRef.current) {
            clearInterval(pollRef.current)
            pollRef.current = null
        }
    }, [])

    const reset = useCallback(() => {
        generation.current += 1
        stopPolling()
        inviteIdRef.current = null
        setInvite(null)
        setSubmitting(false)
        setError(null)
    }, [stopPolling])

    useEffect(
        () => () => {
            generation.current += 1
            stopPolling()
        },
        [stopPolling]
    )

    const cancel = useCallback(() => {
        const id = inviteIdRef.current
        if (!id) {
            if (cancelRef.current) return cancelRef.current
            reset()
            return Promise.resolve()
        }
        const run = ++generation.current
        const exchange = exchangeRef.current
        inviteIdRef.current = null
        stopPolling()
        const settle = async () => {
            try {
                await window.pairApi.cluster.cancelInvite(id)
            } catch {
                // Best-effort: the service owns the session TTL if this fails
                // (e.g. the invitation already resolved).
            }
            // Drop a throwaway solo cluster if no peer joined. Reset and unmount
            // do not forfeit this; only a newer exchange does.
            if (latestExchange === exchange) void window.pairApi.cluster.abandonIfSolo()
            if (generation.current === run) reset()
        }
        cancelRef.current = settle()
        return cancelRef.current
    }, [reset, stopPolling])

    const start = useCallback(
        async (ipAddress: string) => {
            const run = ++generation.current
            exchangeRef.current = ++latestExchange
            cancelRef.current = null
            inviteIdRef.current = null
            setInvite(null)
            setSubmitting(true)
            setError(null)
            stopPolling()
            try {
                const result = await window.pairApi.cluster.inviteNode(ipAddress)
                if (generation.current !== run) return
                setInvite(result)
                if (result.state === 'pending' && result.inviteId) {
                    const id = result.inviteId
                    inviteIdRef.current = id
                    let reading = false
                    let current = result
                    pollRef.current = setInterval(async () => {
                        if (generation.current !== run || inviteIdRef.current !== id || reading)
                            return
                        reading = true
                        try {
                            const status = await window.pairApi.cluster.inviteStatus(id)
                            if (
                                generation.current !== run ||
                                inviteIdRef.current !== id ||
                                status.inviteId !== id
                            )
                                return
                            if (status.state === 'pending') {
                                const next = status.attemptsRemaining
                                if (
                                    next !== undefined &&
                                    (current.attemptsRemaining === undefined ||
                                        next < current.attemptsRemaining)
                                ) {
                                    current = { ...current, attemptsRemaining: next }
                                    setInvite(current)
                                }
                            } else {
                                inviteIdRef.current = null
                                stopPolling()
                                setInvite(status)
                                if (status.state !== 'paired')
                                    void window.pairApi.cluster.abandonIfSolo()
                            }
                        } catch {
                            // Transient read failure; wait for the next scheduled read.
                        } finally {
                            reading = false
                        }
                    }, MODULAR_INVITE_STATUS_POLL_INTERVAL_MS)
                } else if (result.state !== 'paired') {
                    // Any non-paired terminal initial result (failed / rejected /
                    // declined / expired). `rejected` (e.g. the target is already
                    // clustered, `reason: 'already-clustered'`) matched neither
                    // branch before, so its solo cluster was never dissolved. The
                    // panel renders the state/reason-specific copy; a bare `failed`
                    // also surfaces the generic error banner.
                    if (result.state === 'failed') setError(formatClusterInviteError(null))
                    void window.pairApi.cluster.abandonIfSolo()
                }
            } catch (err) {
                if (generation.current !== run) return
                setError(formatClusterInviteError(getErrorString(err)))
                void window.pairApi.cluster.abandonIfSolo()
            } finally {
                if (generation.current === run) setSubmitting(false)
            }
        },
        [stopPolling]
    )

    return { invite, submitting, error, start, cancel, reset }
}
