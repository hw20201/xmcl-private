import { MinecraftFolder, Version, launchServer, type ServerOptions } from '@xmcl/core'
import { randomUUID } from 'crypto'
import { once } from 'events'
import { closeSync, createWriteStream, openSync } from 'fs'
import { mkdir, open, readFile } from 'fs/promises'
import { delimiter, isAbsolute, join } from 'path'
import { StringDecoder } from 'string_decoder'
import type { ServerContext } from './context'
import { inspectServerProcess, serverProcessMarker } from './process'

export { isProcessAlive } from './process'

export interface StartOptions {
  java?: string
  minMemory?: number
  maxMemory?: number
  nogui?: boolean
  detach?: boolean
  vmOptions?: string[]
  mcOptions?: string[]
}

export interface StopOptions {
  force?: boolean
}

const sleep = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms))

/** JVM options whose next token is a (possibly list of) filesystem path(s). */
const MODULE_PATH_OPTIONS = new Set(['-p', '--module-path', '--upgrade-module-path'])

function rebasePath(value: string, root: string): string {
  return isAbsolute(value) ? value : join(root, value)
}

function rebasePathList(value: string, root: string, pathDelimiter: string): string {
  return value
    .split(pathDelimiter)
    .map((entry) => rebasePath(entry, root))
    .join(pathDelimiter)
}

/**
 * Rebase the relative paths of a server profile's JVM arguments onto the
 * instance root.
 *
 * Forge/NeoForge args files (`unix_args.txt` / `win_args.txt`) are written to
 * be launched from the Minecraft root, so they reference `libraries/...`
 * module paths, `-DlibraryDirectory=libraries` and `-DlegacyClassPath=...`
 * relatively. `xmcl-server` runs the game process from `<root>/server` (world,
 * configs, logs and mods live there), so the loader would otherwise look for
 * its libraries under `<root>/server/libraries` and fail to bootstrap.
 */
export function resolveServerJvmArguments(
  jvm: string[],
  root: string,
  pathDelimiter: string = delimiter,
): string[] {
  const resolved: string[] = []
  for (let i = 0; i < jvm.length; i++) {
    const arg = jvm[i]
    if (MODULE_PATH_OPTIONS.has(arg) && jvm[i + 1] !== undefined) {
      resolved.push(arg, rebasePathList(jvm[i + 1], root, pathDelimiter))
      i += 1
      continue
    }
    const libraryDirectory = /^-DlibraryDirectory=(.*)$/.exec(arg)
    if (libraryDirectory) {
      resolved.push(`-DlibraryDirectory=${rebasePath(libraryDirectory[1], root)}`)
      continue
    }
    const modulePath = /^(--module-path|--upgrade-module-path)=(.*)$/.exec(arg)
    if (modulePath) {
      resolved.push(`${modulePath[1]}=${rebasePathList(modulePath[2], root, pathDelimiter)}`)
      continue
    }
    const legacyClassPath = /^-DlegacyClassPath=(.*)$/.exec(arg)
    if (legacyClassPath) {
      resolved.push(
        `-DlegacyClassPath=${rebasePathList(legacyClassPath[1], root, pathDelimiter)}`,
      )
      continue
    }
    resolved.push(arg)
  }
  return resolved
}

export async function buildServerOptions(
  ctx: ServerContext,
  options: StartOptions,
): Promise<ServerOptions & { version: Awaited<ReturnType<typeof Version.parseServer>> }> {
  const state = await ctx.readState()
  if (!state.version) {
    throw new Error('No server version installed. Run `xmcl-server install <minecraft>` first.')
  }
  const version = await Version.parseServer(ctx.minecraft, state.version)
  const folder = ctx.minecraft

  return {
    version,
    javaPath: options.java ?? 'java',
    minMemory: options.minMemory,
    maxMemory: options.maxMemory,
    mainClass: version.mainClass,
    serverExectuableJarPath: version.jar ? folder.getLibraryByPath(version.jar) : undefined,
    classPath: [
      ...version.libraries.filter((library) => !library.isNative).map((library) => folder.getLibraryByPath(library.download.path)),
      folder.getVersionJar(version.minecraftVersion, 'server'),
    ],
    extraExecOption: {
      cwd: ctx.serverDir,
      env: { ...process.env },
    },
    extraJVMArgs: [...resolveServerJvmArguments(version.arguments.jvm, ctx.root), ...(options.vmOptions ?? [])],
    extraMCArgs: [...version.arguments.game, ...(options.mcOptions ?? [])],
    nogui: options.nogui,
  }
}

async function ensureServerReady(ctx: ServerContext) {
  await mkdir(ctx.serverDir, { recursive: true })
  await mkdir(join(ctx.serverDir, 'logs'), { recursive: true })
  const eula = await readFile(join(ctx.serverDir, 'eula.txt'), 'utf8').catch(() => '')
  if (!/^eula=true$/m.test(eula)) {
    throw new Error(
      'The Minecraft EULA is not accepted. Read https://aka.ms/MinecraftEULA and run `xmcl-server eula accept` to accept it.',
    )
  }
}

export async function startServer(ctx: ServerContext, options: StartOptions): Promise<void> {
  await ensureServerReady(ctx)
  const state = await ctx.readState()
  const tracked = await inspectServerProcess(state)
  if (tracked === 'running') {
    throw new Error(`A server process is already running (pid ${state.pid}).`)
  }
  if (tracked === 'unverified') {
    throw new Error(`Cannot verify ownership of recorded pid ${state.pid}; inspect it manually before starting another server.`)
  }
  const serverOptions = await buildServerOptions(ctx, options)
  const processToken = randomUUID()
  serverOptions.extraJVMArgs = [...(serverOptions.extraJVMArgs ?? []), serverProcessMarker(processToken)]
  const consoleLog = join(ctx.serverDir, 'logs', 'console.log')

  if (options.detach) {
    // Hand the log file to the child as stdio. Piping instead would keep the
    // parent's event loop alive and make `start --detach` hang forever.
    const fd = openSync(consoleLog, 'a')
    try {
      const child = await launchServer({
        ...serverOptions,
        extraExecOption: {
          ...serverOptions.extraExecOption,
          detached: true,
          stdio: ['ignore', fd, fd],
        },
      })
      await once(child, 'spawn')
      child.unref()
      await ctx.writeState({ pid: child.pid, processToken, startedAt: Date.now() })
      ctx.log(`server started in background (pid ${child.pid})`)
      ctx.log(`console log: ${consoleLog}`)
    } finally {
      closeSync(fd)
    }
    return
  }

  const child = await launchServer(serverOptions)
  const exited = new Promise<number | null>((resolve, reject) => {
    child.once('exit', resolve)
    child.once('error', reject)
  })
  // Observe rejection immediately, even if the launch fails before state is saved.
  void exited.catch(() => undefined)
  await once(child, 'spawn')
  await ctx.writeState({ pid: child.pid, processToken, startedAt: Date.now() })
  ctx.log(`server started (pid ${child.pid}); press Ctrl+C to stop`)
  const output = createWriteStream(consoleLog, { flags: 'a' })
  child.stdout?.on('data', (chunk: Buffer) => {
    process.stdout.write(chunk)
    output.write(chunk)
  })
  child.stderr?.on('data', (chunk: Buffer) => {
    process.stderr.write(chunk)
    output.write(chunk)
  })
  const stop = () => {
    if (child.exitCode === null) child.kill()
  }
  process.once('SIGINT', stop)
  process.once('SIGTERM', stop)
  const code = await exited
  process.removeListener('SIGINT', stop)
  process.removeListener('SIGTERM', stop)
  output.end()
  await ctx.writeState({ pid: undefined, processToken: undefined, startedAt: undefined })
  ctx.log(`server exited with code ${code ?? 'unknown'}`)
  if (code) process.exitCode = code
}

export async function stopServer(ctx: ServerContext, options: StopOptions): Promise<void> {
  const state = await ctx.readState()
  if (state.pid === undefined) {
    ctx.log('no running server process is recorded')
    return
  }
  const tracked = await inspectServerProcess(state)
  if (tracked === 'unverified') {
    throw new Error(`Refuse to stop pid ${state.pid}: cannot verify server ownership. Inspect the process manually; --force does not bypass this check.`)
  }
  if (tracked === 'stopped') {
    ctx.warn(`recorded pid ${state.pid} is not running; clearing state`)
    await ctx.writeState({ pid: undefined, processToken: undefined, startedAt: undefined })
    return
  }
  try {
    process.kill(state.pid, options.force ? 'SIGKILL' : 'SIGTERM')
  } catch (error: any) {
    if (error.code !== 'ESRCH') throw error
  }
  const deadline = Date.now() + (options.force ? 5_000 : 60_000)
  let remaining = await inspectServerProcess(state)
  // During exit, cmdline may disappear before the PID is reaped. Wait for a
  // confirmed exit without ever sending a second signal to an unverified PID.
  while (Date.now() < deadline && remaining !== 'stopped') {
    await sleep(500)
    remaining = await inspectServerProcess(state)
  }
  if (remaining === 'running') {
    throw new Error(`Server pid ${state.pid} did not exit yet; retry with --force`)
  }
  if (remaining === 'unverified') {
    throw new Error(`Cannot confirm that pid ${state.pid} exited; recorded state was kept for manual inspection.`)
  }
  await ctx.writeState({ pid: undefined, processToken: undefined, startedAt: undefined })
  ctx.log(`server ${state.pid} stopped`)
}

export async function getServerStatus(ctx: ServerContext) {
  const state = await ctx.readState()
  const processState = await inspectServerProcess(state)
  const running = processState === 'running'
  const uptime = running && state.startedAt ? Date.now() - state.startedAt : 0
  return {
    directory: ctx.root,
    serverDirectory: ctx.serverDir,
    version: state.version ?? null,
    running,
    processState,
    recordedPid: state.pid ?? null,
    pid: running ? state.pid : null,
    uptimeMs: uptime,
  }
}

export async function printServerStatus(ctx: ServerContext): Promise<void> {
  const status = await getServerStatus(ctx)
  const lines = [
    `directory:        ${status.directory}`,
    `server directory: ${status.serverDirectory}`,
    `version:          ${status.version ?? '(none installed)'}`,
    `running:          ${status.running ? `yes (pid ${status.pid})` : status.processState === 'unverified' ? `unknown (pid ${status.recordedPid}; ownership unverified)` : 'no'}`,
  ]
  if (status.running) {
    const seconds = Math.round(status.uptimeMs / 1000)
    lines.push(`uptime:           ${Math.floor(seconds / 3600)}h ${Math.floor((seconds % 3600) / 60)}m ${seconds % 60}s`)
  }
  console.log(lines.join('\n'))
}

export async function readServerLog(ctx: ServerContext, lines: number): Promise<string> {
  const candidates = [
    join(ctx.serverDir, 'logs', 'latest.log'),
    join(ctx.serverDir, 'logs', 'console.log'),
  ]
  for (const candidate of candidates) {
    const content = await readFile(candidate, 'utf8').catch(() => undefined)
    if (content) {
      return content.split('\n').slice(-lines).join('\n')
    }
  }
  return ''
}

export async function followServerLog(ctx: ServerContext, lines: number): Promise<void> {
  const target = join(ctx.serverDir, 'logs', 'latest.log')
  let file = await open(target, 'r').catch(() => {
    throw new Error(`No server log found at ${target}`)
  })
  let offset = 0
  let decoder = new StringDecoder('utf8')
  const buffer = Buffer.alloc(64 * 1024)
  let stopped = false
  const stop = () => { stopped = true }
  process.once('SIGINT', stop)
  process.once('SIGTERM', stop)
  try {
    const initial = await file.readFile()
    offset = initial.length
    process.stdout.write(decoder.write(initial).split('\n').slice(-lines).join('\n'))
    let identity = await file.stat()
    while (!stopped) {
      await sleep(500)
      if (stopped) break
      // Keep the old handle while the path is temporarily absent during rename.
      const next = await open(target, 'r').catch((error: NodeJS.ErrnoException) => {
        if (error.code === 'ENOENT') return undefined
        throw error
      })
      if (!next) continue
      const info = await next.stat().catch(async (error) => {
        await next.close()
        throw error
      })
      if (info.dev !== identity.dev || info.ino !== identity.ino) {
        await file.close()
        file = next
        offset = 0
        decoder = new StringDecoder('utf8')
      } else {
        await next.close()
        if (info.size < offset) {
          offset = 0
          decoder = new StringDecoder('utf8')
        }
      }
      identity = info
      // Read bounded byte ranges. The decoder retains partial UTF-8 characters
      // between polls; JavaScript string indices are never used as byte offsets.
      while (!stopped && offset < info.size) {
        const { bytesRead } = await file.read(buffer, 0, Math.min(buffer.length, info.size - offset), offset)
        if (bytesRead === 0) break
        offset += bytesRead
        const text = decoder.write(buffer.subarray(0, bytesRead))
        if (text) process.stdout.write(text)
      }
    }
  } finally {
    process.removeListener('SIGINT', stop)
    process.removeListener('SIGTERM', stop)
    await file.close()
  }
}

export { MinecraftFolder }
