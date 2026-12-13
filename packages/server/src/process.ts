import { execFile } from 'child_process'
import { readFile } from 'fs/promises'
import { promisify } from 'util'
import type { ServerState } from './context'

const exec = promisify(execFile)
const TOKEN_PATTERN = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i

export function serverProcessMarker(token: string): string {
  if (!TOKEN_PATTERN.test(token)) throw new Error('Invalid server process token')
  return `-Dxmcl.server.processToken=${token}`
}

/** Never let malformed persisted PIDs address a process group. */
export function isProcessAlive(pid: number): boolean {
  if (!Number.isSafeInteger(pid) || pid <= 0) return false
  try {
    process.kill(pid, 0)
    return true
  } catch (error: any) {
    return error.code === 'EPERM'
  }
}

export type TrackedProcessState = 'running' | 'stopped' | 'unverified'

/** A PID alone is not ownership: match the nonce passed to this JVM launch. */
export async function inspectServerProcess(state: ServerState): Promise<TrackedProcessState> {
  const { pid, processToken } = state
  if (pid === undefined) return 'stopped'
  if (!Number.isSafeInteger(pid) || pid <= 0) return 'unverified'
  if (!isProcessAlive(pid)) return 'stopped'
  if (typeof processToken !== 'string' || !TOKEN_PATTERN.test(processToken)) return 'unverified'
  const marker = serverProcessMarker(processToken)
  try {
    if (process.platform === 'linux') {
      const status = await readFile(`/proc/${pid}/stat`, 'utf8')
      // A zombie still answers kill(pid, 0), but cannot run or handle a signal.
      if (['Z', 'X'].includes(status.slice(status.lastIndexOf(')') + 2, status.lastIndexOf(')') + 3))) return 'stopped'
      const command = await readFile(`/proc/${pid}/cmdline`, 'utf8')
      return command.split('\0').includes(marker) ? 'running' : 'unverified'
    }
    const { stdout } = process.platform === 'win32'
      ? await exec('powershell.exe', [
        '-NoProfile', '-NonInteractive', '-Command',
        `[Console]::OutputEncoding = [System.Text.Encoding]::UTF8; (Get-CimInstance Win32_Process -Filter 'ProcessId = ${pid}').CommandLine`,
      ], { timeout: 10_000, windowsHide: true })
      : await exec('ps', ['-ww', '-p', String(pid), '-o', 'command='], { timeout: 5_000 })
    const escaped = marker.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
    return new RegExp(`(?:^|[\\s"'])${escaped}(?=$|[\\s"'])`).test(stdout) ? 'running' : 'unverified'
  } catch {
    // Missing permissions/tools must never turn into permission to signal.
    return isProcessAlive(pid) ? 'unverified' : 'stopped'
  }
}
