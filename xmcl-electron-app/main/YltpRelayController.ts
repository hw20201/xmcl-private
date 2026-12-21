import { spawn, type ChildProcess } from 'child_process'
import { isIP } from 'net'
import { existsSync } from 'fs'
import { join } from 'path'
import { app, safeStorage, type IpcMain, type WebContents } from 'electron'
import type { SecretStorage } from '@xmcl/runtime/app'
import {
  yltpRelayChannels,
  type YltpRelayStatus,
  type YltpRelayTarget,
  type YltpRole,
} from '../yltpRelay'

const STARTUP_TIMEOUT_MS = 20_000
const STOP_TIMEOUT_MS = 2_000
const MAX_OUTPUT_LINE = 64 * 1024
const KEY_SERVICE = 'xmcl-yltp'
const KEY_ACCOUNT = 'shared-psk-v1'
const ENCRYPTED_KEY_PREFIX = 'safe-storage-v1:'
const HOST_LABEL = /^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$/

interface HelperEvent {
  type: 'ready' | 'tunnel_opened' | 'tunnel_error' | 'tunnel_closed' | 'error' | 'stopped'
  role?: YltpRole
  version?: string
  port?: number
  address?: string
  message?: string
}

interface NormalizedTarget {
  role: YltpRole
  serverHost?: string
  serverPort?: number
  localPort?: number
  portStart?: number
  portEnd?: number
  upMbps?: number
  listen?: string
  target?: string
}

interface ActiveYltp {
  child: ChildProcess
  target: NormalizedTarget
  ready: boolean
  tunnelActive: boolean
  settled: boolean
  keySaved: boolean
  output: string
  timer: NodeJS.Timeout
  readyPromise: Promise<YltpRelayStatus>
  resolveReady: (status: YltpRelayStatus) => void
  rejectReady: (error: Error) => void
  localPort?: number
  address?: string
}

export class YltpRelayController {
  private readonly owners = new Map<number, WebContents>()
  private active: ActiveYltp | undefined
  private stopping: Promise<void> | undefined
  private lastError: string | undefined
  private keyStorageAvailable: boolean | undefined
  private generation = 0
  private disposed = false

  constructor(
    private readonly ipc: IpcMain,
    private readonly storage: SecretStorage,
  ) {
    ipc.handle(yltpRelayChannels.start, async ({ sender }, target: YltpRelayTarget) => {
      this.assertOwner(sender.id)
      return this.start(target)
    })
    ipc.handle(yltpRelayChannels.stop, async ({ sender }) => {
      this.assertOwner(sender.id)
      await this.stop()
    })
    ipc.handle(yltpRelayChannels.status, ({ sender }) => {
      this.assertOwner(sender.id)
      return this.getStatus()
    })
    ipc.handle(yltpRelayChannels.forgetKey, async ({ sender }) => {
      this.assertOwner(sender.id)
      await this.storage.put(KEY_SERVICE, KEY_ACCOUNT, '')
    })
  }

  attach(sender: WebContents) {
    this.owners.set(sender.id, sender)
  }

  detach(senderId: number) {
    this.owners.delete(senderId)
  }

  async dispose() {
    this.disposed = true
    await this.stop()
    for (const id of this.owners.keys()) this.owners.delete(id)
  }

  /** A client proxy only serves the Minecraft process that launched with it. */
  async onGameExit() {
    if (this.active?.target.role === 'client') await this.stop()
  }

  private assertOwner(senderId: number) {
    if (!this.owners.has(senderId)) throw new Error('yltp_relay_forbidden')
  }

  private getStatus(): YltpRelayStatus {
    const active = this.active
    const error = this.lastError ? { error: this.lastError } : {}
    if (!active) {
      return { active: false, connecting: false, keyStorageAvailable: this.canPersistKey(), ...error }
    }
    return {
      active: true,
      connecting: !active.ready,
      role: active.target.role,
      ...(active.target.role === 'client'
        ? {
            endpoint: `${active.target.serverHost}:${active.target.serverPort}`,
            localPort: active.localPort,
            tunnelActive: active.tunnelActive,
          }
        : { endpoint: active.address }),
      keySaved: active.keySaved,
      keyStorageAvailable: this.canPersistKey(),
      ...error,
    }
  }

  private broadcast(payload: YltpRelayStatus) {
    for (const [id, sender] of this.owners) {
      if (sender.isDestroyed()) {
        this.owners.delete(id)
        continue
      }
      try {
        sender.send(yltpRelayChannels.state, payload)
      } catch {
        // A launcher window can close between isDestroyed() and send().
      }
    }
  }

  private async start(target: YltpRelayTarget): Promise<YltpRelayStatus> {
    const normalized = this.normalizeTarget(target)
    let secret = typeof target?.key === 'string' ? target.key.trim() : ''
    if (target && Object.prototype.hasOwnProperty.call(target, 'key')) target.key = ''
    if (secret.length > 4096 || secret.includes('\0'))
      throw new Error('Enter a valid YLTP shared key.')

    const generation = this.generation
    this.assertCanStart(generation)
    if (this.stopping) await this.stopping
    this.assertCanStart(generation)
    const existing = this.active
    if (existing) {
      if (!this.sameTarget(existing.target, normalized)) {
        secret = ''
        throw new Error('Stop the active YLTP line before changing role or endpoint.')
      }
      secret = ''
      this.lastError = undefined
      this.broadcast(this.getStatus())
      return existing.ready ? this.getStatus() : existing.readyPromise
    }

    let keySaved = false
    if (!secret) {
      const encrypted = await this.storage.get(KEY_SERVICE, KEY_ACCOUNT).catch(() => undefined)
      if (encrypted) {
        try {
          secret = this.decryptSecret(encrypted)
          keySaved = true
        } catch {
          // A key saved on another OS account or an upgraded backend cannot be
          // read here. Drop it so the next input becomes the saved key.
          await this.storage.put(KEY_SERVICE, KEY_ACCOUNT, '').catch(() => undefined)
        }
      }
    }
    if (!secret) throw new Error('Enter the YLTP shared key to start this line.')
    if (target.rememberKey !== false && this.canPersistKey()) {
      try {
        await this.storage.put(KEY_SERVICE, KEY_ACCOUNT, this.encryptSecret(secret))
        keySaved = true
      } catch {
        keySaved = false
      }
    }

    const executable = this.getExecutablePath()
    if (!existsSync(executable)) {
      secret = ''
      throw new Error(
        `This XMCL package does not include the YLTP helper for ${process.platform}-${process.arch}.`,
      )
    }

    let resolveReady!: (status: YltpRelayStatus) => void
    let rejectReady!: (error: Error) => void
    const readyPromise = new Promise<YltpRelayStatus>((resolve, reject) => {
      resolveReady = resolve
      rejectReady = reject
    })
    // A rejected start may be cancelled without a renderer awaiting the promise.
    void readyPromise.catch(() => undefined)

    let child: ChildProcess
    try {
      child = spawn(executable, ['-launcher-helper'], {
        windowsHide: true,
        stdio: ['pipe', 'pipe', 'pipe'],
      })
    } catch (error) {
      secret = ''
      throw new Error(
        `Could not start YLTP helper: ${error instanceof Error ? error.message : 'spawn failed'}`,
      )
    }
    const active: ActiveYltp = {
      child,
      target: normalized,
      ready: false,
      tunnelActive: false,
      settled: false,
      keySaved,
      output: '',
      readyPromise,
      resolveReady,
      rejectReady,
      timer: setTimeout(
        () => this.fail(active, new Error('YLTP helper did not become ready in time.')),
        STARTUP_TIMEOUT_MS,
      ),
    }
    this.active = active
    this.lastError = undefined
    this.broadcast(this.getStatus())

    child.stdout?.setEncoding('utf8')
    child.stdout?.on('data', (chunk: string) => this.readOutput(active, chunk))
    child.stderr?.on('data', () => {
      // Never forward helper diagnostics to renderer or logs; the secret may be nearby.
    })
    child.stdin?.on('error', () =>
      this.fail(active, new Error('Could not send the YLTP start request.')),
    )
    child.once('error', () => this.fail(active, new Error('Could not start the YLTP helper.')))
    child.once('exit', (code, signal) => {
      if (this.active !== active) return
      const detail = code === null ? `signal ${signal ?? 'unknown'}` : `exit code ${code}`
      this.fail(active, new Error(`YLTP helper stopped unexpectedly (${detail}).`), false)
    })

    const control = { ...normalized, key: secret }
    secret = ''
    let inputLine = `${JSON.stringify(control)}\n`
    control.key = ''
    const input = Buffer.from(inputLine)
    inputLine = ''
    if (!child.stdin) {
      input.fill(0)
      this.fail(active, new Error('YLTP helper does not accept its control input.'))
      return readyPromise
    }
    child.stdin.write(input, () => input.fill(0))
    return readyPromise
  }

  private normalizeTarget(target: YltpRelayTarget): NormalizedTarget {
    if (!target || (target.role !== 'client' && target.role !== 'server'))
      throw new Error('Choose a YLTP client or server role.')
    if (target.role === 'client') {
      const serverHost =
        typeof target.serverHost === 'string'
          ? target.serverHost.trim()
          : 'k7m4q9.wuh30617.dpdns.org'
      const serverPort = target.serverPort ?? 39565
      const localPort = target.localPort ?? 25566
      const portStart = target.portStart ?? 39500
      const portEnd = target.portEnd ?? 39599
      const upMbps = target.upMbps ?? 4
      if (!this.validHost(serverHost)) throw new Error('Enter a valid YLTP server host.')
      if (
        ![serverPort, localPort, portStart, portEnd].every(
          (port) => Number.isInteger(port) && port >= 1 && port <= 65535,
        )
      ) {
        throw new Error('Enter valid YLTP client ports.')
      }
      if (portStart > portEnd) throw new Error('The YLTP UDP port range is invalid.')
      if (!Number.isFinite(upMbps) || upMbps <= 0 || upMbps > 1000)
        throw new Error('Enter a valid YLTP uplink limit.')
      return { role: 'client', serverHost, serverPort, localPort, portStart, portEnd, upMbps }
    }

    const listen = typeof target.listen === 'string' ? target.listen.trim() : ':39565'
    const destination = typeof target.target === 'string' ? target.target.trim() : '127.0.0.1:25565'
    if (
      !listen ||
      listen.length > 128 ||
      /\s/u.test(listen) ||
      listen.includes('/') ||
      listen.includes('\\') ||
      listen.includes('\0')
    ) {
      throw new Error('Enter a valid YLTP UDP listen address.')
    }
    const [host, portText] = this.splitHostPort(destination)
    const port = Number(portText)
    if (!host || !Number.isInteger(port) || port < 1 || port > 65535 || !this.validHost(host)) {
      throw new Error('Enter a valid Minecraft TCP target host and port.')
    }
    return { role: 'server', listen, target: destination }
  }

  private splitHostPort(value: string) {
    if (value.startsWith('[')) {
      const end = value.indexOf(']')
      if (end < 0 || value[end + 1] !== ':') return ['', '']
      return [value.slice(1, end), value.slice(end + 2)]
    }
    const index = value.lastIndexOf(':')
    if (index <= 0) return ['', '']
    return [value.slice(0, index), value.slice(index + 1)]
  }

  private sameTarget(left: NormalizedTarget, right: NormalizedTarget) {
    return JSON.stringify(left) === JSON.stringify(right)
  }

  private assertCanStart(generation: number) {
    if (this.disposed || generation !== this.generation)
      throw new Error('YLTP connection was stopped.')
  }

  private readOutput(active: ActiveYltp, chunk: string) {
    if (this.active !== active) return
    active.output += chunk
    let lineEnd = active.output.indexOf('\n')
    while (lineEnd >= 0) {
      if (lineEnd > MAX_OUTPUT_LINE) {
        this.fail(active, new Error('YLTP helper returned an oversized event.'))
        return
      }
      const line = active.output.slice(0, lineEnd).trim()
      active.output = active.output.slice(lineEnd + 1)
      if (line) this.handleEvent(active, line)
      if (this.active !== active) return
      lineEnd = active.output.indexOf('\n')
    }
    if (active.output.length > MAX_OUTPUT_LINE)
      this.fail(active, new Error('YLTP helper returned an oversized event.'))
  }

  private handleEvent(active: ActiveYltp, line: string) {
    let event: HelperEvent
    try {
      const value: unknown = JSON.parse(line)
      if (!value || typeof value !== 'object' || Array.isArray(value)) return
      event = value as HelperEvent
    } catch {
      return
    }
    if (this.active !== active) return
    if (event.type === 'ready') {
      if (event.role !== active.target.role) {
        this.fail(active, new Error('YLTP helper returned the wrong role.'))
        return
      }
      if (active.target.role === 'client') {
        if (!Number.isInteger(event.port) || (event.port ?? 0) < 1 || (event.port ?? 0) > 65535) {
          this.fail(active, new Error('YLTP helper returned an invalid local port.'))
          return
        }
        active.localPort = event.port
      } else {
        if (typeof event.address !== 'string' || event.address.length > 128) {
          this.fail(active, new Error('YLTP helper returned an invalid UDP address.'))
          return
        }
        active.address = event.address
      }
      active.ready = true
      clearTimeout(active.timer)
      const status = this.getStatus()
      this.broadcast(status)
      if (!active.settled) {
        active.settled = true
        active.resolveReady(status)
      }
      return
    }
    if (event.type === 'tunnel_opened' && active.target.role === 'client') {
      active.tunnelActive = true
      this.lastError = undefined
      this.broadcast(this.getStatus())
      return
    }
    if (event.type === 'tunnel_closed' && active.target.role === 'client') {
      active.tunnelActive = false
      this.broadcast(this.getStatus())
      return
    }
    if (event.type === 'tunnel_error' && active.target.role === 'client') {
      this.lastError = this.cleanMessage(event.message) || 'YLTP could not open the remote tunnel.'
      this.broadcast(this.getStatus())
      return
    }
    if (event.type === 'error') {
      this.fail(
        active,
        new Error(this.cleanMessage(event.message) || 'YLTP helper failed to start.'),
      )
    }
  }

  private cleanMessage(message: unknown) {
    if (typeof message !== 'string') return ''
    let clean = ''
    for (const character of message) {
      const code = character.codePointAt(0) ?? 0
      clean += code < 0x20 || code === 0x7f ? ' ' : character
      if (clean.length >= 1024) break
    }
    return clean
  }

  private fail(active: ActiveYltp, error: Error, terminate = true) {
    if (this.active !== active) return
    this.generation++
    this.active = undefined
    this.lastError = error.message
    clearTimeout(active.timer)
    if (!active.settled) {
      active.settled = true
      active.rejectReady(error)
    }
    this.broadcast(this.getStatus())
    if (terminate) void this.terminate(active)
  }

  private terminate(active: ActiveYltp): Promise<void> {
    const child = active.child
    if (child.exitCode !== null || child.signalCode !== null || !child.pid) return Promise.resolve()
    const stopping = new Promise<void>((resolve) => {
      const timer = setTimeout(() => child.kill('SIGKILL'), STOP_TIMEOUT_MS)
      timer.unref()
      child.once('exit', () => {
        clearTimeout(timer)
        resolve()
      })
    })
    this.stopping = stopping
    void stopping.then(() => {
      if (this.stopping === stopping) this.stopping = undefined
    })
    child.stdin?.end()
    return stopping
  }

  private async stop() {
    const generation = ++this.generation
    const active = this.active
    this.active = undefined
    this.lastError = undefined
    if (active) {
      clearTimeout(active.timer)
      if (!active.settled) {
        active.settled = true
        active.rejectReady(new Error('YLTP connection was stopped.'))
      }
      await this.terminate(active)
    } else if (this.stopping) {
      await this.stopping
    }
    if (generation === this.generation) this.broadcast(this.getStatus())
  }

  private canPersistKey() {
    if (this.keyStorageAvailable === undefined) {
      try {
        this.requireSecureStorage()
        this.keyStorageAvailable = true
      } catch {
        this.keyStorageAvailable = false
      }
    }
    return this.keyStorageAvailable
  }

  private requireSecureStorage() {
    try {
      if (!safeStorage.isEncryptionAvailable()) throw new Error('unavailable')
      if (process.platform === 'linux') {
        const backend =
          typeof safeStorage.getSelectedStorageBackend === 'function'
            ? safeStorage.getSelectedStorageBackend()
            : 'unknown'
        if (backend === 'basic_text' || backend === 'unknown') throw new Error('weak Linux backend')
      }
      const probe = 'xmcl-yltp-safe-storage-probe'
      if (safeStorage.decryptString(safeStorage.encryptString(probe)) !== probe)
        throw new Error('round trip failed')
    } catch {
      throw new Error(
        'OS secure storage is unavailable; the YLTP key can only be used for this session and cannot be saved.',
      )
    }
  }

  private encryptSecret(secret: string) {
    this.requireSecureStorage()
    try {
      const encrypted = safeStorage.encryptString(secret)
      if (safeStorage.decryptString(encrypted) !== secret) throw new Error('round trip failed')
      return ENCRYPTED_KEY_PREFIX + encrypted.toString('base64')
    } catch {
      throw new Error('Could not encrypt the YLTP key with OS secure storage.')
    }
  }

  private decryptSecret(value: string) {
    this.requireSecureStorage()
    if (!value.startsWith(ENCRYPTED_KEY_PREFIX))
      throw new Error('Unsupported encrypted key format.')
    const encoded = value.slice(ENCRYPTED_KEY_PREFIX.length)
    const encrypted = Buffer.from(encoded, 'base64')
    if (!encrypted.length || encrypted.toString('base64') !== encoded)
      throw new Error('Invalid encrypted key.')
    const secret = safeStorage.decryptString(encrypted)
    if (!secret || secret.length > 4096 || secret.includes('\0'))
      throw new Error('Invalid decrypted key.')
    return secret
  }

  private getExecutablePath() {
    const suffix = process.platform === 'win32' ? '.exe' : ''
    const fileName = `xmcl-yltp${suffix}`
    const target = `${process.platform}-${process.arch}`
    return app.isPackaged
      ? join(process.resourcesPath, 'yltp', target, fileName)
      : join(__dirname, '../build/yltp', target, fileName)
  }

  private validHost(host: string) {
    if (
      !host ||
      host.length > 253 ||
      /\s/u.test(host) ||
      host.includes('/') ||
      host.includes('\\') ||
      host.includes('\0')
    )
      return false
    if (isIP(host)) return true
    const domain = host.endsWith('.') ? host.slice(0, -1) : host
    return domain.length > 0 && domain.split('.').every((label) => HOST_LABEL.test(label))
  }
}
