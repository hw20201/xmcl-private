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
  exitCode: number | null = null
  signalCode: NodeJS.Signals | null = null
  kill = vi.fn((_signal?: NodeJS.Signals) => true)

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
function start(host = 'server.example.ts.net') {
  const pending = invoke(tailscaleRelayChannels.start, { host, port: 25565 })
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
    helpers[0].event({ type: 'error', message: 'Node unavailable.' })
    await expect(pending).rejects.toThrow('Node unavailable.')
    await expect(invoke(tailscaleRelayChannels.status)).resolves.toMatchObject({ active: false, error: 'Node unavailable.' })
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
    // A repeated helper event must not spam the browser window...
    helpers[0].event({ type: 'auth_required', url })
    expect(openExternal).toHaveBeenCalledTimes(1)
    // ...but the renderer can reopen the same page on demand.
    await expect(invoke(tailscaleRelayChannels.openAuth)).resolves.toBe(true)
    expect(openExternal).toHaveBeenCalledTimes(2)
    expect(openExternal).toHaveBeenLastCalledWith(url)
    helpers[0].event({ type: 'ready', port: 31234 })
    await pending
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

  it('does not restart after disposal', async () => {
    controller.dispose()
    await expect(start()).rejects.toThrow('connection was stopped')
    expect(spawn).not.toHaveBeenCalled()
  })
})
