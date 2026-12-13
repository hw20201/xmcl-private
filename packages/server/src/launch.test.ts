import { launchServer, Version } from '@xmcl/core'
import { spawn, type ChildProcess } from 'child_process'
import { randomUUID } from 'crypto'
import { once } from 'events'
import { appendFile, mkdir, mkdtemp, readFile, realpath, rename, rm, writeFile } from 'fs/promises'
import { tmpdir } from 'os'
import { delimiter, join } from 'path'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { createServerContext } from './context'
import { followServerLog, getServerStatus, resolveServerJvmArguments, startServer, stopServer } from './launch'
import { inspectServerProcess, serverProcessMarker } from './process'

vi.mock('@xmcl/core', async (load) => {
  const actual = await load<typeof import('@xmcl/core')>()
  return { ...actual, launchServer: vi.fn(), Version: { ...actual.Version, parseServer: vi.fn() } }
})

const directories: string[] = []
const children: ChildProcess[] = []

async function context() {
  const directory = await mkdtemp(join(tmpdir(), 'xmcl-server-launch-'))
  directories.push(directory)
  const ctx = createServerContext(directory)
  ctx.log = vi.fn()
  ctx.warn = vi.fn()
  await mkdir(join(ctx.serverDir, 'logs'), { recursive: true })
  await writeFile(join(ctx.serverDir, 'eula.txt'), 'eula=true\n')
  return ctx
}

async function trackedChild(token: string) {
  const child = spawn(process.execPath, ['-e', 'setInterval(() => {}, 1000)', '--', serverProcessMarker(token)], { stdio: 'ignore' })
  children.push(child)
  await once(child, 'spawn')
  return child
}

afterEach(async () => {
  vi.restoreAllMocks()
  vi.useRealTimers()
  await Promise.all(children.splice(0).map(async (child) => {
    if (child.exitCode !== null || child.signalCode !== null) return
    const exited = once(child, 'exit')
    child.kill()
    await exited
  }))
  for (const directory of directories.splice(0)) {
    if (await realpath(directory) !== directory) throw new Error('Unexpected test directory')
    await rm(directory, { recursive: true, force: true })
  }
})

describe('tracked server lifecycle', () => {
  it.each([false, true])('refuses to signal a foreign live PID even with force=%s', async (force) => {
    const ctx = await context()
    await ctx.writeState({ pid: process.pid, processToken: randomUUID() })
    const kill = vi.spyOn(process, 'kill')
    await expect(stopServer(ctx, { force })).rejects.toThrow('cannot verify server ownership')
    expect(kill.mock.calls.every(([, signal]) => signal === 0)).toBe(true)
    expect((await ctx.readState()).pid).toBe(process.pid)
    expect(await getServerStatus(ctx)).toMatchObject({ running: false, processState: 'unverified', pid: null })
  })

  it('refuses legacy live PIDs and prevents a second launch until inspected', async () => {
    const ctx = await context()
    await ctx.writeState({ pid: process.pid })
    await expect(stopServer(ctx, {})).rejects.toThrow('cannot verify server ownership')
    await expect(startServer(ctx, {})).rejects.toThrow('inspect it manually')
    expect(await getServerStatus(ctx)).toMatchObject({ running: false, processState: 'unverified' })
  })

  it('tracks and stops only a matching child and clears all process metadata', async () => {
    const ctx = await context()
    const token = randomUUID()
    const child = await trackedChild(token)
    await ctx.writeState({ version: 'fixture', pid: child.pid, processToken: token, startedAt: Date.now() })
    expect(await getServerStatus(ctx)).toMatchObject({ running: true, processState: 'running', pid: child.pid })
    await stopServer(ctx, {})
    expect(await ctx.readState()).toEqual({ version: 'fixture' })
    expect(child.exitCode !== null || child.signalCode !== null).toBe(true)
  })

  it('launches with a fresh JVM marker and persists it for detached control', async () => {
    const ctx = await context()
    await ctx.writeState({ version: 'fixture' })
    vi.mocked(Version.parseServer).mockResolvedValue({
      mainClass: 'Fixture', libraries: [], minecraftVersion: 'fixture', arguments: { jvm: [], game: [] },
    } as any)
    let launchOptions: any
    vi.mocked(launchServer).mockImplementationOnce(async (options) => {
      launchOptions = options
      const child = spawn(process.execPath, ['-e', 'setInterval(() => {}, 1000)', '--', ...options.extraJVMArgs!], { stdio: 'ignore' })
      children.push(child)
      return child
    })
    await startServer(ctx, { detach: true })
    const state = await ctx.readState()
    expect(launchOptions.extraJVMArgs).toContain(serverProcessMarker(state.processToken!))
    expect(await inspectServerProcess(state)).toBe('running')
    await stopServer(ctx, {})
  })

  it('reports failed Java spawn without persisting a running PID', async () => {
    const ctx = await context()
    await ctx.writeState({ version: 'fixture' })
    vi.mocked(Version.parseServer).mockResolvedValue({
      mainClass: 'Fixture', libraries: [], minecraftVersion: 'fixture', arguments: { jvm: [], game: [] },
    } as any)
    vi.mocked(launchServer).mockImplementationOnce(async () => spawn(join(ctx.root, 'missing-java'), [], { stdio: 'ignore' }))
    await expect(startServer(ctx, { detach: true })).rejects.toMatchObject({ code: 'ENOENT' })
    expect(await ctx.readState()).toEqual({ version: 'fixture' })
  })
})

describe('followServerLog', () => {
  it('follows Unicode, partial UTF-8, truncation and same-sized rename rotation without duplicate output', async () => {
    const ctx = await context()
    const log = join(ctx.serverDir, 'logs/latest.log')
    await writeFile(log, '中文\n')
    vi.useFakeTimers({ toFake: ['setTimeout'] })
    let output = ''
    const write = vi.spyOn(process.stdout, 'write').mockImplementation(((text: string) => {
      output += text
      return true
    }) as any)
    const listeners = [process.listenerCount('SIGINT'), process.listenerCount('SIGTERM')]
    const following = followServerLog(ctx, 20)
    try {
      await vi.waitFor(() => expect(output).toBe('中文\n'))
      await appendFile(log, '新日志😀\n')
      await vi.advanceTimersByTimeAsync(500)
      await vi.waitFor(() => expect(output).toBe('中文\n新日志😀\n'))
      const multibyte = Buffer.from('跨块🙂\n')
      await appendFile(log, multibyte.subarray(0, 1))
      await vi.advanceTimersByTimeAsync(500)
      // Only the first byte is present, so no replacement character is emitted.
      await vi.waitFor(() => expect(write).toHaveBeenCalledTimes(2))
      await appendFile(log, multibyte.subarray(1))
      await vi.advanceTimersByTimeAsync(500)
      await vi.waitFor(() => expect(output).toContain('跨块🙂\n'))
      await writeFile(log, '截断\n')
      await vi.advanceTimersByTimeAsync(500)
      await vi.waitFor(() => expect(output).toContain('截断\n'))
      await rename(log, `${log}.1`)
      await vi.advanceTimersByTimeAsync(500)
      await writeFile(log, '轮转\n') // Same byte size: inode identity detects replacement.
      await vi.advanceTimersByTimeAsync(500)
      await vi.waitFor(() => expect(output).toBe('中文\n新日志😀\n跨块🙂\n截断\n轮转\n'))
    } finally {
      process.emit('SIGINT')
      await vi.advanceTimersByTimeAsync(500)
      await following
      write.mockRestore()
    }
    expect([process.listenerCount('SIGINT'), process.listenerCount('SIGTERM')]).toEqual(listeners)
    expect(await readFile(log, 'utf8')).toBe('轮转\n')
  })
})

const root = join(tmpdir(), 'xmcl-server-root')

describe('resolveServerJvmArguments', () => {
  it('rebases Forge module paths, libraryDirectory and legacyClassPath onto the instance root', () => {
    const jvm = [
      '-p',
      `libraries/a.jar${delimiter}libraries/b.jar`,
      '--add-modules',
      'ALL-MODULE-PATH',
      '-DlibraryDirectory=libraries',
      `-DlegacyClassPath=libraries/c.jar${delimiter}libraries/d.jar`,
      '-DignoreList=bootstraplauncher,securejarhandler',
    ]
    expect(resolveServerJvmArguments(jvm, root)).toEqual([
      '-p',
      [join(root, 'libraries/a.jar'), join(root, 'libraries/b.jar')].join(delimiter),
      '--add-modules',
      'ALL-MODULE-PATH',
      `-DlibraryDirectory=${join(root, 'libraries')}`,
      `-DlegacyClassPath=${[join(root, 'libraries/c.jar'), join(root, 'libraries/d.jar')].join(delimiter)}`,
      '-DignoreList=bootstraplauncher,securejarhandler',
    ])
  })

  it('keeps absolute paths untouched and rewrites both module-path forms', () => {
    const modulePath = join(root, 'libraries/c.jar')
    const libraryDirectory = join(root, 'custom-libs')
    expect(
      resolveServerJvmArguments(
        ['--module-path', modulePath, `-DlibraryDirectory=${libraryDirectory}`],
        root,
      ),
    ).toEqual(['--module-path', modulePath, `-DlibraryDirectory=${libraryDirectory}`])
    expect(
      resolveServerJvmArguments(['--module-path=libraries/c.jar', '--upgrade-module-path=libraries/d.jar'], root),
    ).toEqual([
      `--module-path=${join(root, 'libraries/c.jar')}`,
      `--upgrade-module-path=${join(root, 'libraries/d.jar')}`,
    ])
  })

  it('leaves unrelated JVM arguments untouched', () => {
    const jvm = [
      '-Xmx2G',
      '--add-opens',
      'java.base/java.util.jar=cpw.mods.securejarhandler',
      '-DmergeModules=jna-5.8.0.jar',
    ]
    expect(resolveServerJvmArguments(jvm, root)).toEqual(jvm)
  })
})
