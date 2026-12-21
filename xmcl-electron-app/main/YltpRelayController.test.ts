import { EventEmitter } from 'events'
import { PassThrough } from 'stream'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { YltpRelayController } from './YltpRelayController'
import { yltpRelayChannels, type YltpRelayTarget } from '../yltpRelay'
import type { IpcMain, WebContents } from 'electron'

const { spawn, safeStorage, existsSync } = vi.hoisted(() => ({
  spawn: vi.fn(),
  existsSync: vi.fn(),
  safeStorage: {
    isEncryptionAvailable: vi.fn(),
    encryptString: vi.fn(),
    decryptString: vi.fn(),
    getSelectedStorageBackend: vi.fn(),
  },
}))
vi.mock('child_process', () => ({ spawn }))
vi.mock('fs', () => ({ existsSync }))
vi.mock('electron', () => ({ app: { isPackaged: false }, safeStorage }))

class Helper extends EventEmitter {
  pid = 1234
  exitCode: number | null = null
  signalCode: NodeJS.Signals | null = null
  stdout = new PassThrough()
  stderr = new PassThrough()
  stdin = new PassThrough()
  input: Buffer[] = []
  kill = vi.fn((_signal?: NodeJS.Signals) => true)

  constructor() {
    super()
    this.stdin.on('data', (value: Buffer) => this.input.push(Buffer.from(value)))
  }

  event(value: unknown) {
    this.stdout.write(`${JSON.stringify(value)}\n`)
  }

  exit(signal: NodeJS.Signals = 'SIGTERM') {
    this.signalCode = signal
    this.emit('exit', null, signal)
  }
}

type Handler = (event: { sender: { id: number } }, ...args: unknown[]) => unknown
let handlers: Map<string, Handler>
let controller: YltpRelayController
let helpers: Helper[]
let storage: { get: ReturnType<typeof vi.fn>; put: ReturnType<typeof vi.fn> }
let send: ReturnType<typeof vi.fn>

function invoke(channel: string, ...args: unknown[]) {
  return Promise.resolve(handlers.get(channel)!({ sender: { id: 1 } }, ...args))
}
async function flush() {
  await vi.advanceTimersByTimeAsync(0)
}
function target(override: Partial<YltpRelayTarget> = {}): YltpRelayTarget {
  return { role: 'client', serverHost: 'yltp.example.net', ...override }
}

beforeEach(() => {
  vi.useFakeTimers()
  vi.resetAllMocks()
  handlers = new Map()
  helpers = []
  send = vi.fn()
  storage = { get: vi.fn().mockResolvedValue(undefined), put: vi.fn().mockResolvedValue(undefined) }
  spawn.mockImplementation(() => {
    const child = new Helper()
    helpers.push(child)
    return child
  })
  existsSync.mockReturnValue(true)
  safeStorage.isEncryptionAvailable.mockReturnValue(true)
  safeStorage.getSelectedStorageBackend.mockReturnValue('gnome_libsecret')
  safeStorage.encryptString.mockImplementation((value: string) => Buffer.from(`cipher:${value}`))
  safeStorage.decryptString.mockImplementation((value: Buffer) => {
    const decoded = value.toString()
    if (!decoded.startsWith('cipher:')) throw new Error('invalid cipher')
    return decoded.slice('cipher:'.length)
  })
  controller = new YltpRelayController(
    {
      handle: (channel: string, handler: Handler) => handlers.set(channel, handler),
    } as unknown as IpcMain,
    storage as never,
  )
  controller.attach({ id: 1, isDestroyed: () => false, send } as unknown as WebContents)
})
afterEach(async () => {
  for (const child of helpers) child.exit()
  await controller.dispose()
  vi.useRealTimers()
})

async function ready(index = 0, value: unknown = { type: 'ready', role: 'client', port: 25566 }) {
  await flush()
  helpers[index].event(value)
}

describe('YLTP relay lifecycle', () => {
  it('starts a client helper with the key only over stdin and reports the loopback port', async () => {
    const key = 'ylpt-shared-secret-test'
    const pending = invoke(yltpRelayChannels.start, target({ key }))
    await ready()
    await expect(pending).resolves.toMatchObject({
      active: true,
      connecting: false,
      role: 'client',
      localPort: 25566,
    })
    const [executable, args, options] = spawn.mock.calls[0]
    expect(executable).toContain('xmcl-yltp')
    expect(args).toEqual(['-launcher-helper'])
    expect(options.stdio).toEqual(['pipe', 'pipe', 'pipe'])
    const input = Buffer.concat(helpers[0].input).toString()
    expect(JSON.parse(input).key).toBe(key)
    expect(JSON.stringify(spawn.mock.calls)).not.toContain(key)
    await expect(invoke(yltpRelayChannels.status)).resolves.not.toHaveProperty('key')
    await expect(invoke(yltpRelayChannels.status)).resolves.not.toHaveProperty('secret')
  })

  it('persists the key only as safeStorage ciphertext and reloads it for the same role', async () => {
    const key = 'remember-me-key-test'
    const first = invoke(yltpRelayChannels.start, target({ key, rememberKey: true }))
    await ready()
    await first
    expect(storage.put).toHaveBeenCalledTimes(1)
    const ciphertext = storage.put.mock.calls[0][2] as string
    expect(ciphertext).toMatch(/^safe-storage-v1:/)
    expect(ciphertext).not.toContain(key)
    const firstStop = invoke(yltpRelayChannels.stop)
    await flush()
    helpers[0].exit()
    await firstStop
    await flush()

    storage.get.mockResolvedValue(ciphertext)
    const second = invoke(yltpRelayChannels.start, target())
    await ready(1)
    await expect(second).resolves.toMatchObject({ active: true, role: 'client', keySaved: true })
    expect(JSON.parse(Buffer.concat(helpers[1].input).toString()).key).toBe(key)
  })

  it('skips persistence on Linux basic_text but still runs with a session key', async () => {
    safeStorage.getSelectedStorageBackend.mockReturnValue('basic_text')
    const pending = invoke(yltpRelayChannels.start, target({ key: 'test-key' }))
    await ready()
    await expect(pending).resolves.toMatchObject({
      active: true,
      keySaved: false,
      keyStorageAvailable: false,
    })
    expect(storage.put).not.toHaveBeenCalled()
    expect(JSON.parse(Buffer.concat(helpers[0].input).toString()).key).toBe('test-key')
  })

  it('starts a server helper and rejects switching roles until stopped', async () => {
    const serverStart = invoke(yltpRelayChannels.start, {
      role: 'server',
      key: 'server-key',
      listen: ':39565',
      target: '127.0.0.1:25565',
    })
    await ready(0, { type: 'ready', role: 'server', address: '0.0.0.0:39565' })
    await expect(serverStart).resolves.toMatchObject({
      active: true,
      role: 'server',
      endpoint: '0.0.0.0:39565',
    })
    await expect(invoke(yltpRelayChannels.start, target({ key: 'client-key' }))).rejects.toThrow(
      'Stop the active YLTP line',
    )
  })

  it('stops the helper by closing its parent stdin and waits for process exit', async () => {
    const pending = invoke(yltpRelayChannels.start, target({ key: 'stop-test-key' }))
    await ready()
    await pending
    const stopped = invoke(yltpRelayChannels.stop)
    await flush()
    expect(helpers[0].stdin.writableEnded).toBe(true)
    helpers[0].exit()
    await stopped
    await expect(invoke(yltpRelayChannels.status)).resolves.toEqual({
      active: false,
      connecting: false,
      keyStorageAvailable: true,
    })
  })
})
