import { EventEmitter } from 'events'
import { PassThrough } from 'stream'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { TailscaleRelayController } from './TailscaleRelayController'
import { tailscaleRelayChannels } from '../tailscaleRelay'
import type { IpcMain, WebContents } from 'electron'

const { spawn, ensureDir, remove, existsSync, openExternal } = vi.hoisted(() => ({
  spawn: vi.fn(),
  ensureDir: vi.fn(),
  remove: vi.fn(),
  existsSync: vi.fn(),
  openExternal: vi.fn(),
}))
vi.mock('child_process', () => ({ spawn }))
vi.mock('fs-extra', () => ({ ensureDir, remove }))
vi.mock('fs', () => ({ existsSync }))
vi.mock('electron', () => ({ app: { isPackaged: false }, shell: { openExternal } }))

class Helper extends EventEmitter {
  pid = 1234
  stdout = new PassThrough()
  stderr = new PassThrough()
  stdin = new PassThrough()
  stdinChunks: Buffer[] = []
  exitCode: number | null = null
  signalCode: NodeJS.Signals | null = null
  kill = vi.fn((_signal?: NodeJS.Signals) => true)

  constructor() {
    super()
    this.stdin.on('data', (chunk: Buffer) => this.stdinChunks.push(Buffer.from(chunk)))
  }

  event(value: unknown) {
    this.stdout.write(JSON.stringify(value) + '\n')
  }

  exit(signal: NodeJS.Signals = 'SIGTERM') {
    this.signalCode = signal
    this.emit('exit', null, signal)
  }
}

type Handler = (event: { sender: { id: number } }, ...args: unknown[]) => unknown
let handlers: Map<string, Handler>
let controller: TailscaleRelayController
let helpers: Helper[]
let send: ReturnType<typeof vi.fn>

function invoke(channel: string, ...args: unknown[]) {
  return Promise.resolve(handlers.get(channel)!({ sender: { id: 1 } }, ...args))
}
function start(host = 'server.example.ts.net', authKey?: string) {
  const pending = invoke(tailscaleRelayChannels.start, { host, port: 25565, ...(authKey ? { authKey } : {}) })
  void pending.catch(() => undefined)
  return pending
}
async function flush() {
  await vi.advanceTimersByTimeAsync(0)
}

beforeEach(() => {
  vi.useFakeTimers()
  vi.resetAllMocks()
  handlers = new Map()
  helpers = []
  send = vi.fn()
  spawn.mockImplementation(() => {
    const child = new Helper()
    helpers.push(child)
    return child
  })
  ensureDir.mockResolvedValue(undefined)
  remove.mockResolvedValue(undefined)
  existsSync.mockReturnValue(true)
  openExternal.mockResolvedValue(undefined)
  controller = new TailscaleRelayController({ handle: (channel: string, handler: Handler) => handlers.set(channel, handler) } as unknown as IpcMain, '/test/xmcl')
  controller.attach({ id: 1, isDestroyed: () => false, send } as unknown as WebContents)
})
afterEach(() => {
  for (const child of helpers) child.exit()
  controller.dispose()
  vi.useRealTimers()
})

describe('Tailscale relay lifecycle', () => {
  it('shares startup and the ready helper for the same target', async () => {
    const first = start()
    const second = start()
    await flush()
    expect(spawn).toHaveBeenCalledTimes(1)
    helpers[0].event({ type: 'ready', port: 31234 })
    const expected = { active: true, connecting: false, host: 'server.example.ts.net', port: 25565, localPort: 31234 }
    await expect(first).resolves.toMatchObject(expected)
    await expect(second).resolves.toMatchObject(expected)
    await expect(start()).resolves.toMatchObject(expected)
    expect(spawn).toHaveBeenCalledTimes(1)
  })

  it('spawns the helper with a parent-watching stdin pipe', async () => {
    void start().catch(() => undefined)
    await flush()
    const [executable, args, options] = spawn.mock.calls[0]
    expect(executable).toContain('xmcl-tailscale-relay')
    expect(args).toEqual(expect.arrayContaining(['--watch-parent', '--target-host', 'server.example.ts.net', '--target-port', '25565']))
    expect(options.stdio).toEqual(['pipe', 'pipe', 'pipe'])
  })

  it('sends a one-time auth key over stdin, never as an argument or status field', async () => {
    const key = 'tskey-auth-test-only'
    const pending = start('server.example.ts.net', key)
    await flush()
    const [, args] = spawn.mock.calls[0]
    expect(args).toContain('--auth-key-stdin')
    expect(args).not.toContain(key)
    expect(helpers[0].stdinChunks.length).toBe(1)
    expect(Buffer.concat(helpers[0].stdinChunks).toString()).toBe(`${key}\n`)
    helpers[0].event({ type: 'ready', port: 31234 })
    await expect(pending).resolves.not.toHaveProperty('authKey')
    await expect(invoke(tailscaleRelayChannels.status)).resolves.not.toHaveProperty('authKey')
  })

  it('rejects malformed and oversized auth keys before spawning the helper', async () => {
    await expect(start('server.example.ts.net', 'key with whitespace')).rejects.toThrow('Enter a valid one-time Tailscale auth key.')
    await expect(start('server.example.ts.net', 'x'.repeat(4097))).rejects.toThrow('Enter a valid one-time Tailscale auth key.')
    expect(spawn).not.toHaveBeenCalled()
  })

  it('does not fall back to browser login when key enrollment requests authentication', async () => {
    const pending = start('server.example.ts.net', 'tskey-auth-test-only')
    await flush()
    helpers[0].event({ type: 'auth_required', url: 'https://login.tailscale.com/a/test' })
    await expect(pending).rejects.toThrow('Tailscale could not enroll with the supplied one-time auth key.')
    expect(openExternal).not.toHaveBeenCalled()
    await expect(invoke(tailscaleRelayChannels.status)).resolves.toMatchObject({
      active: false,
      error: 'Tailscale could not enroll with the supplied one-time auth key.',
    })
  })

  it('waits for the previous process to exit before reusing its state directory', async () => {
    const first = start()
    await flush()
    helpers[0].event({ type: 'ready', port: 31234 })
    await first
    const stopping = invoke(tailscaleRelayChannels.stop)
    const next = start()
    await flush()
    expect(spawn).toHaveBeenCalledTimes(1)
    helpers[0].exit()
    await stopping
    await flush()
    expect(spawn).toHaveBeenCalledTimes(2)
    helpers[1].event({ type: 'ready', port: 31235 })
    await next
    expect(send.mock.calls.at(-1)).toEqual([tailscaleRelayChannels.state, expect.objectContaining({ active: true, localPort: 31235 })])
  })

  it('cancels startup that is still creating the state directory', async () => {
    let finish!: () => void
    ensureDir.mockReturnValueOnce(new Promise<void>((resolve) => { finish = resolve }))
    const pending = start()
    await flush()
    await invoke(tailscaleRelayChannels.stop)
    finish()
    await expect(pending).rejects.toThrow('connection was stopped')
    expect(spawn).not.toHaveBeenCalled()
  })

  it('retains a nonfatal target connection error without killing the helper', async () => {
    const pending = start()
    await flush()
    helpers[0].event({ type: 'ready', port: 31234 })
    await pending
    helpers[0].event({ type: 'connection_error', message: 'Could not connect to the private server.' })
    await expect(invoke(tailscaleRelayChannels.status)).resolves.toMatchObject({ active: true, error: 'Could not connect to the private server.' })
    expect(helpers[0].kill).not.toHaveBeenCalled()
  })

  it('keeps fatal errors available to a reopened renderer and clears them on stop', async () => {
    const pending = start()
    await flush()
    helpers[0].event({ type: 'auth_required', url: 'https://login.tailscale.com/a/abc123' })
    helpers[0].event({ type: 'error', message: 'Node unavailable.' })
    await expect(pending).rejects.toThrow('Node unavailable.')
    await expect(invoke(tailscaleRelayChannels.status)).resolves.toMatchObject({ active: false, error: 'Node unavailable.' })
    await expect(invoke(tailscaleRelayChannels.status)).resolves.not.toHaveProperty('authUrl')
    await expect(invoke(tailscaleRelayChannels.openAuth)).resolves.toBe(false)
    helpers[0].exit()
    await invoke(tailscaleRelayChannels.stop)
    await expect(invoke(tailscaleRelayChannels.status)).resolves.toEqual({ active: false, connecting: false })
  })

  it('escalates a fatal helper shutdown and blocks replacement until exit', async () => {
    const pending = start()
    await flush()
    helpers[0].event({ type: 'error', message: 'Node unavailable.' })
    await expect(pending).rejects.toThrow('Node unavailable.')
    const next = start()
    await vi.advanceTimersByTimeAsync(2000)
    expect(helpers[0].kill).toHaveBeenCalledWith('SIGKILL')
    expect(spawn).toHaveBeenCalledTimes(1)
    helpers[0].exit('SIGKILL')
    await flush()
    expect(spawn).toHaveBeenCalledTimes(2)
    helpers[1].event({ type: 'ready', port: 31235 })
    await next
  })

  it('ignores non-object JSON and drains complete lines before bounding partial output', async () => {
    const pending = start()
    await flush()
    expect(() => helpers[0].event(null)).not.toThrow()
    const lines = JSON.stringify({ type: 'ready', port: 31234 }) + '\n' + '{}\n'.repeat(24_000)
    helpers[0].stdout.write(lines)
    await expect(pending).resolves.toMatchObject({ active: true, localPort: 31234 })
  })

  it('rejects untrusted login links and never opens them', async () => {
    const pending = start()
    await flush()
    helpers[0].event({ type: 'auth_required', url: 'https://example.com/login' })
    await expect(pending).rejects.toThrow('untrusted sign-in link')
    expect(openExternal).not.toHaveBeenCalled()
  })

  it('opens a trusted sign-in page once and lets the renderer reopen it', async () => {
    const pending = start()
    await flush()
    const url = 'https://login.tailscale.com/a/abc123'
    helpers[0].event({ type: 'auth_required', url })
    expect(openExternal).toHaveBeenCalledTimes(1)
    expect(openExternal).toHaveBeenLastCalledWith(url)
    expect(send).toHaveBeenCalledWith(tailscaleRelayChannels.authRequired, url)
    expect(send).toHaveBeenLastCalledWith(tailscaleRelayChannels.state, expect.objectContaining({ connecting: true, authUrl: url }))
    await expect(invoke(tailscaleRelayChannels.status)).resolves.toMatchObject({ connecting: true, authUrl: url })
    // A repeated helper event must not spam the browser window...
    helpers[0].event({ type: 'auth_required', url })
    expect(openExternal).toHaveBeenCalledTimes(1)
    // ...but the renderer can reopen the same page on demand.
    await expect(invoke(tailscaleRelayChannels.openAuth)).resolves.toBe(true)
    expect(openExternal).toHaveBeenCalledTimes(2)
    expect(openExternal).toHaveBeenLastCalledWith(url)
    helpers[0].event({ type: 'ready', port: 31234 })
    await expect(pending).resolves.not.toHaveProperty('authUrl')
    await expect(invoke(tailscaleRelayChannels.status)).resolves.not.toHaveProperty('authUrl')
    expect(send.mock.calls.at(-1)?.[1]).not.toHaveProperty('authUrl')
    send.mockClear()
    helpers[0].event({ type: 'auth_required', url })
    expect(send).not.toHaveBeenCalled()
    await expect(invoke(tailscaleRelayChannels.openAuth)).resolves.toBe(false)
    expect(openExternal).toHaveBeenCalledTimes(2)
  })

  it('does not restore an authentication link when reopening finishes after readiness', async () => {
    const pending = start()
    await flush()
    helpers[0].event({ type: 'auth_required', url: 'https://login.tailscale.com/a/abc123' })
    let finishOpen!: () => void
    openExternal.mockReturnValueOnce(new Promise<void>((resolve) => { finishOpen = resolve }))
    const reopening = invoke(tailscaleRelayChannels.openAuth)
    helpers[0].event({ type: 'ready', port: 31234 })
    await pending
    finishOpen()
    await expect(reopening).resolves.toBe(true)
    await expect(invoke(tailscaleRelayChannels.status)).resolves.not.toHaveProperty('authUrl')
    await expect(invoke(tailscaleRelayChannels.openAuth)).resolves.toBe(false)
    expect(openExternal).toHaveBeenCalledTimes(2)
  })

  it.each([tailscaleRelayChannels.stop, tailscaleRelayChannels.reset])('clears pending authentication on %s', async (channel) => {
    const pending = start()
    await flush()
    helpers[0].event({ type: 'auth_required', url: 'https://login.tailscale.com/a/abc123' })
    const closing = invoke(channel)
    await flush()
    await expect(pending).rejects.toThrow('connection was stopped')
    await expect(invoke(tailscaleRelayChannels.status)).resolves.not.toHaveProperty('authUrl')
    await expect(invoke(tailscaleRelayChannels.openAuth)).resolves.toBe(false)
    helpers[0].exit()
    await closing
    await expect(invoke(tailscaleRelayChannels.status)).resolves.toEqual({ active: false, connecting: false })
  })

  it('reports when there is no sign-in page to reopen', async () => {
    await expect(invoke(tailscaleRelayChannels.openAuth)).resolves.toBe(false)
    expect(openExternal).not.toHaveBeenCalled()
  })

  it('clears a stale target connection error once the helper opens a connection', async () => {
    const pending = start()
    await flush()
    helpers[0].event({ type: 'ready', port: 31234 })
    await pending
    helpers[0].event({ type: 'connection_error', message: 'Could not connect to the private server.' })
    await expect(invoke(tailscaleRelayChannels.status)).resolves.toMatchObject({ active: true, error: 'Could not connect to the private server.' })
    helpers[0].event({ type: 'connection_opened' })
    await expect(invoke(tailscaleRelayChannels.status)).resolves.toMatchObject({ active: true })
    await expect(invoke(tailscaleRelayChannels.status)).resolves.not.toHaveProperty('error')
    expect(helpers[0].kill).not.toHaveBeenCalled()
  })

  it('resets the sign-in identity by stopping the helper and deleting its state', async () => {
    const pending = start()
    await flush()
    helpers[0].event({ type: 'ready', port: 31234 })
    await pending
    const reset = invoke(tailscaleRelayChannels.reset)
    await flush()
    expect(helpers[0].kill).toHaveBeenCalled()
    helpers[0].exit()
    await expect(reset).resolves.toEqual({ active: false, connecting: false })
    expect(remove).toHaveBeenCalledWith('/test/xmcl/tailscale-relay')
  })

  it('rejects new starts until identity deletion has completed', async () => {
    let finishRemove!: () => void
    remove.mockReturnValueOnce(new Promise<void>((resolve) => { finishRemove = resolve }))
    const reset = invoke(tailscaleRelayChannels.reset)
    await expect(start()).rejects.toThrow('identity is being reset')
    await flush()
    expect(remove).toHaveBeenCalledTimes(1)
    await expect(start()).rejects.toThrow('identity is being reset')
    expect(ensureDir).not.toHaveBeenCalled()
    expect(spawn).not.toHaveBeenCalled()
    finishRemove()
    await expect(reset).resolves.toEqual({ active: false, connecting: false })
    const pending = start()
    await flush()
    expect(spawn).toHaveBeenCalledTimes(1)
    helpers[0].event({ type: 'ready', port: 31234 })
    await expect(pending).resolves.toMatchObject({ active: true, localPort: 31234 })
  })

  it('cancels a start waiting for process exit when identity reset begins', async () => {
    const first = start()
    await flush()
    helpers[0].event({ type: 'ready', port: 31234 })
    await first
    const stopping = invoke(tailscaleRelayChannels.stop)
    const pending = start()
    let finishRemove!: () => void
    remove.mockReturnValueOnce(new Promise<void>((resolve) => { finishRemove = resolve }))
    const reset = invoke(tailscaleRelayChannels.reset)
    await flush()
    helpers[0].exit()
    await stopping
    await expect(pending).rejects.toThrow('connection was stopped')
    await flush()
    expect(remove).toHaveBeenCalledTimes(1)
    expect(spawn).toHaveBeenCalledTimes(1)
    finishRemove()
    await expect(reset).resolves.toEqual({ active: false, connecting: false })
  })

  it('cancels a start creating its directory when identity reset begins', async () => {
    let finishDirectory!: () => void
    ensureDir.mockReturnValueOnce(new Promise<void>((resolve) => { finishDirectory = resolve }))
    const pending = start()
    await flush()
    let finishRemove!: () => void
    remove.mockReturnValueOnce(new Promise<void>((resolve) => { finishRemove = resolve }))
    const reset = invoke(tailscaleRelayChannels.reset)
    await flush()
    expect(remove).toHaveBeenCalledTimes(1)
    finishDirectory()
    await expect(pending).rejects.toThrow('connection was stopped')
    expect(spawn).not.toHaveBeenCalled()
    finishRemove()
    await expect(reset).resolves.toEqual({ active: false, connecting: false })
  })

  it('shares concurrent resets through both process shutdown and identity deletion', async () => {
    const pending = start()
    await flush()
    helpers[0].event({ type: 'ready', port: 31234 })
    await pending
    let finishRemove!: () => void
    remove.mockReturnValueOnce(new Promise<void>((resolve) => { finishRemove = resolve }))
    const first = invoke(tailscaleRelayChannels.reset)
    const second = invoke(tailscaleRelayChannels.reset)
    await flush()
    expect(helpers[0].kill).toHaveBeenCalledTimes(1)
    expect(remove).not.toHaveBeenCalled()
    helpers[0].exit()
    await flush()
    const third = invoke(tailscaleRelayChannels.reset)
    await flush()
    expect(remove).toHaveBeenCalledTimes(1)
    finishRemove()
    for (const reset of [first, second, third]) {
      await expect(reset).resolves.toEqual({ active: false, connecting: false })
    }
    expect(remove).toHaveBeenCalledTimes(1)
  })

  it('releases a failed shared reset so deletion and connection can be retried', async () => {
    remove.mockRejectedValueOnce(new Error('Identity is busy.'))
    const first = invoke(tailscaleRelayChannels.reset)
    const second = invoke(tailscaleRelayChannels.reset)
    await expect(first).rejects.toThrow('Identity is busy.')
    await expect(second).rejects.toThrow('Identity is busy.')
    expect(remove).toHaveBeenCalledTimes(1)
    await expect(invoke(tailscaleRelayChannels.reset)).resolves.toEqual({ active: false, connecting: false })
    expect(remove).toHaveBeenCalledTimes(2)
    const pending = start()
    await flush()
    helpers[0].event({ type: 'ready', port: 31234 })
    await expect(pending).resolves.toMatchObject({ active: true, localPort: 31234 })
  })

  it('does not restart after disposal', async () => {
    controller.dispose()
    await expect(start()).rejects.toThrow('connection was stopped')
    expect(spawn).not.toHaveBeenCalled()
  })
})
