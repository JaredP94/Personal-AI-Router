// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
/* VM-only companion to test-app-update-mac.sh. No npm dependencies. */
'use strict'
const { execFileSync, spawn } = require('node:child_process')
// Keep this gate before arguments, paths and any other setup.
try {
    if (execFileSync('/usr/sbin/sysctl', ['-n', 'kern.hv_vmm_present'], {
        encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore']
    }).trim() !== '1') throw new Error()
} catch {
    console.error('REFUSED: expected kern.hv_vmm_present=1 (disposable macOS VM only)')
    process.exit(2)
}
const fs = require('node:fs')
const path = require('node:path')
const os = require('node:os')
const http = require('node:http')
const { createHash } = require('node:crypto')
const { createInterface } = require('node:readline/promises')
const { setImmediate: yieldLoop, setTimeout: sleep } = require('node:timers/promises')
const { Worker, isMainThread, parentPort, workerData } = require('node:worker_threads')
process.noAsar = true
// No child, including LaunchServices, should inherit the driver's Node mode.
delete process.env.ELECTRON_RUN_AS_NODE
if (isMainThread) process.umask(0o077)
const [builds, scratch, root, reuse, ...args] = process.argv.slice(2)
const app = '/Applications/PAIR.app'
const support = path.join(os.homedir(), 'Library/Application Support')
const legacy = path.join(support, 'NVIDIA Corporation/PAIR')
const data = path.join(support, 'Nvidia Corporation/Personal AI Router')
const journal = path.join(data, 'app-update')
const helper = path.join(journal, 'helper')
const scan = path.join(scratch, 'Driver.app/Contents/Resources/cli-bin/nvpair-app-updater')
const active = path.join(root, 'active.json')
const resetRequired = path.join(root, 'reset-required')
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
    'old-resumed', 'old-force-quit', 'broker-exit', 'blank-new-app', 'hung-new-app', 'second-update', 'quarantine']
const ordinary = [...simple, ...Object.keys(endings).map(s => `kill-${s}`)]
const split = ['power-swapping', 'power-confirming', 'reboot']
const appBin = `${app}/Contents/MacOS/PAIR`
const cli = `${app}/Contents/Resources/cli-bin/`
const safeStage = /^\.PAIR-update-[a-f0-9]{16}\.app$/
const boot = () => command('/usr/sbin/sysctl', '-n', 'kern.boottime')
let caseName, step, stopBatch = false, owned = false, keep = false, reservation, baselineMount, verifyStage
let feed, tui, quarantineApproved = false
const stopped = new Map()
const owners = new Map()
const caseStages = new Set()
class NotRun extends Error {}

const command = (exe, ...argv) => timedCommand(300000, exe, ...argv)
const timedCommand = (timeout, exe, ...argv) => runCommand(timeout, exe, argv)
function runCommand(timeout, exe, argv, env) {
    try {
        return execFileSync(exe, argv, { env, encoding: 'utf8', timeout, killSignal: 'SIGKILL', stdio: ['ignore', 'pipe', 'pipe'] }).trim()
    } catch (err) {
        const code = err.status ?? err.code ?? err.signal
        // Do not echo arbitrary subprocess output or arguments.
        throw new Error(`expected ${path.basename(exe)} exit 0; actual ${code}`)
    }
}
function stat(file) { return fs.lstatSync(file, { throwIfNoEntry: false }) }
function json(file) { return stat(file) ? JSON.parse(fs.readFileSync(file, 'utf8')) : null }
function readJournalFile(name) {
    let fd
    try {
        fd = fs.openSync(path.join(journal, name), fs.constants.O_RDONLY | fs.constants.O_NOFOLLOW | fs.constants.O_NONBLOCK)
    } catch (err) { if (err.code === 'ENOENT') return null; throw new Error(`${name} is unreadable`) }
    try {
        const s = fs.fstatSync(fd, { bigint: true })
        equal(s.isFile() && s.size <= 65536n, true, `small regular ${name}`)
        return { value: JSON.parse(fs.readFileSync(fd, 'utf8')), s }
    } catch { throw new Error(`${name} is unreadable`) }
    finally { fs.closeSync(fd) }
}
// The helper replaces this file atomically. The state comes from one open.
const record = () => readJournalFile('record.json')?.value ?? null
const confirmation = () => readJournalFile('confirmed.json')?.value
const fixedKeys = ['schema', 'id', 'fromVersion', 'toVersion', 'installedApp', 'stagedApp', 'requiredWorkers']
const fixedRecord = r => Object.fromEntries(fixedKeys.map(k => [k, r[k]]))
function assertFixedRecord(r, expected) {
    equal(Boolean(r && expected), true, 'fixed journal fields available')
    for (const key of fixedKeys) {
        equal(JSON.stringify(r[key]) === JSON.stringify(expected[key]), true, `fixed journal field ${key}`)
    }
}
function checkedSplitRecord(r) {
    equal(r?.schema, 1, 'prepared journal schema')
    equal(r?.fromVersion, '1.4.0', 'prepared starting version')
    equal(r?.toVersion, '1.4.1', 'prepared target version')
    equal(r?.installedApp, app, 'prepared installed path')
    equal(typeof r?.id === 'string' && /^[a-f0-9]{16}$/.test(r.id), true, 'prepared update ID format')
    equal(r.stagedApp, `/Applications/.PAIR-update-${r.id}.app`, 'prepared staged path')
    equal(Array.isArray(r.requiredWorkers) && r.requiredWorkers.length <= 32 &&
        r.requiredWorkers.every(w => typeof w === 'string' && w.length <= 64 && /^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$/.test(w)) &&
        ['scanner', 'proxy', 'node-info', 'settings'].every(w => r.requiredWorkers.includes(w)), true, 'prepared required workers')
    return fixedRecord(r)
}
function rememberStage(r) {
    if (r && (!verifyStage || r.stagedApp === verifyStage) && typeof r.id === 'string' &&
        /^[a-f0-9]{16}$/.test(r.id) && r.stagedApp === `/Applications/.PAIR-update-${r.id}.app`)
        caseStages.add(r.stagedApp)
}
function checkStage(bundle) {
    equal(path.dirname(bundle) === '/Applications' && safeStage.test(path.basename(bundle)), true, 'canonical staged path')
    equal(stat(bundle)?.isDirectory(), true, 'staged bundle is a real directory')
    return bundle
}
const version = (bundle = app, timeout = 10000) => stat(bundle)
    ? timedCommand(timeout, '/usr/bin/plutil', '-extract', 'CFBundleShortVersionString', 'raw', `${bundle}/Contents/Info.plist`) : 'absent'
const allStages = () => fs.readdirSync('/Applications').filter(n => n.startsWith('.PAIR-update-')).map(n => `/Applications/${n}`)
const stages = () => allStages().filter(n => safeStage.test(path.basename(n)))
const seal = (bundle, timeout = 300000) => timedCommand(timeout, '/usr/bin/codesign', '--verify', '--deep', '--strict', bundle)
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
function ps(allUsers = false, withStart = false) {
    const columns = withStart ? 'pid=,uid=,stat=,lstart=,command=' : 'pid=,uid=,stat=,command='
    return runCommand(5000, '/bin/ps', ['-axww', '-o', columns], { ...process.env, LC_ALL: 'C' })
        .split('\n').flatMap(line => parseProcessLine(line, allUsers, withStart))
}
function parseProcessLine(line, allUsers, withStart) {
    const m = /^\s*(\d+)\s+(\d+)\s+(\S+)\s+(.+)$/.exec(line)
    if (m && !allUsers && Number(m[2]) !== uid) return []
    if (m) {
        const p = { pid: Number(m[1]), status: m[3], cmd: m[4] }
        if (!withStart) return [p]
        // Darwin lstart in the C locale: weekday, month, day, time, year.
        const fields = /^([A-Z][a-z]{2}\s+[A-Z][a-z]{2}\s+\d{1,2}\s+\d{2}:\d{2}:\d{2}\s+\d{4})\s+(.+)$/.exec(p.cmd)
        if (fields) return [{ ...p, started: fields[1], cmd: fields[2] }]
    }
    if (line.split(/\s+/).includes(appBin))
        throw new Error(`could not read PAIR process identity for PID ${m?.[1] ?? /^\s*(\d+)/.exec(line)?.[1] ?? 'unknown'}`)
    return []
}
const isMain = p => p.cmd === appBin || p.cmd.startsWith(`${appBin} `)
const isHelper = p => ['run', 'resume'].some(c => p.cmd === `${helper} ${c} --data-dir ${data}`)
const mains = () => ps().filter(isMain)
const mainsWithStart = () => ps(false, true).filter(p => isMain(p) && !p.status.startsWith('Z'))
const helpers = () => ps().filter(isHelper)
function send(p, signal) {
    if (!ps().some(x => x.pid === p.pid && x.cmd === p.cmd)) return false
    try { process.kill(p.pid, signal); return true } catch (e) { if (e.code === 'ESRCH') return false; throw e }
}
function releaseStop(p) {
    if (!send(p, 'SIGCONT') && ps(true).some(x => x.pid === p.pid))
        throw new Error(`stopped PID ${p.pid} still exists but no longer matches; SIGCONT not sent`)
    stopped.delete(p.pid)
}
function stop(p, signal = () => send(p, 'SIGSTOP')) {
    stopped.set(p.pid, p)
    // Keep the registration on exceptions: the signal may already have gone out.
    if (signal()) return true
    stopped.delete(p.pid)
    return false
}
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
const badAppCheck = line => line.match(/\[updater\].{0,200}\bbad-app: (Another app ID|Another version)\s*$/)?.[1]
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
    'broker-exit': 'exit', 'blank-new-app': 'blank' }[n] ?? (/^kill-undo/.test(n) ? 'exit' : ''))

function installBaseline(quarantine) {
    step = 'fresh 1.4.0 and seeded settings'
    const image = path.join(scratch, 'baseline.dmg'), mount = path.join(scratch, 'mount')
    const flag = `0081;${Math.floor(Date.now() / 1000).toString(16)};Safari;${require('node:crypto').randomUUID()}`
    if (quarantine) {
        fs.copyFileSync(dmg('1.4.0'), image)
        command('/usr/bin/xattr', '-w', 'com.apple.quarantine', flag, image)
        equal(command('/usr/bin/xattr', '-p', 'com.apple.quarantine', image), flag, 'DMG quarantine')
    }
    baselineMount = mount
    command('/usr/bin/hdiutil', 'attach', '-quiet', '-readonly', '-nobrowse', '-noautoopen', '-mountpoint', mount, quarantine ? image : dmg('1.4.0'))
    command('/usr/bin/ditto', path.join(mount, 'PAIR.app'), app)
    detachBaseline()
    if (quarantine) {
        // Dragging the app in Finder changes 0081 to 0181. With 0081, macOS runs it from a
        // translocated path, where PAIR refuses updates.
        const moved = flag.replace(/^0081/, '0181')
        command('/usr/bin/xattr', '-r', '-s', '-w', 'com.apple.quarantine', moved, app)
        equal(command('/usr/bin/xattr', '-p', 'com.apple.quarantine', app), moved, 'installed app quarantine')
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
    equal(Boolean(stat(app) || stat(data) || stat(legacy) || allStages().length), false, 'fresh case has no PAIR app/data/stages')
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
async function quitApp() {
    if (mains().length) requestQuit()
    await until('PAIR processes to exit gracefully', () => processes().map(p => p.pid), p => p.length === 0, 30)
}
function sameMain(a, b) {
    return a.pid === b.pid && a.started === b.started
}
async function quitInlineRecovery(id) {
    const original = mainsWithStart()
    // Capture can hit opening before its first launch. Leave any later main alone.
    if (!original.length) return original
    const wasPresent = p => original.some(target => sameMain(target, p))
    await until('PAIR ready for a quit request', () => !mainsWithStart().some(wasPresent) || runningBroker(), Boolean, 45)
    const rec = record()
    const current = mainsWithStart()
    if (!current.some(wasPresent)) return original
    const strict = (rec?.id !== id || !['opening', 'confirming'].includes(rec.step)) && current.every(wasPresent)
    for (const p of original) {
        if (!mainsWithStart().some(current => sameMain(p, current))) continue
        // PAIR handles SIGTERM with graceful shutdown. A LaunchServices quit
        // could arrive instead at the helper's replacement main; never send one here.
        try { process.kill(p.pid, 'SIGTERM') } catch (err) { if (err.code !== 'ESRCH') throw err }
    }
    if (strict) {
        // Recovery ended while we waited. Keep the empty-bundle assertion,
        // but still do not forward a quit request to a different main.
        await until('PAIR processes to exit gracefully', () => processes().map(p => p.pid), p => p.length === 0, 30)
        return null
    }
    await until('original PAIR main processes to exit gracefully',
        () => mainsWithStart().filter(wasPresent).map(p => p.pid),
        pids => pids.length === 0, 30)
    return original
}
async function collectOutcome(expected, want, reason, before, old, seconds = 225) {
    step = `expect ${expected}/${want}`
    let r
    await until(`record step ${expected}`, () => {
        r = record()
        return r?.step ?? 'absent'
    }, s => Object.values(endings).some(([e]) => e === s), seconds)
    if (expected === 'confirmed') equal(r?.toVersion, want, 'confirmed target version')
    assertEnding(r, expected, reason)
    rememberStage(r)
    const [live] = await until('running canonical PAIR process', () => mains().filter(p => p.pid !== old?.pid).map(p => ({ pid: p.pid, debug: p.cmd.includes('--remote-debugging-') })), p => p.length === 1, 45)
    equal(live.debug, false, 'helper/startup launch has no debugger arguments')
    equal(version(), want, 'installed version')
    equal((await targets()).length, 0, 'no CDP target after app reopened')
    await until('reopened PAIR broker is running', runningBroker, Boolean, 30)
    seal(app)
    equal(hash(settings), before, 'settings SHA-512')
    return r
}
function assertEnding(r, expected, reason) {
    equal(r?.step, expected, 'record ending')
    if (reason !== undefined) equal(r.reason, reason, 'record reason')
    if (expected === 'confirmed') {
        const marker = confirmation()
        equal(marker?.id === r.id && marker.version === r.toVersion, true, 'confirmation belongs to the same update and version')
    }
}
const workerBins = { scanner: 'nvpair-node-scanner', proxy: 'ollama-proxy', 'node-info': 'nvpair-node-info',
    settings: 'nvpair-node-settings', 'engine-manager': 'nvpair-engine-manager', 'lmstudio-proxy': 'lmstudio-proxy',
    'llamacpp-proxy': 'llamacpp-proxy', 'omlx-proxy': 'omlx-proxy', 'workload-manager': 'nvpair-workload-manager',
    'cluster-manager': 'nvpair-cluster-manager', scheduler: 'nvpair-job-scheduler', errors: 'nvpair-errors', 'manual-nodes': 'nvpair-manual-nodes' }

function retainedAppAndSettings(r, versionWanted, before, sealTimeout) {
    equal(version(checkStage(r.stagedApp), 5000), versionWanted, 'retained old app')
    seal(r.stagedApp, sealTimeout)
    const backup = path.join(journal, r.id, 'backup')
    equal(fs.statSync(backup).mode & 0o777, 0o700, 'backup directory mode')
    equal(Boolean(stat(path.join(backup, 'complete'))?.isFile() && stat(path.join(backup, 'manifest.json'))?.isFile()), true, 'backup completion files')
    const savedSettings = path.join(backup, 'settings.json')
    equal(fs.statSync(savedSettings).mode & 0o777, 0o600, 'settings snapshot file mode')
    equal(hash(savedSettings), before, 'retained settings hash')
}
async function successful(url, old, before, want = '1.4.1', prior) {
    step = 'install via preload (Restart & install IPC)'
    let start, gone, opened, markerSeen, confirmed, rec
    const install = async () => { start = performance.now(); await kickInstall(url) }
    const priorBackup = prior && path.join(journal, prior.id, 'backup')
    if (prior) {
        // Capture itself and the synchronous seal check can both overlap startup.
        await watchSamples({ oldPid: old.pid }, async read => {
            await install()
            const frozen = await capture('confirming', 80, { version: want }).catch(err => {
                if (err instanceof NotRun) throw new Error(err.message)
                throw err
            })
            try {
                step = 'check first retained app and backup with second helper stopped in confirming'
                equal(frozen.r.fromVersion, '1.4.1', 'second update starting version')
                rememberStage(frozen.r)
                retainedAppAndSettings(prior, '1.4.0', before, 15000)
            } finally {
                releaseStop(frozen.p)
            }
            const sightings = await read()
            gone = sightings.gone
            opened = sightings.opened
        })
    } else await install()
    const seenWorkers = new Map()
    const elapsed = time => ((time - start) / 1000).toFixed(3)
    await until('confirmed within 120s of reopened main process', () => {
        const main = mains()
        const mainSeen = performance.now()
        if (!gone && !main.some(p => p.pid === old.pid)) gone = mainSeen
        rec = record()
        let recordSeen = performance.now()
        rememberStage(rec)
        if (prior && rec?.toVersion === want && rec.step !== 'confirmed' &&
            (!stat(prior.stagedApp) || !stat(priorBackup))) {
            // Publication and pruning may have occurred between the reads.
            const current = record()
            recordSeen = performance.now()
            equal(current?.id === rec.id && current.step === 'confirmed', true,
                'first old app and backup retained until second confirmation')
            rec = current
        }
        if (gone && rec?.toVersion === want && main.some(p => p.pid !== old.pid)) {
            opened ??= mainSeen
            // Process sightings are not broker status or per-worker health transitions.
            const names = new Set(processes().map(p => path.basename(p.path)))
            const workersSeenAt = performance.now()
            for (const w of rec.requiredWorkers) if (names.has(workerBins[w]) && !seenWorkers.has(w)) seenWorkers.set(w, workersSeenAt)
            if (!markerSeen) {
                const marker = confirmation()
                if (marker?.id === rec.id && marker.version === want) markerSeen = performance.now()
            }
            if (rec.step === 'confirmed') { confirmed = recordSeen; return 'confirmed' }
            const elapsedSinceOpen = recordSeen - opened
            if (elapsedSinceOpen > 120000) throw new Error(`opening to confirmation: expected <=120s; actual ${elapsedSinceOpen / 1000}s`)
        }
        if (rec?.toVersion === want && ['aborted', 'undone', 'needs-attention'].includes(rec.step))
            throw new Error(`journal: expected confirmed; actual ${rec.step}/${rec.reason}`)
        return rec?.toVersion === want ? `not yet observed reopened: ${rec.step}` : `no record for ${want}`
    }, x => x === 'confirmed', 200, 80)
    equal(confirmed - opened <= 120000, true, '120s from opening')
    console.log(`TIME old-gone=${elapsed(gone)}s new-open=${elapsed(opened)}s confirmed=${elapsed(confirmed)}s (since IPC)`)
    if (caseName === 'normal') {
        equal(Boolean(markerSeen), true, 'observed current healthy confirmation marker')
        for (const w of rec.requiredWorkers) {
            equal(seenWorkers.has(w), true, `worker ${w} process observed`)
            console.log(`TIME worker=${w} process seen=${elapsed(seenWorkers.get(w))}s (observation upper bound)`)
        }
        console.log(`TIME confirmation marker seen=${elapsed(markerSeen)}s (shared observation upper bound)`)
    }
    const result = await collectOutcome('confirmed', want, '', before, old, 5)
    const expectedOld = prior ? '1.4.1' : '1.4.0'
    equal(result.fromVersion, expectedOld, 'record starting version')
    retainedAppAndSettings(result, expectedOld, before)
    // Check the two checkpoints, not the order of publication and pruning.
    if (prior) await until('first old app and backup absent after second confirmation',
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
    const input = command(diskutil, ...args)
    return JSON.parse(execFileSync('/usr/bin/plutil', ['-convert', 'json', '-o', '-', '-'], {
        input, encoding: 'utf8', timeout: 300000, killSignal: 'SIGKILL', stdio: ['pipe', 'pipe', 'ignore']
    }))
}
function freeApplicationsBytes() {
    const s = fs.statfsSync('/Applications')
    return s.bavail * s.bsize
}
async function steadyFreeApplicationsBytes() {
    const deadline = performance.now() + 90000
    const samples = []
    do {
        const free = freeApplicationsBytes()
        const now = performance.now()
        samples.push({ now, free })
        while (samples.length > 1 && now - samples[1].now >= 10000) samples.shift()
        if (now <= deadline && now - samples[0].now >= 10000) {
            const values = samples.map(s => s.free)
            if (Math.max(...values) - Math.min(...values) < 50 * 1024 ** 2) return free
        }
        if (now >= deadline) break
        await sleep(Math.min(1000, deadline - now))
    } while (performance.now() <= deadline)
    throw new Error('Applications free space did not stay within 50 MiB for 10 seconds within the 90-second wait')
}
async function reserveSpace() {
    step = 'reserve space in the Applications APFS container without writing filler'
    const container = diskPlist('info', '-plist', '/System/Volumes/Data').APFSContainerReference
    equal(diskID.test(container), true, 'Data APFS container identifier')
    const gib = 1024 ** 3
    const limit = 4, readings = []
    let freeBefore = freeApplicationsBytes()
    for (let attempt = 1; attempt <= limit; attempt++) {
        step = 'reserve space in the Applications APFS container without writing filler'
        const bytes = Math.floor(freeBefore - 1.2 * gib)
        equal(bytes > 0, true, 'free space above test target before reserve')
        const name = `PAIR-VM-${require('node:crypto').randomUUID()}`
        // Register cleanup even if diskutil creates a volume but then exits nonzero.
        reservation = { container, name }
        let free
        try {
            const output = sudo(diskutil, 'apfs', 'addVolume', container, 'APFS', name, '-reserve', `${bytes}b`, '-nomount')
            reservation.id = /\bCreated new APFS Volume (disk\d+s\d+)\b/i.exec(output)?.[1]
            // The reservation itself may trigger macOS to purge files.
            step = 'wait for steady Applications free space with reservation in place'
            free = await steadyFreeApplicationsBytes() / gib
        } finally {
            console.log(`APFS test reservation ${attempt}/${limit}: ${name} in ${container}; free GiB before=${(freeBefore / gib).toFixed(3)}, steady after=${free?.toFixed(3) ?? 'unavailable'}`)
        }
        readings.push(free.toFixed(3))
        if (free >= 0.8 && free < 1.6) return
        if (free < 0.8 || attempt === limit)
            throw new Error(`post-reserve free GiB: expected 0.8–1.6; actual ${free.toFixed(3)} (steady readings: ${readings.join(', ')})`)
        step = 'release APFS reservation and wait for steady free space before retry'
        releaseSpace()
        freeBefore = await steadyFreeApplicationsBytes()
    }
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
    owners.set(app, { dev: s.dev, ino: s.ino, mode: s.mode & 0o7777,
        contentsMode: fs.statSync(`${app}/Contents`).mode & 0o7777 })
    command('/bin/chmod', '755', app, `${app}/Contents`)
    sudo('/usr/sbin/chown', 'root', app)
    equal(fs.lstatSync(app).uid, 0, 'installed bundle now belongs to root')
}
function restoreBundleOwner(bundle) {
    const saved = owners.get(bundle)
    const s = fs.lstatSync(bundle)
    equal(s.isDirectory() && s.dev === saved.dev && s.ino === saved.ino, true, 'same test bundle before restoring owner')
    const failures = []
    const restore = (name, action) => {
        try { action() } catch (err) { failures.push(`${name}: ${err.message}`) }
    }
    if (s.uid !== uid) restore('owner', () => sudo('/usr/sbin/chown', String(uid), bundle))
    if (saved.mode !== undefined) restore('bundle mode', () => command('/bin/chmod', saved.mode.toString(8), bundle))
    if (saved.contentsMode !== undefined) restore('Contents mode', () => command('/bin/chmod', saved.contentsMode.toString(8), `${bundle}/Contents`))
    if (failures.length) throw new Error(failures.join('; '))
    owners.delete(bundle)
}
async function refusal(url, old, before, reason, isDownload = false) {
    const seen = logCount(reason)
    if (isDownload) await download(url, 'available')
    else await kickInstall(url)
    step = `refusal: ${reason}`
    await until(`updater logs ${reason}`, () => logCount(reason), x => x > seen, 25)
    const check = { 'wrong-id': 'Another app ID', 'wrong-version': 'Another version' }[caseName]
    if (check) equal(readLog(mainLog, mainLogStart).split('\n').some(line => badAppCheck(line) === check), true, `updater logs ${check}`)
    equal(mains()[0]?.pid, old.pid, 'original PAIR PID')
    equal(version(), '1.4.0', 'original version')
    equal(record(), null, 'no journal created')
    equal(stages().length, 0, 'no staged copy')
    equal(hash(settings), before, 'settings SHA-512')
    if (reason === 'checksum') equal(fs.readdirSync(path.join(data, 'updates')).filter(n => n.includes('.dmg')).length, 0, 'no DMG or part file kept')
    return reason
}

async function capture(want, seconds, { known, afterFreeze, version: wantedVersion = '1.4.1' } = {}) {
    step = `capture helper at ${want}`
    const deadline = performance.now() + seconds * 1000
    let p = known?.p, id = known?.r.id, last = 'absent'
    let yieldAt = performance.now() + 5
    while (performance.now() < deadline) {
        let r = record()
        if (r?.toVersion === wantedVersion && !p) {
            // Learn the PID while the helper is on a longer step (or as soon as
            // it spawns for prepared). No process scan before the actual signal.
            p = helpers().find(h => h.cmd === `${helper} run --data-dir ${data}`)
            if (p) { id = r.id; r = record() }
        }
        if (r?.toVersion === wantedVersion) {
            last = r.step
            rememberStage(r)
        }
        if (p && r?.id === id && r.step === want) {
            // Keep the fast path for short-lived steps; check PID/command and
            // the actual stopped state immediately after the signal.
            if (!stop(p, () => {
                try { process.kill(p.pid, 'SIGSTOP'); return true }
                catch (err) { if (err.code === 'ESRCH') return false; throw err }
            })) break
            const state = ps().find(x => x.pid === p.pid && x.cmd === p.cmd)
            const current = record()
            if (state?.status.startsWith('T') && current?.id === id && current.step === want) {
                if (afterFreeze) await afterFreeze()
                const frozen = record()
                equal(frozen?.id, id, 'captured update ID before fault')
                equal(frozen?.step, want, 'captured journal step before fault')
                return { p, r: frozen }
            }
            // Resume only the exact helper observed, never an unrelated process.
            releaseStop(p)
            if (!state) break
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
        if (record()?.step === 'waiting-for-exit' && logCount('App quitting') > seen && stop(old)) {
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
    const marker = readJournalFile('handoff.json')
    if (!marker) return null
    equal(marker.value?.id === id, true, 'handoff ID matches')
    return `${marker.s.dev}:${marker.s.ino}:${marker.s.mtimeNs}:${id}`
}
const resumeCmd = `${helper} resume --data-dir ${data}`
function serveSamples(get, interval, watchedFile) {
    let error
    function sample() {
        try { return get() } catch (err) { error ??= err.message }
    }
    // Keep sampling while the main thread is busy (e.g. verifying a seal).
    if (watchedFile) {
        // fs.watch wakes on rename; poll as well since events can coalesce.
        const watch = fs.watch(journal, (_, name) => { if (!name || name === watchedFile) sample() })
        watch.on('error', err => { error ??= err.code ?? `${watchedFile} watch failed` })
    }
    setInterval(sample, interval)
    parentPort.on('message', () => {
        const snapshot = sample()
        parentPort.postMessage(error ? { error } : snapshot)
    })
}
function sampleRecovery({ id, excludedPid }) {
    const handoffs = new Set(), resumes = new Set(), afterFault = new Set()
    serveSamples(() => {
        const witness = markerWitness(id)
        if (witness) handoffs.add(witness)
        const running = ps()
        const faultGone = !running.some(p => p.pid === excludedPid && isHelper(p) && !p.status.startsWith('Z'))
        for (const p of running) {
            if (p.pid === excludedPid || p.cmd !== resumeCmd) continue
            resumes.add(p.pid)
            if (faultGone) afterFault.add(p.pid)
        }
        return { witness, handoffs: handoffs.size, resumes: resumes.size, afterFault: afterFault.size }
    }, 10, 'handoff.json')
}
function sampleMain({ oldPid }) {
    let gone, opened
    serveSamples(() => {
        if (opened === undefined) {
            const main = mains()
            const now = performance.now()
            if (!main.some(p => p.pid === oldPid)) {
                gone ??= now
                if (main.length) opened = now
            }
        }
        return { gone, opened }
    }, 25)
}
async function watchSamples(workerData, body) {
    const worker = new Worker(__filename, { argv: process.argv.slice(2), workerData })
    let error, reply, rejectReply
    worker.on('error', err => { error = err; rejectReply?.(err) })
    worker.on('exit', code => { error ??= new Error(`case observer exited ${code}`); rejectReply?.(error) })
    worker.on('message', data => {
        if (data.error) rejectReply?.(new Error(`case observation: ${data.error}`))
        else reply?.(data)
    })
    const read = () => new Promise((resolve, reject) => {
        if (error) { reject(error); return }
        reply = resolve
        rejectReply = reject
        worker.postMessage('sample')
    })
    try {
        const initial = await read() // Do not trigger the fault or install until the sampler is armed.
        return await body(read, initial)
    } finally { await worker.terminate() }
}
// Successful kill sequence (from the stopped run helper through the no-replay open):
// Target                                          Handoffs   Resume helpers seen
// prepared; confirmed/undone/aborted/needs-attention   0              0
// waiting-for-exit/backing-up; all undo steps          1              1
// swapping                                            1             1–2
// opening/confirming                                  0             1–2
// The swap handoff opens New, which can also spawn an inline lock contender.
// At opening/confirming the run helper may already have opened New. After
// its targeted quit, the helper retry or our plain open can start one more
// main. The plain open activates a replacement already running. A quit-request
// instance and the final open on an ended record do not resume.
function recoveryBudget(target) {
    if (target === 'swapping') return { handoffs: 1, minResumes: 1, maxResumes: 2 }
    if (['waiting-for-exit', 'backing-up', 'undo-stopping', 'undo-swapping', 'undo-restoring'].includes(target))
        return { handoffs: 1, minResumes: 1, maxResumes: 1 }
    if (['opening', 'confirming'].includes(target)) return { handoffs: 0, minResumes: 1, maxResumes: 2 }
    return { handoffs: 0, minResumes: 0, maxResumes: 0 }
}
function assertSameRecovery(first, again, launch) {
    equal(again.witness, first.witness, 'handoff marker not written again')
    equal(again.handoffs, first.handoffs, `no new handoff observed on ${launch}`)
    equal(again.resumes, first.resumes, `no new resume helper observed on ${launch}`)
}
async function assertNoReplay(read, first) {
    openApp(false)
    await until('PAIR starts again without second handoff', mains, a => a.length === 1, 45)
    await until('PAIR broker starts again', runningBroker, Boolean, 45)
    assertSameRecovery(first, await read(), 'second open')
    equal(helpers().length, 0, 'no second helper')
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
            const { dev, ino } = fs.lstatSync(staged)
            owners.set(staged, { dev, ino })
            sudo('/usr/sbin/chown', 'root', staged)
            releaseStop(first.p)
            fault = await capture(target, 150, { known: first })
            restoreBundleOwner(staged)
        } else fault = await capture(target, /^undo/.test(target) ? 220 : 80, {
            afterFreeze: target === 'waiting-for-exit' ? () => until('old main acknowledges handoff and quits',
                () => mains().some(p => p.pid === old.pid), running => !running, 30) : undefined
        })
    }
    const { p, r } = fault
    return watchSamples({ id: r.id, excludedPid: p.pid }, async (read, initial) => {
        equal(initial.witness, null, 'no startup marker before killing run helper')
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
            // Debug only after proving refusal, to observe the re-offer via
            // the production preload (not an updater relaunch).
            openApp(true)
            const again = await renderer()
            await update(again, 'check', 30000)
            await until('update is offered again', () => update(again, 'getStatus'),
                s => s.latestVersion === '1.4.1' && ['available', 'downloaded'].includes(s.phase), 30)
            equal(version(), '1.4.0', 'reopened baseline version')
            equal(hash(settings), before, 'settings SHA-512')
            const observation = await read()
            equal(observation.handoffs, 0, 'no handoff on re-offer')
            equal(observation.resumes, 0, 'no resume helper on re-offer')
            await quitApp()
            await assertNoReplay(read, observation)
            console.log(`RECOVERY ${target}: refused before startup; handoffs=${observation.handoffs}, resume processes seen=${observation.resumes}`)
            return 'refused/helper-failed'
        }
        if (target === 'aborted') releaseStop(old)
        // An already running app cannot perform startup recovery on activation.
        // Allow the new broker to start before asking that app to quit.
        const inlineTarget = ['opening', 'confirming'].includes(target)
        let quitMains = null
        if (inlineTarget) quitMains = await quitInlineRecovery(r.id)
        else if (target !== 'confirmed') await quitApp()
        const [ending, want, reason] = endings[target]
        const budget = recoveryBudget(target)
        const waitForHelper = () => until('resume helper finished', helpers, a => a.length === 0, 20)
        function checkRecovery(first) {
            equal(Boolean(first.witness), budget.handoffs === 1, 'expected first startup handoff marker')
            equal(first.handoffs, budget.handoffs, 'startup handoff publications observed')
            equal(first.resumes >= budget.minResumes && first.resumes <= budget.maxResumes, true,
                `observed ${first.resumes} resume helpers (allowed ${budget.minResumes}–${budget.maxResumes})`)
            if (budget.minResumes > 0)
                equal(first.afterFault >= budget.minResumes, true, 'resume helper seen after killed helper exited')
        }
        // Check the watcher, then read the record so an ending published while
        // sampling takes the ended branch. Sample again after that helper exits.
        await read()
        const beforeOpen = record()
        const finishedBeforeOpen = beforeOpen?.id === r.id && beforeOpen.step === ending
        let first
        if (finishedBeforeOpen) {
            await waitForHelper()
            first = await read()
            checkRecovery(first)
        }
        if (quitMains !== null) {
            const reopened = mainsWithStart().some(p => !quitMains.some(original => sameMain(original, p)))
            console.log(`REOPEN ${target}: ${reopened ? 'helper-opened PAIR observed' : 'no helper-opened PAIR observed'} before controlled open`)
        }
        openApp(false)
        const recovered = await collectOutcome(ending, want, reason, before, old)
        equal(recovered.id, r.id, 'recovered same update')
        await waitForHelper()
        await quitApp()
        const afterOpen = await read()
        if (finishedBeforeOpen) assertSameRecovery(first, afterOpen, 'controlled open')
        else {
            first = afterOpen
            checkRecovery(first)
        }
        const route = first.handoffs ? 'exit-and-handoff' : first.resumes ? 'inline resume' : 'finished record'
        const timing = finishedBeforeOpen ? 'ended before controlled open' : 'unfinished before controlled open'
        await assertNoReplay(read, first)
        console.log(`RECOVERY ${target}: ${route}; handoffs=${first.handoffs}, resume processes seen=${first.resumes}; ${timing}`)
        return reason ? `${ending}/${reason}` : ending
    })
}

// Running is not healthy: this shows only that no service exited or restarted while the page was missing.
async function servicesOutlastBlankPage(r, suspect, confirmingAt) {
    step = 'services of the blank 1.4.1 keep running until shortly before the confirmation limit'
    const main = mainsWithStart().find(p => p.pid === suspect.pid)
    equal(Boolean(main), true, 'blank app main running')
    const broker = `${cli}nvpair-ui-broker`
    const paths = [broker, ...Object.values(workerBins).map(b => `${cli}${b}`)]
    const services = () => processes().filter(p => paths.includes(p.path))
    const wanted = [broker, ...r.requiredWorkers.map(w => `${cli}${workerBins[w]}`)]
    const first = await until('broker and every worker of the blank app running', services,
        up => wanted.every(w => up.some(p => p.path === w)), 45)
    await sleep(confirmingAt + 110000 - performance.now())
    const later = services()
    const lost = first.filter(p => !later.some(q => q.pid === p.pid && q.path === p.path))
    equal(lost.map(p => `${path.basename(p.path)} ${p.pid}`).join(', '), '',
        'services of the blank app that exited or restarted before the confirmation limit')
    equal(mainsWithStart().some(p => sameMain(p, main)), true, 'same blank app main just before the confirmation limit')
    equal(record()?.step, 'confirming', 'still confirming when the services were checked')
}

async function failedLaunch(name, url, old, before) {
    step = 'install faulty 1.4.1'
    await kickInstall(url)
    const r = await until('new app reaches confirming', record, x => x?.step === 'confirming', 80)
    const confirmingAt = performance.now()
    rememberStage(r)
    const hung = name === 'hung-new-app'
    const suspect = await until('new main opens (with broker for hang case)', () => {
        const main = mains().find(p => p.pid !== old.pid)
        // A blank page must be the only fault, so its broker has to be up.
        return main && (!(hung || name === 'blank-new-app') || runningBroker()) ? main : null
    }, Boolean, 25)
    if (hung) {
        step = 'freeze the 1.4.1 main with broker running before confirmation'
        equal(stop(suspect), true, 'freeze new main')
        equal(ps().some(p => p.pid === suspect.pid && p.cmd === suspect.cmd && p.status.startsWith('T')), true, 'new main stopped')
        equal(record()?.step, 'confirming', 'freeze in confirming before undo')
        equal(confirmation()?.id === r.id, false, 'frozen app has not confirmed')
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
    if (name === 'blank-new-app') await servicesOutlastBlankPage(r, suspect, confirmingAt)
    await collectOutcome('undone', '1.4.0', 'not-confirmed', before, suspect)
    equal(confirmation()?.id === r.id, false, 'faulty app never confirmed')
    return 'undone/not-confirmed'
}

async function prepare(name, url, old, before) {
    if (name === 'reboot') {
        const r = await successful(url, old, before)
        await outcomePrompt()
        await until('first helper finished', helpers, a => a.length === 0, 15)
        await quitApp()
        persist({ caseName: name, uid, app, data, boot: boot(), pending: true, before, fixed: checkedSplitRecord(r), target: r.step })
        keep = true
        console.log('READY reboot: restart macOS normally, log in as the same user, then run verify reboot; do not open PAIR yourself.')
    } else {
        const target = name.slice('power-'.length)
        await kickInstall(url)
        const { p, r } = await capture(target, 80)
        persist({ caseName: name, uid, app, data, boot: boot(), pending: true, before, fixed: checkedSplitRecord(r), target })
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
    assertFixedRecord(current, saved.fixed)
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
    assertFixedRecord(recovered, saved.fixed)
    if (caseName === 'reboot') await outcomePrompt()
    const final = record()
    assertFixedRecord(final, saved.fixed)
    assertEnding(final, 'confirmed', '')
    return 'confirmed'
}

async function doCase(name, mode, saved) {
    if (mode === 'verify') return verify(saved)
    await offer('1.4.1', variantFor(name))
    const { url, old, before } = await baseline()
    if (name === 'changed-byte') return refusal(url, old, before, 'checksum', true)
    await download(url)
    if (mode === 'prepare') return prepare(name, url, old, before)
    if (name === 'disk-space') { await reserveSpace(); return refusal(url, old, before, 'disk-space') }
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
    if (['broker-exit', 'blank-new-app', 'hung-new-app'].includes(name)) return failedLaunch(name, url, old, before)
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

function detachBaseline() {
    const mount = stat(baselineMount)
    if (mount && mount.dev !== fs.statSync(scratch).dev) {
        try { command('/usr/bin/hdiutil', 'detach', '-quiet', baselineMount) }
        catch { command('/usr/bin/hdiutil', 'detach', '-force', '-quiet', baselineMount) }
    }
    baselineMount = undefined
}
const cleanupWait = new Int32Array(new SharedArrayBuffer(4))
function waitIdle(label, list, seconds) {
    const deadline = performance.now() + seconds * 1000
    let remaining
    do {
        remaining = list()
        if (!remaining.length) return
        Atomics.wait(cleanupWait, 0, 0, 100)
    } while (performance.now() < deadline)
    throw new Error(`${label}: remaining PIDs ${remaining.map(p => p.pid).join(', ')}`)
}
function requireOwnedDir(dir) {
    const s = stat(dir)
    if (s && (!s.isDirectory() || s.uid !== uid)) throw new Error(`not a real user-owned directory: ${dir}`)
}
function refuseTestVolumes() {
    const mounted = fs.readdirSync('/Volumes').filter(n => n.startsWith('PAIR-VM-'))
    const apfs = diskPlist('apfs', 'list', '-plist')
    equal(Array.isArray(apfs.Containers), true, 'APFS container inventory')
    equal(apfs.Containers.every(c => Array.isArray(c.Volumes)), true, 'APFS volume inventory')
    const names = apfs.Containers.flatMap(c => c.Volumes).map(v => v.Name).filter(n => n?.startsWith('PAIR-VM-'))
    const leftovers = [...new Set([...mounted, ...names])]
    if (leftovers.length) throw new Error(`leftover test volumes: ${leftovers.join(', ')}; reset the VM`)
}
function preserveCase() {
    // Keep this separate from active.json so even a malformed record or a
    // failed verify before it opens PAIR cannot be retried by --reuse-test-vm.
    const fd = fs.openSync(resetRequired, 'wx', 0o600)
    try { fs.writeFileSync(fd, `${caseName ?? 'startup'}\n`); fs.fsyncSync(fd) }
    finally { fs.closeSync(fd) }
    const dir = fs.openSync(root, 'r')
    try { fs.fsyncSync(dir) } finally { fs.closeSync(dir) }
}
function cleanup(preserve) {
    step = 'case cleanup'
    const failures = []
    const run = (name, action) => {
        try { action() } catch (err) { failures.push(`${name}: ${err.message}`) }
    }
    // Synchronous so a signal handler cannot race outstanding case code while
    // releasing resources. Each independent operation gets its own attempt.
    if (owned) run('inventory detached helpers', () => {
        for (const h of helpers()) {
            const registered = stopped.get(h.pid)
            if (!registered || registered.cmd === h.cmd) run(`stop helper ${h.pid}`, () => send(h, 'SIGTERM'))
        }
    })
    for (const p of stopped.values()) run(`resume stopped process ${p.pid}`, () => releaseStop(p))
    if (reservation) run(`volume ${reservation.name}`, releaseSpace)
    if (baselineMount) run(`baseline mount ${baselineMount}`, detachBaseline)
    for (const bundle of owners.keys()) run(`owner/mode ${bundle}`, () => restoreBundleOwner(bundle))
    if (tui) run(`close TUI launcher ${tui.pid ?? '(no PID)'}`, () => { tui.kill('SIGTERM'); tui = undefined })
    if (owned) {
        run('wait for detached helpers', () => waitIdle('detached helpers', helpers, 15))
        if (!verifyStage) run('identify current test stage', () => rememberStage(record()))
        // Give PAIR a normal quit before sending TERM to same-user processes
        // from the canonical test app and the stages this case recorded.
        let mainPresent = false
        run('inventory main processes', () => { mainPresent = mains().some(p => !stopped.has(p.pid)) })
        if (mainPresent) {
            try { requestQuit(); waitIdle('PAIR', () => processes(), 30) }
            catch { /* Explicit process cleanup below gets a separate attempt. */ }
        }
        for (const bundle of [app, ...caseStages]) {
            run(`stop bundle processes ${bundle}`, () => {
                for (const p of processes(bundle)) run(`stop bundle process ${p.pid} (${bundle})`, () => {
                    if (stopped.has(p.pid)) return // Still registered: not safely released.
                    equal(p.uid, uid, 'test process owner')
                    if (processes(bundle).some(x => x.pid === p.pid && x.path === p.path && x.uid === uid)) {
                        try { process.kill(p.pid, 'SIGTERM') } catch (err) { if (err.code !== 'ESRCH') throw err }
                    }
                })
            })
        }
        for (const bundle of [app, ...caseStages]) run(`wait for bundle processes ${bundle}`, () => waitIdle(bundle, () => processes(bundle), 20))
        run('recheck detached helpers', () => waitIdle('detached helpers', helpers, 15))
    }
    if (owned && !preserve && !failures.length) {
        run('check paths before removing test files', () => {
            const unknown = allStages().filter(b => !caseStages.has(b))
            if (unknown.length) throw new Error(`unknown stages: ${unknown.join(', ')}`)
            for (const dir of [app, ...caseStages, data]) requireOwnedDir(dir)
        })
        if (!failures.length) run('remove test files', () => {
            for (const b of [app, ...caseStages, data]) command('/bin/rm', '-rf', '--', b)
            fs.unlinkSync(active)
            owned = false
            caseStages.clear()
        })
    }
    if (preserve || failures.length) {
        run('mark VM for reset', preserveCase)
        run('list preserved stages', () => console.error(`PRESERVED staged paths: ${allStages().join(', ') || '(none)'}`))
        console.error(`PRESERVED app: ${app}; data: ${data}; test state: ${root}. Inspect the evidence and reset the VM before rerunning.`)
    }
    for (const failure of failures) console.error(`CLEANUP FAILED ${failure}`)
    return failures.length === 0
}

async function main() {
    equal(process.arch === 'arm64' && uid !== 0 && command('/usr/bin/stat', '-f', '%u', '/dev/console') === String(uid),
        true, 'ordinary arm64 user with active desktop')
    equal(Boolean(stat(legacy)), false, 'no legacy PAIR data that could be migrated')
    refuseTestVolumes()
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
    if (stat(resetRequired)) throw new Error('a case failed or was interrupted; inspect the preserved files and reset the VM')
    const stateFile = stat(active)
    if (stateFile) equal(stateFile.isFile() && stateFile.uid === uid && (stateFile.mode & 0o077) === 0, true, 'private state file')
    const saved = json(active)
    if (stateFile) {
        equal(saved?.uid === uid && saved.app === app && saved.data === data && reuse === 'yes', true, 'reuse only test-owned app/data')
        if (mode !== 'verify') throw new Error(saved.pending ? 'a split case awaits verify; app/data preserved' : 'unfinished test state; reset the VM')
    }
    if (mode === 'verify') {
        if (!saved?.pending || saved.caseName !== cases[0] || boot() === saved.boot)
            throw new Error('verify expects matching prepare state from an earlier boot; app/data preserved')
        // Do not use live record.json to claim an extra stage. Check the names
        // and owner from the saved prepare state before starting recovery.
        const fixed = checkedSplitRecord(saved.fixed)
        const unknown = allStages().filter(b => b !== fixed.stagedApp)
        if (unknown.length) throw new Error(`unexpected stages: ${unknown.join(', ')}; reset the VM`)
        for (const dir of [app, data, fixed.stagedApp]) requireOwnedDir(dir)
        verifyStage = fixed.stagedApp
        rememberStage(fixed)
        owned = true
    } else {
        const existing = allStages()
        if (stat(app) || stat(data) || existing.length) throw new Error(`preexisting PAIR app/data/stages${existing.length ? `: ${existing.join(', ')}` : ''}; reset the VM`)
    }
    for (const [signal, code] of [['SIGINT', 130], ['SIGTERM', 143], ['SIGHUP', 129]]) {
        process.on(signal, () => {
            console.error(`INTERRUPTED ${signal}`)
            cleanup(true)
            process.exit(code)
        })
    }
    const counts = { PASS: 0, FAIL: 0, 'NOT RUN': 0 }
    try {
        await new Promise((resolve, reject) => server.once('error', reject).listen(18080, '127.0.0.1', resolve))
        for (const name of cases) {
            caseName = name
            if (stopBatch) { counts['NOT RUN']++; console.log(`NOT RUN ${name} prior-case-stopped absent`); continue }
            let status = 'PASS', ending = 'unknown', installed = 'absent'
            const tries = /^(kill-|old-|power-)/.test(name) && mode !== 'verify' ? 3 : 1
            for (let attempt = 1; attempt <= tries; attempt++) {
                step = 'case setup'
                try {
                    mainLogStart = stat(mainLog)
                    ending = await doCase(name, mode, saved)
                    installed = version()
                    status = 'PASS'
                }
                catch (err) {
                    diagnostics(err)
                    status = err instanceof NotRun ? 'NOT RUN' : 'FAIL'
                    try { ending = record()?.step ?? 'no-record'; installed = version() } catch { installed = 'unreadable' }
                }
                if (keep && status === 'PASS') return // prepare is not a test result; verify reports it.
                const preserve = status === 'FAIL' || (status === 'NOT RUN' && attempt === tries)
                if (!cleanup(preserve)) { status = 'FAIL'; stopBatch = true }
                if (preserve) stopBatch = true
                if (status !== 'NOT RUN' || stopBatch) break
                console.error(`RETRY ${name}: attempt ${attempt + 1}/${tries} from fresh 1.4.0`)
            }
            counts[status]++
            console.log(`${status} ${name} ${ending} ${installed}`)
        }
    } catch (err) {
        if (owned) cleanup(true)
        throw err
    } finally { server.closeAllConnections(); server.close() }
    console.log(`TOTAL PASS=${counts.PASS} FAIL=${counts.FAIL} NOT_RUN=${counts['NOT RUN']}`)
    if (counts.FAIL || counts['NOT RUN']) process.exitCode = 1
}
if (isMainThread) main().catch(e => { console.error(`REFUSED: ${e.message}`); process.exitCode = 2 })
else if (workerData.oldPid !== undefined) sampleMain(workerData)
else sampleRecovery(workerData)
