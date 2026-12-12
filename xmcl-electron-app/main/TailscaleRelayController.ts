import { spawn, type ChildProcess } from 'child_process'
import { isIP } from 'net'
import { ensureDir, remove } from 'fs-extra'
import { existsSync } from 'fs'
import { join } from 'path'
import { app, shell, type IpcMain, type WebContents } from 'electron'
import { tailscaleRelayChannels, type TailscaleRelayStatus, type TailscaleRelayTarget } from '../tailscaleRelay'

const STARTUP_TIMEOUT_MS = 5 * 60 * 1000
const STOP_TIMEOUT_MS = 2_000
const MAX_OUTPUT_LINE = 64 * 1024
const HOST_LABEL = /^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$/

interface RelayEvent {
  type: 'auth_required' | 'ready' | 'error' | 'connection_error' | 'connection_opened'
  url?: string
  message?: string
  port?: number
}

interface ActiveRelay {
  child: ChildProcess
  host: string
  port: number
  localPort?: number
  ready: boolean
  settled: boolean
  authKeyProvided: boolean
  authOpened: boolean
  authUrl?: string
  output: string
  timer: NodeJS.Timeout
  readyPromise: Promise<TailscaleRelayStatus>
  resolveReady: (status: TailscaleRelayStatus) => void
  rejectReady: (error: Error) => void
}

export class TailscaleRelayController {
  private readonly owners = new Map<number, WebContents>()
  private active: ActiveRelay | undefined
  private stopping: Promise<void> | undefined
  private resetting: Promise<TailscaleRelayStatus> | undefined
  private lastError: string | undefined
  private generation = 0
  private disposed = false

  constructor(private readonly ipc: IpcMain, private readonly appDataPath: string) {
    ipc.handle(tailscaleRelayChannels.start, async ({ sender }, target: TailscaleRelayTarget) => {
      this.assertOwner(sender.id)
      return this.start(target)
    })
    ipc.handle(tailscaleRelayChannels.stop, async ({ sender }) => {
      this.assertOwner(sender.id)
      await this.stop()
    })
    ipc.handle(tailscaleRelayChannels.status, ({ sender }) => {
      this.assertOwner(sender.id)
      return this.getStatus()
    })
    ipc.handle(tailscaleRelayChannels.openAuth, async ({ sender }) => {
      this.assertOwner(sender.id)
      return this.openAuth()
    })
    ipc.handle(tailscaleRelayChannels.reset, async ({ sender }) => {
      this.assertOwner(sender.id)
      return this.reset()
    })
  }

  attach(sender: WebContents) {
    this.owners.set(sender.id, sender)
  }

  detach(senderId: number) {
    this.owners.delete(senderId)
  }

  dispose() {
    this.disposed = true
    return this.stop()
  }

  private assertOwner(senderId: number) {
    if (!this.owners.has(senderId)) throw new Error('tailscale_relay_forbidden')
  }

  private getStatus(): TailscaleRelayStatus {
    const active = this.active
    const error = this.lastError ? { error: this.lastError } : {}
    if (!active) return { active: false, connecting: false, ...error }
    return {
      active: true,
      connecting: !active.ready,
      host: active.host,
      port: active.port,
      localPort: active.localPort,
      ...(!active.ready && active.authUrl ? { authUrl: active.authUrl } : {}),
      ...error,
    }
  }

  private broadcast(channel: string, payload: unknown) {
    for (const [id, sender] of this.owners) {
      if (sender.isDestroyed()) {
        this.owners.delete(id)
        continue
      }
      try {
        sender.send(channel, payload)
      } catch {
        // A window can close between isDestroyed() and send().
      }
    }
  }

  private assertCanStart(generation: number) {
    if (this.disposed || generation !== this.generation) throw new Error('Private network connection was stopped.')
    if (this.resetting) throw new Error('Private network identity is being reset. Try connecting again when it finishes.')
  }

  private async start(target: TailscaleRelayTarget): Promise<TailscaleRelayStatus> {
    const host = typeof target?.host === 'string' ? target.host.trim() : ''
    const port = Number(target?.port)
    let authKey = typeof target?.authKey === 'string' ? target.authKey.trim() : ''
    if (target && Object.prototype.hasOwnProperty.call(target, 'authKey')) delete target.authKey
    if (authKey.length > 4096 || /\s/u.test(authKey) || authKey.includes(String.fromCharCode(0))) throw new Error('Enter a valid one-time Tailscale auth key.')
    if (!this.validHost(host)) throw new Error('Enter a valid Tailscale server host name or IP address.')
    if (!Number.isInteger(port) || port < 1 || port > 65535) throw new Error('Enter a valid Minecraft TCP port.')

    const generation = this.generation
    this.assertCanStart(generation)
    // tsnet must never have two processes opening the same persistent state.
    if (this.stopping) await this.stopping
    this.assertCanStart(generation)
    const existing = this.active
    if (existing) {
      if (authKey) throw new Error('Stop the active private line before using a one-time auth key.')
      if (existing.host !== host || existing.port !== port) {
        throw new Error('Stop the active private line before connecting to a different server.')
      }
      this.lastError = undefined
      this.broadcast(tailscaleRelayChannels.state, this.getStatus())
      return existing.ready ? this.getStatus() : existing.readyPromise
    }

    const executable = this.getExecutablePath()
    if (!existsSync(executable)) {
      throw new Error('This XMCL build does not include the Tailscale relay helper for this platform.')
    }

    const stateDirectory = join(this.appDataPath, 'tailscale-relay')
    await ensureDir(stateDirectory)
    this.assertCanStart(generation)
    const pending = this.active
    if (pending) {
      if (authKey) throw new Error('Stop the active private line before using a one-time auth key.')
      if (pending.host !== host || pending.port !== port) {
        throw new Error('Stop the active private line before connecting to a different server.')
      }
      return pending.ready ? this.getStatus() : pending.readyPromise
    }

    let resolveReady!: (status: TailscaleRelayStatus) => void
    let rejectReady!: (error: Error) => void
    const readyPromise = new Promise<TailscaleRelayStatus>((resolve, reject) => {
      resolveReady = resolve
      rejectReady = reject
    })
    const child = spawn(executable, [
      '--target-host', host,
      '--target-port', String(port),
      '--state-dir', stateDirectory,
      // The helper exits when this launcher closes stdin. A crashed or
      // force-killed launcher closes the pipe, so no orphan keeps the tsnet
      // state directory locked for the next connection.
      '--watch-parent',
      ...(authKey ? ['--auth-key-stdin'] : []),
    ], {
      windowsHide: true,
      stdio: ['pipe', 'pipe', 'pipe'],
    })
    const active: ActiveRelay = {
      child,
      host,
      port,
      ready: false,
      settled: false,
      authKeyProvided: Boolean(authKey),
      authOpened: false,
      output: '',
      readyPromise,
      resolveReady,
      rejectReady,
      timer: setTimeout(() => this.fail(active, new Error('Tailscale connection timed out. Complete sign-in and server sharing, then try again.')), STARTUP_TIMEOUT_MS),
    }
    this.lastError = undefined
    this.active = active
    this.broadcast(tailscaleRelayChannels.state, this.getStatus())

    child.stdout?.setEncoding('utf8')
    child.stdout?.on('data', (chunk: string) => this.readOutput(active, chunk))
    child.stderr?.setEncoding('utf8')
    child.stderr?.on('data', (chunk: string) => {
      if (active.authKeyProvided) console.warn('[XMCL Tailscale relay] Helper diagnostic suppressed during key enrollment.')
      else console.warn('[XMCL Tailscale relay]', chunk.trim())
    })
    child.stdin?.on('error', (error) => this.fail(active, new Error(`Could not send Tailscale auth key to relay: ${error.message}`)))
    if (authKey) {
      const keyBuffer = Buffer.from(`${authKey}\n`)
      authKey = ''
      if (!child.stdin) {
        keyBuffer.fill(0)
        this.fail(active, new Error('The Tailscale relay does not accept auth keys.'))
      } else {
        child.stdin.write(keyBuffer, () => keyBuffer.fill(0))
      }
    }
    child.once('error', (error) => this.fail(active, new Error(`Could not start Tailscale relay: ${error.message}`)))
    child.once('exit', (code, signal) => {
      if (this.active !== active) return
      const detail = code === null ? `signal ${signal ?? 'unknown'}` : `exit code ${code}`
      this.fail(active, new Error(`Tailscale relay stopped unexpectedly (${detail}).`), false)
    })
    return readyPromise
  }

  private readOutput(active: ActiveRelay, chunk: string) {
    if (this.active !== active) return
    active.output += chunk
    let lineEnd = active.output.indexOf('\n')
    while (lineEnd >= 0) {
      if (lineEnd > MAX_OUTPUT_LINE) {
        this.fail(active, new Error('Tailscale relay returned an oversized event.'))
        return
      }
      const line = active.output.slice(0, lineEnd).trim()
      active.output = active.output.slice(lineEnd + 1)
      if (line) this.handleEvent(active, line)
      if (this.active !== active) return
      lineEnd = active.output.indexOf('\n')
    }
    if (active.output.length > MAX_OUTPUT_LINE) this.fail(active, new Error('Tailscale relay returned an oversized event.'))
  }

  private handleEvent(active: ActiveRelay, line: string) {
    let message: RelayEvent
    try {
      const value: unknown = JSON.parse(line)
      if (!value || typeof value !== 'object' || Array.isArray(value)) return
      message = value as RelayEvent
    } catch {
      console.warn('[XMCL Tailscale relay] Ignored malformed helper output.')
      return
    }
    if (this.active !== active) return

    if (message.type === 'auth_required' && typeof message.url === 'string') {
      if (active.ready) return
      if (active.authKeyProvided) {
        this.fail(active, new Error('Tailscale could not enroll with the supplied one-time auth key.'))
        return
      }
      let url: URL
      try {
        url = new URL(message.url)
      } catch {
        this.fail(active, new Error('Tailscale returned an invalid sign-in link.'))
        return
      }
      if (url.protocol !== 'https:' || url.hostname !== 'login.tailscale.com' || url.port || url.username || url.password) {
        this.fail(active, new Error('Tailscale returned an untrusted sign-in link.'))
        return
      }
      active.authUrl = url.toString()
      this.broadcast(tailscaleRelayChannels.authRequired, active.authUrl)
      this.broadcast(tailscaleRelayChannels.state, this.getStatus())
      if (!active.authOpened) {
        active.authOpened = true
        void shell.openExternal(url.toString()).catch((error: unknown) => {
          console.warn('[XMCL Tailscale relay] Could not open sign-in page:', error)
        })
      }
      return
    }

    if (message.type === 'ready') {
      const localPort = message.port
      if (typeof localPort !== 'number' || !Number.isInteger(localPort) || localPort < 1 || localPort > 65535) {
        this.fail(active, new Error('Tailscale relay returned an invalid local port.'))
        return
      }
      active.localPort = localPort
      active.ready = true
      active.authUrl = undefined
      clearTimeout(active.timer)
      const status = this.getStatus()
      this.broadcast(tailscaleRelayChannels.state, status)
      if (!active.settled) {
        active.settled = true
        active.resolveReady(status)
      }
      return
    }

    if (message.type === 'connection_opened') {
      if (this.lastError !== undefined) {
        this.lastError = undefined
        this.broadcast(tailscaleRelayChannels.state, this.getStatus())
      }
    } else if (message.type === 'connection_error') {
      this.lastError = typeof message.message === 'string' && message.message ? message.message : 'Could not connect to the private server.'
      this.broadcast(tailscaleRelayChannels.state, this.getStatus())
    } else if (message.type === 'error') {
      this.fail(active, new Error(typeof message.message === 'string' && message.message ? message.message : 'Tailscale relay failed to start.'))
    }
  }

  private fail(active: ActiveRelay, error: Error, terminate = true) {
    if (this.active !== active) return
    this.generation++
    this.active = undefined
    active.authUrl = undefined
    this.lastError = error.message
    clearTimeout(active.timer)
    if (!active.settled) {
      active.settled = true
      active.rejectReady(error)
    }
    this.broadcast(tailscaleRelayChannels.state, this.getStatus())
    if (terminate) void this.terminate(active)
  }

  private terminate(active: ActiveRelay): Promise<void> {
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
    child.kill()
    return stopping
  }

  private async openAuth(): Promise<boolean> {
    const active = this.active
    const url = active?.ready ? undefined : active?.authUrl
    if (!url) return false
    try {
      await shell.openExternal(url)
      return true
    } catch (error) {
      console.warn('[XMCL Tailscale relay] Could not open sign-in page:', error)
      return false
    }
  }

  private reset(): Promise<TailscaleRelayStatus> {
    if (this.resetting) return this.resetting
    // Install the barrier before stopping, and share it until deletion finishes.
    const resetting = Promise.resolve().then(async () => {
      try {
        await this.stop()
        await remove(join(this.appDataPath, 'tailscale-relay'))
        return this.getStatus()
      } finally {
        this.resetting = undefined
      }
    })
    this.resetting = resetting
    return resetting
  }

  private async stop() {
    const generation = ++this.generation
    const active = this.active
    this.active = undefined
    this.lastError = undefined
    if (active) {
      active.authUrl = undefined
      clearTimeout(active.timer)
      if (!active.settled) {
        active.settled = true
        active.rejectReady(new Error('Private network connection was stopped.'))
      }
      await this.terminate(active)
    } else if (this.stopping) {
      await this.stopping
    }
    if (generation === this.generation) this.broadcast(tailscaleRelayChannels.state, this.getStatus())
  }

  private getExecutablePath() {
    const suffix = process.platform === 'win32' ? '.exe' : ''
    const fileName = `xmcl-tailscale-relay${suffix}`
    return app.isPackaged
      ? join(process.resourcesPath, 'tailscale-relay', fileName)
      : join(__dirname, '../build/tailscale-relay', `${process.platform}-${process.arch}`, fileName)
  }

  private validHost(host: string) {
    if (!host || host.length > 253 || /[\s/\\]/u.test(host) || host.includes('\0')) return false
    if (isIP(host) === 4) {
      const octets = host.split('.').map(Number)
      return octets[0] === 100 && octets[1] >= 64 && octets[1] <= 127
    }
    if (isIP(host) === 6) {
      const halves = host.toLowerCase().split('::')
      if (halves.length > 2) return false
      const left = halves[0] ? halves[0].split(':') : []
      const right = halves.length === 2 && halves[1] ? halves[1].split(':') : []
      if ([...left, ...right].some(part => !/^[\da-f]{1,4}$/u.test(part))) return false
      const missing = 8 - left.length - right.length
      if (halves.length === 1 ? missing !== 0 : missing < 1) return false
      const groups = [...left, ...Array(missing).fill('0'), ...right]
      return groups[0] === 'fd7a' && groups[1] === '115c' && groups[2] === 'a1e0'
    }
    const domain = host.endsWith('.') ? host.slice(0, -1) : host
    return domain.toLowerCase().endsWith('.ts.net') &&
      domain.length > 0 && domain.split('.').every(label => HOST_LABEL.test(label))
  }
}
