// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
/* VM-only companion to test-app-update-mac.sh. No npm dependencies. */
'use strict'
const fs = require('node:fs')
const path = require('node:path')
const os = require('node:os')
const http = require('node:http')
const { createHash } = require('node:crypto')
const { execFileSync, spawn } = require('node:child_process')
const { createInterface } = require('node:readline/promises')
const { setImmediate: yieldLoop, setTimeout: sleep } = require('node:timers/promises')
process.noAsar = true
// No child, including LaunchServices, should inherit the driver's Node mode.
delete process.env.ELECTRON_RUN_AS_NODE
process.umask(0o077)
const [builds, scratch, root, reuse, ...args] = process.argv.slice(2)
const app = '/Applications/PAIR.app'
const data = path.join(os.homedir(), 'Library/Application Support/Nvidia Corporation/Personal AI Router')
const journal = path.join(data, 'app-update')
const helper = path.join(journal, 'helper')
const scan = path.join(scratch, 'Driver.app/Contents/Resources/cli-bin/nvpair-app-updater')
const active = path.join(root, 'active.json')
const settings = path.join(data, 'settings.json')
const uid = process.getuid()
const debugPort = 18081
const endings = {
    prepared: ['refused', '1.4.0'],
    'waiting-for-exit': ['aborted', '1.4.0', 'interrupted'],
    'backing-up': ['aborted', '1.4.0', 'interrupted'],
    swapping: ['confirmed', '1.4.1', ''],
    opening: ['confirmed', '1.4.1', ''],
    confirming: ['confirmed', '1.4.1', ''],
    confirmed: ['confirmed', '1.4.1', ''],
    'undo-stopping': ['undone', '1.4.0', 'not-confirmed'],
    'undo-swapping': ['undone', '1.4.0', 'not-confirmed'],
    'undo-restoring': ['undone', '1.4.0', 'not-confirmed'],
    undone: ['undone', '1.4.0', 'not-confirmed'],
    aborted: ['aborted', '1.4.0', 'did-not-quit'],
    'needs-attention': ['needs-attention', '1.4.1', 'unexpected-app']
}
const simple = ['normal', 'changed-byte', 'wrong-id', 'wrong-version', 'disk-space', 'location', 'terminal-open',
    'old-resumed', 'old-force-quit', 'broker-exit', 'hung-new-app', 'second-update', 'quarantine']
const ordinary = [...simple, ...Object.keys(endings).map(s => `kill-${s}`)]
const split = ['power-swapping', 'power-confirming', 'reboot']
const appBin = `${app}/Contents/MacOS/PAIR`
const cli = `${app}/Contents/Resources/cli-bin/`
const safeStage = /^\.PAIR-update-[a-f0-9]{16}\.app$/
const boot = () => command('/usr/sbin/sysctl', '-n', 'kern.boottime')
let caseName, step, stopBatch = false, owned = false, keep = false, originalBundle, reservation
let feed, tui, quarantineApproved = false
const stopped = new Map()
class NotRun extends Error {}

function command(exe, ...argv) {
    try {
        return execFileSync(exe, argv, { encoding: 'utf8', timeout: 300000, stdio: ['ignore', 'pipe', 'pipe'] }).trim()
    } catch (err) {
        const code = err.status ?? err.code ?? err.signal
        // Do not echo arbitrary subprocess output or arguments.
        throw new Error(`expected ${path.basename(exe)} exit 0; actual ${code}`)
    }
}
function stat(file) { return fs.lstatSync(file, { throwIfNoEntry: false }) }
function json(file) { return stat(file) ? JSON.parse(fs.readFileSync(file, 'utf8')) : null }
function record() {
    // The helper replaces this file atomically; avoid a separate stat in capture().
    try { return JSON.parse(fs.readFileSync(path.join(journal, 'record.json'), 'utf8')) }
    catch (err) { if (err.code === 'ENOENT') return null; throw err }
}
function checkStage(bundle) {
    equal(path.dirname(bundle) === '/Applications' && safeStage.test(path.basename(bundle)), true, 'canonical staged path')
    equal(stat(bundle)?.isDirectory(), true, 'staged bundle is a real directory')
    return bundle
}
const version = (bundle = app) => stat(bundle)
    ? command('/usr/bin/plutil', '-extract', 'CFBundleShortVersionString', 'raw', `${bundle}/Contents/Info.plist`) : 'absent'
const stages = () => fs.readdirSync('/Applications').filter(n => safeStage.test(n)).map(n => `/Applications/${n}`)
const seal = bundle => command('/usr/bin/codesign', '--verify', '--deep', '--strict', bundle)
const hash = file => createHash('sha512').update(fs.readFileSync(file)).digest('hex')
const dmg = v => path.join(builds, `NVPAIR-Setup-${v}-arm64.dmg`)
const equal = (actual, expected, label) => {
    if (actual !== expected) throw new Error(`${label}: expected ${expected}; actual ${actual}`)
}
async function until(label, get, test, seconds, interval = 100) {
    const deadline = performance.now() + seconds * 1000
    let value
    do {
        value = await get()
        if (test(value)) return value
        await sleep(interval)
    } while (performance.now() < deadline)
    throw new Error(`${label}: expected condition within ${seconds}s; actual ${JSON.stringify(value)}`)
}
function persist(state) {
    const fd = fs.openSync(`${active}.new`, 'wx', 0o600)
    try { fs.writeFileSync(fd, JSON.stringify(state)); fs.fsyncSync(fd) } finally { fs.closeSync(fd) }
    fs.renameSync(`${active}.new`, active)
    const dir = fs.openSync(root, 'r')
    try { fs.fsyncSync(dir) } finally { fs.closeSync(dir) }
}
function processes(bundle = app) {
    return command(scan, 'processes', '--app', bundle).split('\n').filter(Boolean).map(l => JSON.parse(l))
}
function ps() {
    return command('/bin/ps', '-axww', '-o', 'pid=,uid=,stat=,command=').split('\n').flatMap(line => {
        const m = /^\s*(\d+)\s+(\d+)\s+(\S+)\s+(.+)$/.exec(line)
        return m && Number(m[2]) === uid ? [{ pid: Number(m[1]), status: m[3], cmd: m[4] }] : []
    })
}
const isMain = p => p.cmd === appBin || p.cmd.startsWith(`${appBin} `)
const isHelper = p => ['run', 'resume'].some(c => p.cmd === `${helper} ${c} --data-dir ${data}`)
const mains = () => ps().filter(isMain)
const helpers = () => ps().filter(isHelper)
function send(p, signal) {
    if (!ps().some(x => x.pid === p.pid && x.cmd === p.cmd)) return false
    try { process.kill(p.pid, signal); return true } catch (e) { if (e.code === 'ESRCH') return false; throw e }
}
const releaseStop = p => { send(p, 'SIGCONT'); stopped.delete(p.pid) }
const killStopped = p => { equal(send(p, 'SIGKILL'), true, 'signal to observed process'); stopped.delete(p.pid) }
const openApp = debug => command('/usr/bin/open', app, ...(debug ? ['--args', `--remote-debugging-port=${debugPort}`, '--remote-debugging-address=127.0.0.1'] : []))
const requestQuit = () => command('/usr/bin/open', '-n', '-g', app, '--args', '--exit-application')
const mainLog = path.join(os.homedir(), 'Library/Logs/Personal AI Router/main.log')
const lifecycleLog = path.join(data, 'logs/nvpair.jsonl')
const lifecycleEvents = new Set(['App quitting', 'App shut down', 'Received SIGTERM'])
let mainLogStart
function readLog(file, start, tail = false) {
    let fd
    try { fd = fs.openSync(file, fs.constants.O_RDONLY | fs.constants.O_NOFOLLOW) }
    catch (err) { if (err.code === 'ENOENT') return ''; throw err }
    try {
        const s = fs.fstatSync(fd)
        if (!s.isFile()) return ''
        const from = tail ? Math.max(0, s.size - 65536) :
            start?.dev === s.dev && start.ino === s.ino && start.size <= s.size ? start.size : 0
        const b = Buffer.alloc(s.size - from)
        const read = fs.readSync(fd, b, 0, b.length, from)
        return b.toString('utf8', 0, read)
    } finally { fs.closeSync(fd) }
}
const updaterEvent = line => line.match(/\[updater\].{0,200}\b(checksum|bad-app|disk-space|location|terminal-open|helper-failed):/)?.[1]
function lifecycleEvent(line) {
    try {
        const entry = JSON.parse(line)
        if (entry.source === 'app' && entry.sublevel === 'lifecycle' && lifecycleEvents.has(entry.message)) return entry.message
    } catch { /* Concurrent or truncated log line. */ }
}
function logCount(event) {
    if (lifecycleEvents.has(event)) {
        return [lifecycleLog, path.join(path.dirname(lifecycleLog), 'nvpair.1.jsonl')]
            .flatMap(file => readLog(file).split('\n')).filter(line => lifecycleEvent(line) === event).length
    }
    return readLog(mainLog, mainLogStart).split('\n').filter(line => updaterEvent(line) === event).length
}
function diagnostics(error) {
    console.error(`DIAGNOSTIC ${caseName} step=${step}: ${error.message}`)
    try {
        const r = record()
        console.error('record.json:', r ? JSON.stringify(Object.fromEntries(
            ['schema', 'id', 'step', 'reason', 'fromVersion', 'toVersion', 'installedApp', 'stagedApp', 'requiredWorkers'].map(k => [k, r[k]])
        )) : 'absent')
    } catch { console.error('record.json: unreadable') }
    try {
        console.error('bundle processes:', JSON.stringify([app, ...stages()].flatMap(processes)))
        console.error('detached helpers:', JSON.stringify(helpers().map(p => ({ pid: p.pid, status: p.status }))))
    } catch (err) { console.error(`could not inventory processes: ${err.message}`) }
    for (const [file, event] of [[mainLog, updaterEvent], [lifecycleLog, lifecycleEvent]]) {
        try {
            const tail = readLog(file, undefined, true).split('\n').slice(-40).map(event).filter(Boolean)
            console.error(`PAIR ${path.basename(file)} tail (safe events):\n${tail.join('\n') || '(no safe events)'}`)
        } catch { console.error(`PAIR ${path.basename(file)}: unreadable`) }
    }
}

async function digest(file) {
    const digest = createHash('sha512')
    for await (const chunk of fs.createReadStream(file)) digest.update(chunk)
    return digest.digest('base64')
}
async function offer(v = '1.4.1', variant = '') {
    const file = dmg(v + (variant ? `-${variant}` : ''))
    const size = fs.statSync(file).size
    let sum = await digest(file)
    if (variant === 'corrupt') {
        equal(size, fs.statSync(dmg(v)).size, 'same-size corrupt fixture')
        const good = await digest(dmg(v))
        equal(sum === good, false, 'changed image digest')
        sum = good // Publish the good digest and serve the actual changed bytes.
    }
    const name = path.basename(dmg(v))
    feed = { file, size, version: v, route: `/v${v}/${name}`, yml: `version: ${v}\nfiles:\n  - url: ${name}\n    sha512: ${sum}\n    size: ${size}\npath: ${name}\nsha512: ${sum}\n` }
    console.log(`FEED ${caseName} ${name} <- ${path.basename(file)} (${size} bytes)`)
}
const server = http.createServer((req, res) => {
    const pathname = req.url?.split('?')[0]
    if (!feed || !['GET', 'HEAD'].includes(req.method)) { res.writeHead(404).end(); return }
    if (pathname === '/latest-mac.yml') {
        res.writeHead(200, { 'Content-Type': 'text/yaml', 'Cache-Control': 'no-store' }).end(req.method === 'HEAD' ? undefined : feed.yml)
    } else if (pathname === feed.route) {
        res.writeHead(200, { 'Content-Length': feed.size, 'Content-Type': 'application/octet-stream' })
        if (req.method === 'HEAD') res.end()
        else fs.createReadStream(feed.file).on('error', () => res.destroy()).pipe(res)
    } else res.writeHead(404).end()
})
async function targets() {
    try {
        const res = await fetch(`http://127.0.0.1:${debugPort}/json/list`, { signal: AbortSignal.timeout(1000) })
        return (await res.json()).filter(t => t.type === 'page' && t.url.startsWith('file:') &&
            t.webSocketDebuggerUrl?.startsWith(`ws://127.0.0.1:${debugPort}/`))
    } catch { return [] }
}
async function evalIn(url, expression, timeout = 5000) {
    const ws = new WebSocket(url)
    try {
        return await new Promise((resolve, reject) => {
            const timer = setTimeout(() => reject(new Error('CDP evaluation timed out')), timeout)
            const finish = (cb, val) => { clearTimeout(timer); cb(val) }
            ws.addEventListener('open', () => ws.send(JSON.stringify({ id: 1, method: 'Runtime.evaluate',
                params: { expression, awaitPromise: true, returnByValue: true } })), { once: true })
            ws.addEventListener('message', e => {
                const reply = JSON.parse(e.data)
                if (reply.id !== 1) return
                if (reply.error || reply.result?.exceptionDetails) finish(reject, new Error('CDP evaluation rejected'))
                else finish(resolve, reply.result?.result?.value)
            })
            for (const event of ['close', 'error']) ws.addEventListener(event, () => finish(reject, new Error('CDP disconnected')), { once: true })
        })
    } finally { ws.close() }
}
async function renderer(seconds = 90) {
    return until('PAIR packaged renderer with real update preload', async () => {
        for (const t of await targets()) {
            if (await evalIn(t.webSocketDebuggerUrl, 'typeof window.windowApi?.update?.install === "function"').catch(() => false)) return t.webSocketDebuggerUrl
        }
        return ''
    }, Boolean, seconds, 250)
}
const update = (url, method, timeout) => evalIn(url, `window.windowApi.update.${method}()`, timeout)
const kickInstall = url => evalIn(url, 'void window.windowApi.update.install().catch(() => {}); true')
async function download(url, expected = 'downloaded') {
    step = 'check update'
    await update(url, 'check', 30000)
    await until('available feed version', () => update(url, 'getStatus'),
        s => s.latestVersion === feed.version && ['available', 'downloaded'].includes(s.phase), 30)
    step = 'download through preload'
    await update(url, 'download', 180000)
    await until(`updater phase ${expected}`, () => update(url, 'getStatus'), s => s.phase === expected, 10)
}
const variantFor = n => ({ 'changed-byte': 'corrupt', 'wrong-id': 'other-id', 'wrong-version': 'wrong-version',
    'broker-exit': 'exit' }[n] ?? (/^kill-undo/.test(n) ? 'exit' : ''))

function installBaseline(quarantine) {
    step = 'fresh 1.4.0 and seeded settings'
    const image = path.join(scratch, 'baseline.dmg'), mount = path.join(scratch, 'mount')
    const flag = `0081;${Math.floor(Date.now() / 1000).toString(16)};Safari;${require('node:crypto').randomUUID()}`
    if (quarantine) {
        fs.copyFileSync(dmg('1.4.0'), image)
        command('/usr/bin/xattr', '-w', 'com.apple.quarantine', flag, image)
        equal(command('/usr/bin/xattr', '-p', 'com.apple.quarantine', image), flag, 'DMG quarantine')
    }
    command('/usr/bin/hdiutil', 'attach', '-quiet', '-readonly', '-nobrowse', '-noautoopen', '-mountpoint', mount, quarantine ? image : dmg('1.4.0'))
    try { command('/usr/bin/ditto', path.join(mount, 'PAIR.app'), app) }
    finally { command('/usr/bin/hdiutil', 'detach', '-quiet', mount) }
    if (quarantine) {
        command('/usr/bin/xattr', '-w', 'com.apple.quarantine', flag, app)
        equal(command('/usr/bin/xattr', '-p', 'com.apple.quarantine', app), flag, 'installed app quarantine')
    }
    equal(fs.statSync(app).uid, uid, 'installed app owner')
    equal(version(), '1.4.0', 'baseline app version')
    seal(app)
    fs.mkdirSync(data, { recursive: true, mode: 0o700 })
    fs.writeFileSync(settings, JSON.stringify({ schema_version: 2, force_ports: true, cluster_auto_sync: false,
        cluster_id: '', cluster_friendly_name: 'VM update test', engine_allow_lan_bind: false,
        telemetry_enabled: false, telemetry_revision: 1, telemetry_collector_port: 4317,
        telemetry_payload_consent_version: 0, telemetry_record_payloads: false }), { flag: 'wx', mode: 0o600 })
}
async function tty(question) {
    if (!process.stdin.isTTY) throw new NotRun('expected desktop operator on a TTY; actual noninteractive')
    const rl = createInterface({ input: process.stdin, output: process.stdout })
    try { return (await rl.question(question)).trim() } finally { rl.close() }
}
async function baseline() {
    equal(stages().length, 0, 'preexisting stages')
    persist({ caseName, uid, app, data, boot: boot(), pending: false })
    owned = true
    installBaseline(caseName === 'quarantine')
    step = 'start baseline via open with loopback CDP'
    if (caseName === 'quarantine' && !quarantineApproved) {
        console.log('FIRST LAUNCH only: attend the VM desktop and use Open Anyway if offered. The next open retains the quarantine test.')
        try { openApp(true) } catch { /* Gatekeeper can block the first request. */ }
        const answer = await tty('After the first-launch Gatekeeper decision, enter continue (or stop): ')
        if (answer !== 'continue') throw new NotRun(`expected continue after first launch; actual ${answer === 'stop' ? 'stop' : 'not authorized'}`)
        quarantineApproved = true
        // Initial Open Anyway may run PAIR without the original CDP arguments.
        if (mains().length && !(await targets()).length) await quitApp()
    }
    if (!mains().length) openApp(true)
    const url = await renderer()
    const old = await until('baseline main PID', () => mains()[0], Boolean, 20)
    if (caseName === 'normal' || caseName === 'quarantine' || caseName === 'reboot') {
        if (await tty('Finish any normal FIRST-RUN prompts now. Watch the desktop from this point. Enter armed: ') !== 'armed')
            throw new NotRun('operator did not arm prompt observation')
    }
    return { url, old, before: hash(settings) }
}
const runningBroker = () => processes().some(p => p.path === `${cli}nvpair-ui-broker`)
async function quitApp({ awaitBroker = false } = {}) {
    if (awaitBroker && mains().length) {
        await until('PAIR ready for a quit request', () => !mains().length || runningBroker(), Boolean, 45)
    }
    if (mains().length) requestQuit()
    await until('PAIR processes to exit gracefully', () => processes().map(p => p.pid), p => p.length === 0, 30)
}
async function collectOutcome(expected, want, reason, before, old, seconds = 225) {
    step = `expect ${expected}/${want}`
    const r = await until(`record step ${expected}`, () => record()?.step ?? 'absent', s => Object.values(endings).some(([e]) => e === s), seconds)
    equal(r, expected, 'record ending')
    if (reason !== undefined) equal(record().reason, reason, 'record reason')
    const [live] = await until('running canonical PAIR process', () => mains().filter(p => p.pid !== old?.pid).map(p => ({ pid: p.pid, debug: p.cmd.includes('--remote-debugging-') })), p => p.length === 1, 45)
    equal(live.debug, false, 'helper/startup launch has no debugger arguments')
    equal(version(), want, 'installed version')
    equal((await targets()).length, 0, 'no CDP target after app reopened')
    await until('reopened PAIR broker is running', runningBroker, Boolean, 30)
    seal(app)
    equal(hash(settings), before, 'settings SHA-512')
    return record()
}
const workerBins = { scanner: 'nvpair-node-scanner', proxy: 'ollama-proxy', 'node-info': 'nvpair-node-info',
    settings: 'nvpair-node-settings', 'engine-manager': 'nvpair-engine-manager', 'lmstudio-proxy': 'lmstudio-proxy',
    'llamacpp-proxy': 'llamacpp-proxy', 'omlx-proxy': 'omlx-proxy', 'workload-manager': 'nvpair-workload-manager',
    'cluster-manager': 'nvpair-cluster-manager', scheduler: 'nvpair-job-scheduler', errors: 'nvpair-errors', 'manual-nodes': 'nvpair-manual-nodes' }

async function successful(url, old, before, want = '1.4.1', prior) {
    step = 'install via preload (Restart & install IPC)'
    const start = performance.now()
    await kickInstall(url)
    let gone, opened, healthyBy, confirmed, rec
    const running = new Map()
    const elapsed = time => ((time - start) / 1000).toFixed(3)
    await until('confirmed within 120s of reopened main process', () => {
        const now = performance.now(), main = mains()
        rec = record()
        if (prior && !(rec?.toVersion === want && rec.step === 'confirmed')) {
            const oldPresent = Boolean(stat(prior.stagedApp)?.isDirectory())
            const backupPresent = Boolean(stat(path.join(journal, prior.id, 'backup'))?.isDirectory())
            if (!oldPresent || !backupPresent) {
                // Publication and pruning may have happened during this sample.
                const current = record()
                equal(current?.toVersion === want && current.step === 'confirmed', true,
                    `retention until second confirmation (old=${oldPresent}, backup=${backupPresent})`)
            }
        }
        if (!gone && !main.some(p => p.pid === old.pid)) gone = now
        if (gone && rec?.toVersion === want && main.some(p => p.pid !== old.pid)) {
            opened ??= now
            // These are observed executable starts, not a fabricated broker RPC snapshot.
            const names = new Set(processes().map(p => path.basename(p.path)))
            for (const w of rec.requiredWorkers) if (names.has(workerBins[w]) && !running.has(w)) running.set(w, now)
            if (!healthyBy) {
                const marker = json(path.join(journal, 'confirmed.json'))
                if (marker?.id === rec.id && marker.version === want) healthyBy = now
            }
            if (rec.step === 'confirmed') { confirmed = now; return 'confirmed' }
            if (now - opened > 120000) throw new Error(`opening to confirmation: expected <=120s; actual ${(now - opened) / 1000}s`)
        }
        if (rec?.toVersion === want && ['aborted', 'undone', 'needs-attention'].includes(rec.step))
            throw new Error(`journal: expected confirmed; actual ${rec.step}/${rec.reason}`)
        return rec?.toVersion === want ? `not yet observed reopened: ${rec.step}` : `no record for ${want}`
    }, x => x === 'confirmed', 200, 80)
    equal(confirmed - opened <= 120000, true, '120s from opening')
    console.log(`TIME old-gone=${elapsed(gone)}s new-open=${elapsed(opened)}s confirmed=${elapsed(confirmed)}s (since IPC)`)
    if (caseName === 'normal') {
        equal(Boolean(healthyBy), true, 'observed current healthy confirmation marker')
        for (const w of rec.requiredWorkers) {
            equal(running.has(w), true, `worker ${w} process observed`)
            console.log(`TIME worker=${w} running-observed=${elapsed(running.get(w))}s healthy-by=${elapsed(healthyBy)}s (confirmation upper bound)`)
        }
    }
    const result = await collectOutcome('confirmed', want, '', before, old, 5)
    equal(version(checkStage(result.stagedApp)), result.fromVersion, 'retained old app')
    seal(result.stagedApp)
    const backup = path.join(journal, result.id, 'backup')
    equal(fs.statSync(backup).mode & 0o777, 0o700, 'backup directory mode')
    equal(fs.statSync(path.join(backup, 'settings.json')).mode & 0o777, 0o600, 'settings snapshot file mode')
    equal(hash(path.join(backup, 'settings.json')), before, 'retained settings hash')
    if (prior) await until('prune first old app and settings only after second confirmation',
        () => [Boolean(stat(prior.stagedApp)), Boolean(stat(path.join(journal, prior.id)))], a => !a.some(Boolean), 15)
    return result
}

async function outcomePrompt() {
    step = 'desktop prompts and host probes'
    console.log('HOST while PAIR is running: nc -G 3 -z <GUEST_IP> 14318; nc -G 3 -z <GUEST_IP> 11434')
    const answer = await tty('If both host probes answered and no update-time OS prompt appeared, enter clean. Otherwise enter prompt or unreachable: ')
    if (answer === 'prompt') stopBatch = true
    equal(answer === 'clean' ? 'clean' : answer === 'prompt' ? 'prompt' : 'unconfirmed/unreachable', 'clean', 'operator prompt and host checks')
}
function sudo(...a) { return command('/usr/bin/sudo', '-n', ...a) }
const diskutil = '/usr/sbin/diskutil'
const diskID = /^disk\d+(?:s\d+)?$/
function diskPlist(...args) {
    const file = path.join(scratch, 'diskutil.plist')
    fs.writeFileSync(file, command(diskutil, ...args))
    return JSON.parse(command('/usr/bin/plutil', '-convert', 'json', '-o', '-', file))
}
function freeApplicationsBytes() {
    const s = fs.statfsSync('/Applications')
    return s.bavail * s.bsize
}
function reserveSpace() {
    step = 'reserve space in the Applications APFS container without writing filler'
    const container = diskPlist('info', '-plist', '/System/Volumes/Data').APFSContainerReference
    equal(diskID.test(container), true, 'Data APFS container identifier')
    const bytes = Math.floor(freeApplicationsBytes() - 1.2 * 1024 ** 3)
    equal(bytes > 0, true, 'free space above test target before reserve')
    const name = `PAIR-VM-${require('node:crypto').randomUUID()}`
    // Register cleanup even if diskutil creates a volume but then exits nonzero.
    reservation = { container, name }
    console.log(`APFS test reservation: ${name} in ${container}`)
    const output = sudo(diskutil, 'apfs', 'addVolume', container, 'APFS', name, '-reserve', `${bytes}b`, '-nomount')
    reservation.id = /\bCreated new APFS Volume (disk\d+s\d+)\b/i.exec(output)?.[1]
    const free = freeApplicationsBytes() / 1024 ** 3
    if (free < 0.8 || free >= 1.6) throw new Error(`post-reserve free GiB: expected 0.8–1.6; actual ${free.toFixed(3)}`)
}
function releaseSpace() {
    const { container, name, id } = reservation
    // Confirm the identifier and label within this container before deleting.
    // If creation did not print an ID, the unique test label is the fallback.
    const apfs = diskPlist('apfs', 'list', '-plist', container)
    const volumes = apfs.Containers.find(c => c.ContainerReference === container)?.Volumes
    equal(Array.isArray(volumes), true, 'reservation container inventory')
    const matches = volumes.filter(v => v.Name === name)
    if (matches.length === 0) { reservation = undefined; return }
    equal(matches.length, 1, 'unique reservation volume')
    const found = matches[0].DeviceIdentifier
    equal(/^disk\d+s\d+$/.test(found), true, 'reservation volume identifier')
    if (id) equal(found, id, 'reservation ID still belongs to this test')
    sudo(diskutil, 'apfs', 'deleteVolume', found)
    reservation = undefined
}
function changeBundleOwner() {
    step = 'make the installed bundle readable and change its owner to root'
    const s = fs.lstatSync(app)
    equal(s.isDirectory() && s.uid === uid, true, 'test-owned installed bundle')
    originalBundle = { dev: s.dev, ino: s.ino, mode: s.mode & 0o7777,
        contentsMode: fs.statSync(`${app}/Contents`).mode & 0o7777 }
    command('/bin/chmod', '755', app, `${app}/Contents`)
    sudo('/usr/sbin/chown', 'root', app)
    equal(fs.lstatSync(app).uid, 0, 'installed bundle now belongs to root')
}
function restoreBundleOwner() {
    const s = fs.lstatSync(app)
    equal(s.isDirectory() && s.dev === originalBundle.dev && s.ino === originalBundle.ino, true, 'same test bundle before restoring owner')
    if (s.uid !== uid) sudo('/usr/sbin/chown', String(uid), app)
    command('/bin/chmod', originalBundle.mode.toString(8), app)
    command('/bin/chmod', originalBundle.contentsMode.toString(8), `${app}/Contents`)
    originalBundle = undefined
}
async function refusal(url, old, before, reason, isDownload = false) {
    const seen = logCount(reason)
    if (isDownload) await download(url, 'available')
    else await kickInstall(url)
    step = `refusal: ${reason}`
    await until(`updater logs ${reason}`, () => logCount(reason), x => x > seen, 25)
    equal(mains()[0]?.pid, old.pid, 'original PAIR PID')
    equal(version(), '1.4.0', 'original version')
    equal(record(), null, 'no journal created')
    equal(stages().length, 0, 'no staged copy')
    equal(hash(settings), before, 'settings SHA-512')
    if (reason === 'checksum') equal(fs.readdirSync(path.join(data, 'updates')).filter(n => n.includes('.dmg')).length, 0, 'no DMG or part file kept')
    return reason
}

async function capture(want, seconds, { known, afterFreeze } = {}) {
    step = `capture helper at ${want}`
    const deadline = performance.now() + seconds * 1000
    let p = known?.p, id = known?.r.id, last = 'absent'
    let yieldAt = performance.now() + 5
    while (performance.now() < deadline) {
        let r = record()
        if (r && !p) {
            // Learn the PID while the helper is on a longer step (or as soon as
            // it spawns for prepared). No process scan before the actual signal.
            p = helpers().find(h => h.cmd === `${helper} run --data-dir ${data}`)
            if (p) { id = r.id; r = record() }
        }
        last = r?.step ?? last
        if (p && r?.id === id && r.step === want) {
            try { process.kill(p.pid, 'SIGSTOP') }
            catch (err) { if (err.code === 'ESRCH') break; throw err }
            const state = ps().find(x => x.pid === p.pid && x.cmd === p.cmd)
            const current = record()
            if (state?.status.startsWith('T') && current?.id === id && current.step === want) {
                stopped.set(p.pid, p)
                if (afterFreeze) await afterFreeze()
                const frozen = record()
                equal(frozen?.id, id, 'captured update ID before fault')
                equal(frozen?.step, want, 'captured journal step before fault')
                return { p, r: frozen }
            }
            // Resume only the exact helper observed, never an unrelated process.
            if (state) releaseStop(p)
            else break
        }
        if (['confirmed', 'aborted', 'undone', 'needs-attention'].includes(last) ||
            (want === 'prepared' && last !== 'absent' && last !== 'prepared')) break
        if (performance.now() >= yieldAt) {
            await yieldLoop()
            yieldAt = performance.now() + 5
        }
    }
    throw new NotRun(`expected live helper frozen at ${want}; last observed step ${last}`)
}
async function pauseOld(url, old) {
    // Grab the original process only after it logged before-quit. Before that
    // point stopping it prevents acknowledgement instead of testing hung quit.
    const seen = logCount('App quitting')
    await kickInstall(url)
    step = 'freeze old PAIR during quit after the handoff'
    const deadline = performance.now() + 15000
    do {
        if (record()?.step === 'waiting-for-exit' && logCount('App quitting') > seen && send(old, 'SIGSTOP')) {
            stopped.set(old.pid, old)
            if (record()?.step === 'waiting-for-exit' && ps().some(p => p.pid === old.pid && p.status.startsWith('T'))) return
            releaseStop(old)
        }
        if (!mains().some(p => p.pid === old.pid)) break
        await sleep(5)
    } while (performance.now() < deadline)
    throw new NotRun(`expected old main PID frozen during quit; actual step ${record()?.step ?? 'absent'}`)
}
async function hangCase(url, old, before, force) {
    await pauseOld(url, old)
    step = 'leave old main stopped for at least 100s'
    await sleep(100000)
    equal(record()?.step, 'aborted', 'old app never exchanged')
    equal(record()?.reason, 'did-not-quit', 'quit deadline reason')
    equal(version(), '1.4.0', 'old bundle still installed')
    equal(ps().some(p => p.pid === old.pid && p.status.startsWith('T')), true, 'helper did not kill the old app')
    if (force) killStopped(old)
    else releaseStop(old)
    await collectOutcome('aborted', '1.4.0', 'did-not-quit', before, old, 10)
    return 'aborted/did-not-quit'
}
function markerWitness(id) {
    const file = path.join(journal, 'handoff.json')
    const s = stat(file)
    if (!s) return null
    equal(json(file)?.id, id, 'handoff ID')
    return `${s.dev}:${s.ino}:${s.size}:${s.mtimeMs}`
}
async function killCase(target, url, old, before) {
    const seen = logCount('helper-failed')
    let fault
    if (target === 'aborted') {
        await pauseOld(url, old)
        fault = await capture(target, 115)
    } else {
        await kickInstall(url)
        if (target === 'needs-attention') {
            const first = await capture('confirming', 70)
            // Force a proven ownership mismatch on the retained bundle only;
            // do not modify the installed bundle or its settings.
            const staged = checkStage(first.r.stagedApp)
            sudo('/usr/sbin/chown', 'root', staged)
            try { releaseStop(first.p); fault = await capture(target, 150, { known: first }) }
            finally { sudo('/usr/sbin/chown', String(uid), staged) }
        } else fault = await capture(target, /^undo/.test(target) ? 220 : 80, {
            afterFreeze: target === 'waiting-for-exit' ? () => until('old main acknowledges handoff and quits',
                () => mains().some(p => p.pid === old.pid), running => !running, 30) : undefined
        })
    }
    const { p, r } = fault
    equal(record()?.step, target, 'step immediately before SIGKILL')
    killStopped(p)
    await until('SIGKILL reaps target helper', () => helpers().some(x => x.pid === p.pid), x => !x, 10)
    if (target === 'prepared') {
        await until('helper-failed refusal', () => logCount('helper-failed'), x => x > seen, 15)
        equal(mains()[0]?.pid, old.pid, 'original main stays running')
        equal(version(), '1.4.0', 'original version')
        equal(record(), null, 'failed handoff removed journal')
        equal(stages().length, 0, 'failed handoff removed stage')
        equal(markerWitness(r.id), null, 'no startup handoff')
        await quitApp()
        // This is a new test initiation: debug only after proving refusal,
        // to observe the re-offer via the production preload (not an updater relaunch).
        openApp(true)
        const again = await renderer()
        await update(again, 'check', 30000)
        await until('update is offered again', () => update(again, 'getStatus'),
            s => s.latestVersion === '1.4.1' && ['available', 'downloaded'].includes(s.phase), 30)
        equal(version(), '1.4.0', 'reopened baseline version')
        equal(hash(settings), before, 'settings SHA-512')
        return 'refused/helper-failed'
    }
    if (target === 'aborted') releaseStop(old)
    // An already running app cannot perform startup recovery on activation.
    // Allow the new broker to start before asking that app to quit.
    if (target !== 'confirmed') await quitApp({ awaitBroker: ['opening', 'confirming'].includes(target) })
    const prior = markerWitness(r.id)
    equal(prior, null, 'no startup marker before recovery launch')
    const [ending, want, reason] = endings[target]
    openApp(false)
    const recovered = await collectOutcome(ending, want, reason, before, old)
    equal(recovered.id, r.id, 'recovered same update')
    const first = markerWitness(r.id)
    const writes = ['waiting-for-exit', 'backing-up', 'swapping', 'undo-stopping', 'undo-swapping', 'undo-restoring'].includes(target)
    equal(Boolean(first), writes, 'expected first startup handoff marker')
    await until('resume helper finished', helpers, a => a.length === 0, 20)
    await quitApp()
    openApp(false)
    await until('PAIR starts again without second handoff', mains, a => a.length === 1, 45)
    await until('PAIR broker starts again', runningBroker, Boolean, 45)
    equal(markerWitness(r.id), first, 'handoff marker not written again')
    equal(helpers().length, 0, 'no second helper')
    return reason ? `${ending}/${reason}` : ending
}

async function failedLaunch(name, url, old, before) {
    step = 'install faulty 1.4.1'
    await kickInstall(url)
    const r = await until('new app reaches confirming', record, x => x?.step === 'confirming', 80)
    const hung = name === 'hung-new-app'
    const suspect = await until('new main opens (with broker for hang case)', () => {
        const main = mains().find(p => p.pid !== old.pid)
        return main && (!hung || runningBroker()) ? main : null
    }, Boolean, 25)
    if (hung) {
        step = 'freeze the 1.4.1 main with broker running before confirmation'
        equal(send(suspect, 'SIGSTOP'), true, 'freeze new main')
        stopped.set(suspect.pid, suspect)
        equal(ps().some(p => p.pid === suspect.pid && p.cmd === suspect.cmd && p.status.startsWith('T')), true, 'new main stopped')
        equal(record()?.step, 'confirming', 'freeze in confirming before undo')
        equal(json(path.join(journal, 'confirmed.json'))?.id === r.id, false, 'frozen app has not confirmed')
    }
    equal(version(), '1.4.1', 'faulty or hung app installed before undo')
    const backup = path.join(journal, r.id, 'backup', 'settings.json')
    equal(hash(backup), before, 'settings snapshot hash before undo')
    let changed
    try { changed = JSON.parse(fs.readFileSync(backup, 'utf8')) }
    catch { throw new Error('settings snapshot: expected a JSON fixture; actual unreadable') }
    changed.cluster_friendly_name = 'Changed after exchange (VM fixture)'
    fs.writeFileSync(settings, JSON.stringify(changed))
    equal(hash(settings) === before, false, 'live settings differ from snapshot before undo')
    if (hung) {
        step = 'undo waits for the frozen new main before force-stop'
        await until('helper starts undo', () => record()?.step, s => s === 'undo-stopping', 145)
        const undoAt = performance.now()
        await sleep(5000)
        equal(ps().some(x => x.pid === suspect.pid && x.cmd === suspect.cmd && x.status.startsWith('T')), true,
            'new main still stopped five seconds after undo-stopping')
        await until('new main gone after force-stop', () => mains().some(x => x.pid === suspect.pid), x => !x, 75, 100)
        stopped.delete(suspect.pid)
        const seconds = (performance.now() - undoAt) / 1000
        console.log(`TIME hung-new-app undo-stopping-to-exit=${seconds.toFixed(3)}s`)
        if (seconds < 58 || seconds > 75) throw new Error(`new main force-stop: expected about 60s; actual ${seconds.toFixed(3)}s`)
    }
    await collectOutcome('undone', '1.4.0', 'not-confirmed', before, suspect)
    equal(json(path.join(journal, 'confirmed.json'))?.id === r.id, false, 'faulty app never confirmed')
    return 'undone/not-confirmed'
}

async function prepare(name, url, old, before) {
    if (name === 'reboot') {
        const r = await successful(url, old, before)
        await outcomePrompt()
        await until('first helper finished', helpers, a => a.length === 0, 15)
        await quitApp()
        persist({ caseName: name, uid, app, data, boot: boot(), pending: true, before, id: r.id, target: r.step })
        keep = true
        console.log('READY reboot: restart macOS normally, log in as the same user, then run verify reboot; do not open PAIR yourself.')
    } else {
        const target = name.slice('power-'.length)
        await kickInstall(url)
        const { p, r } = await capture(target, 80)
        persist({ caseName: name, uid, app, data, boot: boot(), pending: true, before, id: r.id, target })
        command('/bin/sync')
        equal(record()?.step, target, 'durable step before power cut')
        keep = true
        console.log(`READY ${name}: journal ${target}, helper PID ${p.pid} stopped. Cut power now; after boot/login run verify ${name}.`)
        await new Promise(() => {})
    }
}
async function verify(saved) {
    step = 'verify post-reboot persisted test state'
    equal(Boolean(saved?.pending), true, 'prepare was completed')
    equal(saved.caseName, caseName, 'prepared case identity')
    equal(boot() !== saved.boot, true, 'new macOS boot session')
    // Read the journal first: a login launch between reads can only make the
    // process snapshot more permissive, not pair an advanced step with stale
    // evidence that nothing was running. Count both kinds from the same ps.
    const current = record()
    equal(current?.id, saved.id, 'durable journal identity')
    const running = ps()
    const mainCount = running.filter(isMain).length
    const helperCount = running.filter(isHelper).length
    if (caseName === 'reboot') {
        equal(current?.step, saved.target, 'durable prepared step')
        equal(mainCount, 0, 'PAIR not prematurely opened')
        equal(helperCount, 0, 'no helper survived reboot')
    } else if (mainCount === 0 && helperCount === 0) {
        equal(current?.step, saved.target, 'durable prepared step without a running PAIR or helper')
    } else {
        const allowed = caseName === 'power-swapping' ? ['swapping', 'opening', 'confirming', 'confirmed'] : ['confirming', 'confirmed']
        if (!allowed.includes(current?.step)) {
            throw new Error(`durable prepared step: expected ${allowed.join(' or ')}; actual ${current?.step ?? 'absent'}`)
        }
    }
    if (mainCount > 0) {
        console.log(`OPEN ${caseName}: PAIR already opened by macOS`)
    } else {
        // Plain open (without -n) lets LaunchServices reuse an instance if
        // macOS restores PAIR between the process check and the request.
        openApp(false)
        console.log(`OPEN ${caseName}: script requested PAIR open`)
    }
    const recovered = await collectOutcome('confirmed', '1.4.1', '', saved.before, null)
    equal(recovered.id, saved.id, 'same update recovered after reboot')
    if (caseName === 'reboot') await outcomePrompt()
    return 'confirmed'
}

async function doCase(name, mode, saved) {
    if (mode === 'verify') return verify(saved)
    await offer('1.4.1', variantFor(name))
    const { url, old, before } = await baseline()
    if (name === 'changed-byte') return refusal(url, old, before, 'checksum', true)
    await download(url)
    if (mode === 'prepare') return prepare(name, url, old, before)
    if (name === 'disk-space') { reserveSpace(); return refusal(url, old, before, 'disk-space') }
    if (name === 'location') { changeBundleOwner(); return refusal(url, old, before, 'location') }
    if (name === 'terminal-open') {
        step = 'real bundled nvpair TUI in a pseudo-terminal'
        tui = spawn('/usr/bin/script', ['-q', '/dev/null', `${cli}nvpair-tui`], { stdio: 'ignore', env: { ...process.env, TERM: 'xterm-256color' } })
        tui.on('error', () => {})
        await until('nvpair-tui runs from installed bundle', () => processes().some(p => p.path === `${cli}nvpair-tui`), Boolean, 20)
        return refusal(url, old, before, 'terminal-open')
    }
    if (['wrong-id', 'wrong-version'].includes(name)) return refusal(url, old, before, 'bad-app')
    if (name.startsWith('old-')) return hangCase(url, old, before, name === 'old-force-quit')
    if (['broker-exit', 'hung-new-app'].includes(name)) return failedLaunch(name, url, old, before)
    if (name.startsWith('kill-')) return killCase(name.slice(5), url, old, before)
    const r = await successful(url, old, before)
    if (name === 'normal' || name === 'quarantine') await outcomePrompt()
    if (name === 'second-update') {
        await until('first helper finished', helpers, a => a.length === 0, 15)
        await quitApp()
        await offer('1.4.2')
        // Start a new initiating instance only after the argument-free first
        // relaunch was verified. Each helper-driven relaunch gets no args.
        openApp(true)
        const again = await renderer()
        const first = await until('1.4.1 initiating main', () => mains()[0], Boolean, 20)
        await download(again)
        await successful(again, first, before, '1.4.2', r)
    }
    return 'confirmed'
}

async function cleanup() {
    step = 'case cleanup'
    if (reservation) releaseSpace()
    if (originalBundle) restoreBundleOwner()
    for (const p of stopped.values()) releaseStop(p)
    if (tui) { tui.kill('SIGTERM'); tui = undefined }
    if (owned) {
        // PAIR can still publish a staged copy while shutting down. Use a
        // fresh inventory for each scan and again before removing bundles.
        const bundles = () => [app, ...stages()]
        const list = () => bundles().flatMap(processes)
        await quitApp().catch(() => {})
        for (const h of helpers()) send(h, 'SIGTERM')
        await until('no detached helpers during cleanup', helpers, a => a.length === 0, 15)
        const left = list()
        for (const p of left) {
            equal(p.uid, uid, 'test process owner')
            if (list().some(x => x.pid === p.pid && x.path === p.path && x.uid === uid)) process.kill(p.pid, 'SIGTERM')
        }
        await until('no test bundle processes during cleanup', () => list().map(x => x.pid), a => a.length === 0, 20)
        for (const b of bundles()) command('/bin/rm', '-rf', '--', b)
        command('/bin/rm', '-rf', '--', data)
        fs.unlinkSync(active)
        owned = false
    }
}

async function main() {
    equal(command('/usr/sbin/sysctl', '-n', 'kern.hv_vmm_present'), '1', 'VM-only runner')
    const mode = ['prepare', 'verify'].includes(args[0]) ? args.shift() : 'run'
    const cases = args.length ? args : ordinary
    for (const target of [app, data, '/Applications', root, scratch]) {
        equal(builds === target || builds.startsWith(`${target}/`), false, 'builds outside case-managed paths')
    }
    const allowed = mode === 'run' ? ordinary : split
    if (cases.some(n => !allowed.includes(n)) || (mode !== 'run' && cases.length !== 1)) throw new Error('invalid case selection; use shell entrypoint --help or --list')
    if (!stat(root)) fs.mkdirSync(root, { mode: 0o700 })
    const rs = stat(root)
    equal(rs.isDirectory() && rs.uid === uid && (rs.mode & 0o077) === 0, true, 'private VM state directory')
    if (stat(active)) equal(stat(active).isFile() && stat(active).uid === uid, true, 'private state file')
    const saved = json(active)
    if (saved) equal(saved.uid === uid && saved.app === app && saved.data === data && reuse === 'yes', true, 'reuse only test-owned app/data')
    if (saved?.pending && mode !== 'verify') throw new Error('a split case awaits verify; app/data preserved')
    if (mode === 'verify' && (!saved?.pending || saved.caseName !== cases[0] || boot() === saved.boot))
        throw new Error('verify expects matching prepare state from an earlier boot; app/data preserved')
    if (!saved) equal(Boolean(stat(app) || stat(data) || stages().length), false, 'initial VM has no PAIR app/data/stages')
    await new Promise((resolve, reject) => server.once('error', reject).listen(18080, '127.0.0.1', resolve))
    const counts = { PASS: 0, FAIL: 0, 'NOT RUN': 0 }
    try {
        if (saved && mode !== 'verify') { owned = true; await cleanup() }
        for (const name of cases) {
            caseName = name
            if (stopBatch) { counts['NOT RUN']++; console.log(`NOT RUN ${name} prior-case-stopped absent`); continue }
            let status = 'PASS', ending = 'unknown', installed = 'absent'
            if (mode === 'verify') owned = true
            const tries = /^(kill-|old-|power-)/.test(name) && mode !== 'verify' ? 3 : 1
            for (let attempt = 1; attempt <= tries; attempt++) {
                step = 'case setup'
                mainLogStart = stat(mainLog)
                try { ending = await doCase(name, mode, saved); installed = version(); status = 'PASS' }
                catch (err) {
                    diagnostics(err)
                    status = err instanceof NotRun ? 'NOT RUN' : 'FAIL'
                    try { ending = record()?.step ?? 'no-record'; installed = version() } catch { installed = 'unreadable' }
                    if (status === 'FAIL' && ((['absent', 'unreadable'].includes(installed) && ending !== 'no-record') ||
                        err.message.startsWith('settings SHA-512:'))) stopBatch = true
                }
                if (keep) return // prepare is not a test result; verify reports it.
                try { await cleanup() } catch (err) { diagnostics(err); status = 'FAIL'; stopBatch = true }
                if (status !== 'NOT RUN' || attempt === tries || stopBatch) break
                console.error(`RETRY ${name}: attempt ${attempt + 1}/${tries} from fresh 1.4.0`)
            }
            counts[status]++
            console.log(`${status} ${name} ${ending} ${installed}`)
        }
    } finally { server.closeAllConnections(); server.close() }
    console.log(`TOTAL PASS=${counts.PASS} FAIL=${counts.FAIL} NOT_RUN=${counts['NOT RUN']}`)
    if (counts.FAIL || counts['NOT RUN']) process.exitCode = 1
}
main().catch(e => { console.error(`REFUSED: ${e.message}`); process.exitCode = 2 })
