// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { Button, Stack, Text } from '@nvidia/foundations-react-core'
import { EngineDisplayNames } from '@/shared/constants/engines'
import type { EngineInspectionEntry } from '@/shared/types/engine-api'
import { useEngineInspection } from '@/ui/stores/engine-inspection.store'

const REASON_TEXT: Record<EngineInspectionEntry['reason'], string> = {
    unsupported: 'Not supported on this platform',
    'guidance-only': 'Inspection cannot compare LM Studio builds',
    'vendor-managed': 'Managed by the vendor',
    override: 'Custom configuration prevents comparison',
    busy: 'Engine operation in progress',
    unstable: 'Installation changed; refresh to check again',
    unreadable: 'Installation evidence could not be read',
    unsafe: 'Installation layout could not be verified',
    'recovery-pending': 'Installation recovery is required',
    'ownership-changed': 'Recorded installation no longer matches',
    withdrawn: 'Recorded artifact was withdrawn',
    'archive-verification-required': 'Archive verification is required before comparison',
    unreviewed: 'Bundle is not approved for comparison',
    repack: 'Build label matches but the artifacts differ',
    'not-owned': 'Installation is not managed by PAIR',
    absent: 'Not installed',
    'no-proof': 'Installed build unknown (no recorded artifact)',
    unmapped: 'Installed build unknown (no reviewed label)',
    'same-artifact': 'Recorded artifact matches this PAIR release',
    'no-downgrade': 'Recorded build is newer than this PAIR release',
    'reviewed-newer': 'Newer build available in this PAIR release (inspection only)'
}

function inspectionText({
    reason,
    state,
    installedVersion,
    bundleVersion
}: EngineInspectionEntry): string {
    if (state === 'available' && installedVersion && bundleVersion)
        return `${installedVersion} → ${bundleVersion} available in this PAIR release · inspection only`
    return [
        REASON_TEXT[reason],
        installedVersion && `Recorded build ${installedVersion}`,
        bundleVersion && `PAIR includes ${bundleVersion}`
    ]
        .filter(Boolean)
        .join(' · ')
}

export function EngineInspectionPanel() {
    const { view, refresh } = useEngineInspection()
    return (
        <section className="pair-paper p-4" aria-label="Bundled engine inspection">
            <Stack gap="2">
                <Text kind="body/regular/md">Bundled engine inspection</Text>
                <div aria-live="polite">
                    {view?.status === 'ready' ? (
                        <Stack gap="1">
                            <Text kind="body/regular/sm">Last checked · inspection only</Text>
                            {view.entries.map(entry => (
                                <Text key={entry.engine} kind="body/regular/sm">
                                    {entry.engine === 'lmstudio'
                                        ? EngineDisplayNames['lm-studio']
                                        : EngineDisplayNames[entry.engine]}
                                    {' · '}
                                    {inspectionText(entry)}
                                </Text>
                            ))}
                        </Stack>
                    ) : (
                        <Text kind="body/regular/sm">
                            {view?.status === 'checking'
                                ? 'Checking bundled engines…'
                                : 'Engine inspection unavailable'}
                        </Text>
                    )}
                </div>
                <div>
                    <Button onClick={refresh} disabled={view?.status === 'checking'}>
                        Refresh
                    </Button>
                </div>
            </Stack>
        </section>
    )
}
