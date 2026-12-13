import { execFile } from 'child_process'
import { readFile } from 'fs/promises'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { inspectServerProcess, isProcessAlive } from './process'

vi.mock('fs/promises', () => ({ readFile: vi.fn() }))
vi.mock('child_process', () => ({ execFile: vi.fn() }))

const token = 'a0fa2660-b2b2-48ad-b2c3-308cae604b13'
const marker = `-Dxmcl.server.processToken=${token}`
const state = { pid: 12345, processToken: token }
const kill = vi.fn()

beforeEach(() => {
  vi.stubGlobal('process', { ...process, platform: 'linux', kill })
  kill.mockReset().mockReturnValue(true)
  vi.mocked(readFile).mockReset()
  vi.mocked(execFile).mockReset()
})

afterEach(() => vi.unstubAllGlobals())

describe('tracked server process ownership', () => {
  it('rejects process-group and malformed PIDs before probing or signaling', async () => {
    for (const pid of [0, -1, 1.5, NaN, Infinity, Number.MAX_SAFE_INTEGER + 1]) {
      expect(isProcessAlive(pid)).toBe(false)
      expect(await inspectServerProcess({ ...state, pid })).toBe('unverified')
    }
    expect(kill).not.toHaveBeenCalled()
  })

  it('treats legacy state and a reused live PID as unverified', async () => {
    expect(await inspectServerProcess({ pid: state.pid })).toBe('unverified')
    vi.mocked(readFile).mockResolvedValueOnce('12345 (java) S').mockResolvedValueOnce('node\0other-task.js\0')
    expect(await inspectServerProcess(state)).toBe('unverified')
    expect(kill.mock.calls.every(([, signal]) => signal === 0)).toBe(true)
  })

  it('matches only a complete JVM marker argument on Linux', async () => {
    for (const argument of [marker, `${marker}-other`, `prefix${marker}`]) {
      vi.mocked(readFile).mockResolvedValueOnce('12345 (java with ) in name) S')
        .mockResolvedValueOnce(`java\0${argument}\0-cp\0server.jar\0Main\0`)
      expect(await inspectServerProcess(state)).toBe(argument === marker ? 'running' : 'unverified')
    }
  })

  it('recognizes exited and zombie processes without treating permission failures as stopped', async () => {
    kill.mockImplementationOnce(() => { throw Object.assign(new Error(), { code: 'ESRCH' }) })
    expect(await inspectServerProcess(state)).toBe('stopped')
    vi.mocked(readFile).mockResolvedValueOnce('12345 (java) Z')
    expect(await inspectServerProcess(state)).toBe('stopped')
    kill.mockImplementation(() => { throw Object.assign(new Error(), { code: 'EPERM' }) })
    vi.mocked(readFile).mockRejectedValue(Object.assign(new Error(), { code: 'EACCES' }))
    expect(await inspectServerProcess(state)).toBe('unverified')
  })

  it.each(['win32', 'darwin'])('checks complete command-line tokens on %s', async (platform) => {
    vi.stubGlobal('process', { ...process, platform })
    for (const argument of [marker, `${marker}-other`, `prefix${marker}`]) {
      vi.mocked(execFile).mockImplementationOnce((...args: any[]) => {
        args[args.length - 1](null, { stdout: `java "${argument}" -cp server.jar Main\n` })
        return {} as any
      })
      expect(await inspectServerProcess(state)).toBe(argument === marker ? 'running' : 'unverified')
    }
    expect(vi.mocked(execFile).mock.calls[0][0]).toBe(platform === 'win32' ? 'powershell.exe' : 'ps')
  })

  it('fails closed when the native command-line query is unavailable', async () => {
    vi.stubGlobal('process', { ...process, platform: 'win32' })
    vi.mocked(execFile).mockImplementationOnce((...args: any[]) => {
      args[args.length - 1](new Error('probe unavailable'))
      return {} as any
    })
    expect(await inspectServerProcess(state)).toBe('unverified')
  })
})
