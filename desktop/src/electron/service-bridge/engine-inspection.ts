// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import type {
    EngineInspectionEntry,
    EngineInspectionView,
    EngineInspectionViewAction
} from '@/shared/types/engine-api'
import type { JsonObject, JsonValue } from './json-rpc-subprocess'

const INSPECTION_TIMEOUT_MS = 7_000 // Worker sample budget plus IPC headroom.
const ENGINES: readonly EngineInspectionEntry['engine'][] = [
    'ollama',
    'llamacpp',
    'lmstudio',
    'omlx'
]
const ENTRY_KEYS = new Set(['engine', 'state', 'reason', 'installedVersion', 'bundleVersion'])
const REASONS = new Map<string, readonly EngineInspectionEntry['reason'][]>([
    [
        'blocked',
        [
            'unsupported',
            'guidance-only',
            'vendor-managed',
            'override',
            'busy',
            'unstable',
            'unreadable',
            'unsafe',
            'recovery-pending',
            'ownership-changed',
            'withdrawn',
            'archive-verification-required',
            'unreviewed',
            'repack'
        ]
    ],
    ['external', ['not-owned']],
    ['not-installed', ['absent']],
    ['unknown', ['no-proof', 'unmapped']],
    ['current', ['same-artifact']],
    ['newer-than-bundle', ['no-downgrade']],
    ['available', ['reviewed-newer']]
])

interface Snapshot {
    generation: number
    instanceId: string
    revision: number
    entries: EngineInspectionEntry[]
}

function objectValue(value: JsonValue | undefined): JsonObject | null {
    return value && typeof value === 'object' && !Array.isArray(value) ? value : null
}

function counter(value: JsonValue | undefined): value is number {
    return typeof value === 'number' && Number.isSafeInteger(value) && value > 0
}

function validVersion(
    engine: EngineInspectionEntry['engine'],
    label: JsonValue | undefined
): label is string | undefined {
    if (label === undefined) return true
    if (typeof label !== 'string' || label.length > 63) return false
    const parts = label.slice(1).split('.')
    if (engine === 'llamacpp') {
        if (label[0] !== 'b' || parts.length !== 1 || parts[0] === '0') return false
    } else if (engine === 'ollama' || engine === 'omlx') {
        if (label[0] !== 'v' || parts.length !== 3) return false
    } else return false
    return parts.every(
        part =>
            /^(?:0|[1-9][0-9]{0,19})(?![\s\S])/.test(part) && BigInt(part) <= 18446744073709551615n
    )
}

function decodeEntry(
    value: JsonValue,
    engine: EngineInspectionEntry['engine']
): EngineInspectionEntry | null {
    const row = objectValue(value)
    if (!row || Object.keys(row).some(key => !ENTRY_KEYS.has(key)) || row.engine !== engine)
        return null
    const { installedVersion, bundleVersion } = row
    // Only the allowlisted decision pairs and canonical labels cross into the UI.
    if (
        !isDecision(row) ||
        !validVersion(engine, installedVersion) ||
        !validVersion(engine, bundleVersion)
    )
        return null
    return { engine, state: row.state, reason: row.reason, installedVersion, bundleVersion }
}

function isDecision(
    row: JsonObject
): row is JsonObject & Pick<EngineInspectionEntry, 'state' | 'reason'> {
    return (
        typeof row.state === 'string' &&
        REASONS.get(row.state)?.some(reason => reason === row.reason) === true
    )
}

function isCanonicalUuidV4(value: JsonValue | undefined): value is string {
    return (
        typeof value === 'string' &&
        value.length === 36 &&
        /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/.test(value)
    )
}

function decodeSnapshot(value: JsonValue | undefined): Snapshot | null {
    const object = objectValue(value)
    if (!object || Object.keys(object).length !== 4) return null
    const { generation, instanceId, revision, entries } = object
    if (
        !counter(generation) ||
        !counter(revision) ||
        !isCanonicalUuidV4(instanceId) ||
        !Array.isArray(entries) ||
        entries.length !== ENGINES.length
    )
        return null
    const decoded: EngineInspectionEntry[] = []
    for (const [index, engine] of ENGINES.entries()) {
        const row = decodeEntry(entries[index], engine)
        if (!row) return null
        decoded.push(row)
    }
    return { generation, instanceId, revision, entries: decoded }
}

interface Mount {
    viewId: string
    subscribing: boolean
    subscribed: boolean
    baseline: Snapshot | null
    readable: boolean
    read: Read | null
}

interface Read {
    generation: number
    followup: boolean
    buffered: Snapshot | null
    ambiguous: boolean
}

type InspectCall = (
    method: 'engine:subscribe' | 'broker:inspect-engine-updates',
    params: Record<string, never>,
    timeout: number
) => Promise<JsonValue | undefined>

/** One local view. The broker connection/epoch and view lifetime fence every async read. */
export class EngineInspection {
    private viewId: string | null = null
    private mount: Mount | null = null
    private generation = 0
    private ready = false

    constructor(
        private call: InspectCall,
        private publish: (view: EngineInspectionView) => void,
        private connected: () => boolean
    ) {}

    view({ action, viewId }: EngineInspectionViewAction): void {
        // Only canonical correlation IDs may enter the broadcast projection.
        if (!isCanonicalUuidV4(viewId)) return
        switch (action) {
            case 'open':
                if (this.viewId === viewId) return
                this.viewId = viewId
                this.remount(this.connected())
                break
            case 'close':
                if (this.viewId !== viewId) return
                this.closeView()
                break
            case 'refresh':
                if (this.viewId !== viewId) return
                if (!this.mount?.subscribed) {
                    if (!this.mount?.subscribing) this.remount(this.connected(), true)
                } else this.inspect(this.mount, { explicit: true })
                break
        }
    }

    closeView(): void {
        this.viewId = null
        this.mount = null
    }

    reset(connected: boolean): void {
        this.generation = 0
        this.ready = false
        this.remount(connected)
    }

    onSource(value: JsonValue | undefined): void {
        const source = objectValue(value)
        if (
            !source ||
            Object.keys(source).length !== 2 ||
            !counter(source.generation) ||
            typeof source.ready !== 'boolean'
        ) {
            if (this.mount) {
                this.mount.subscribing = false
                this.invalidate(this.mount)
            }
            return
        }
        if (source.generation <= this.generation) return
        this.generation = source.generation
        this.ready = source.ready
        const mount = this.mount
        if (!mount) return
        mount.baseline = null
        if (!this.ready) {
            // A source fence retires reads, not an in-flight broker subscription.
            this.invalidate(mount)
        } else if (mount.read) {
            // Do not accept even a reply stamped with this generation for the
            // fenced request. On completion, hydrate the newest ready source once.
            if (mount.read.buffered?.generation !== this.generation) {
                mount.read.buffered = null
                mount.read.ambiguous = false
            }
            this.show(mount, 'checking')
        } else {
            this.inspect(mount)
        }
    }

    onChanged(value: JsonValue | undefined): void {
        const mount = this.mount
        if (!mount?.subscribed) return
        const snapshot = decodeSnapshot(value)
        if (!snapshot) {
            this.invalidate(mount)
            return
        }
        if (
            snapshot.generation < this.generation ||
            (snapshot.generation === this.generation && !this.ready)
        )
            return
        const { read, baseline } = mount
        if (
            baseline?.generation === snapshot.generation &&
            baseline.instanceId !== snapshot.instanceId
        )
            return
        if (read) {
            if (read.generation !== this.generation && snapshot.generation !== this.generation)
                return
            const previous = read.buffered
            if (!previous || snapshot.generation > previous.generation) {
                read.buffered = snapshot
                read.ambiguous = false
            } else if (snapshot.generation === previous.generation) {
                if (snapshot.instanceId !== previous.instanceId) read.ambiguous = true
                else if (snapshot.revision > previous.revision) read.buffered = snapshot
            }
        } else if (
            mount.readable &&
            baseline?.generation === snapshot.generation &&
            baseline.revision < snapshot.revision
        ) {
            this.accept(mount, snapshot)
        }
    }

    private remount(connected: boolean, explicit = false): void {
        this.mount = null
        if (!this.viewId) return
        const mount: Mount = {
            viewId: this.viewId,
            subscribing: connected,
            subscribed: false,
            baseline: null,
            readable: false,
            read: null
        }
        this.mount = mount
        this.show(mount, connected ? 'checking' : 'unavailable')
        if (!connected) return
        void this.subscribe(mount, explicit)
    }

    private async subscribe(mount: Mount, explicit: boolean): Promise<void> {
        const result = await this.call('engine:subscribe', {}, INSPECTION_TIMEOUT_MS).catch(
            () => undefined
        )
        if (this.mount !== mount || !mount.subscribing) return
        mount.subscribing = false
        if (objectValue(result)?.subscribed !== true) {
            this.invalidate(mount)
            return
        }
        mount.subscribed = true
        if (!this.inspect(mount, { explicit })) this.show(mount, 'unavailable')
    }

    private inspect(
        mount: Mount,
        options: {
            explicit?: boolean
            followup?: boolean
            buffered?: Snapshot | null
            ambiguous?: boolean
        } = {}
    ): boolean {
        if (
            !mount.subscribed ||
            mount.read ||
            (!options.explicit && this.generation > 0 && !this.ready)
        )
            return false
        const read: Read = {
            generation: this.generation,
            buffered: options.buffered ?? null,
            followup: options.followup ?? false,
            ambiguous: options.ambiguous ?? false
        }
        mount.read = read
        this.show(mount, 'checking')
        void this.fetch(mount, read)
        return true
    }

    private async fetch(mount: Mount, read: Read): Promise<void> {
        const result = await this.call(
            'broker:inspect-engine-updates',
            {},
            INSPECTION_TIMEOUT_MS
        ).catch(() => undefined)
        if (this.mount !== mount || mount.read !== read) return
        mount.read = null
        if (read.generation !== this.generation) {
            if (!this.inspect(mount, { buffered: read.buffered, ambiguous: read.ambiguous }))
                this.invalidate(mount)
            return
        }
        let snapshot = decodeSnapshot(result)
        if (
            !snapshot ||
            read.ambiguous ||
            snapshot.generation < this.generation ||
            (snapshot.generation === this.generation && !this.ready)
        ) {
            this.invalidate(mount)
            return
        }
        const next = read.buffered
        if (next && next.generation > snapshot.generation) {
            if (!read.followup && this.inspect(mount, { followup: true, buffered: next })) return
            this.invalidate(mount)
            return
        }
        if (
            next?.generation === snapshot.generation &&
            next.instanceId === snapshot.instanceId &&
            next.revision > snapshot.revision
        )
            snapshot = next
        const baseline = mount.baseline
        if (baseline?.generation === snapshot.generation) {
            if (baseline.instanceId !== snapshot.instanceId) {
                this.invalidate(mount)
                return
            }
            if (snapshot.revision <= baseline.revision && mount.readable) snapshot = baseline
            else if (snapshot.revision < baseline.revision) {
                this.invalidate(mount)
                return
            }
        }
        this.generation = snapshot.generation
        this.ready = true
        this.accept(mount, snapshot)
    }

    private accept(mount: Mount, snapshot: Snapshot): void {
        mount.baseline = snapshot
        mount.readable = true
        this.publish({ viewId: mount.viewId, status: 'ready', entries: snapshot.entries })
    }

    private invalidate(mount: Mount): void {
        mount.read = null
        mount.readable = false
        this.show(mount, 'unavailable')
    }

    private show(mount: Mount, status: 'checking' | 'unavailable'): void {
        this.publish({ viewId: mount.viewId, status })
    }
}
