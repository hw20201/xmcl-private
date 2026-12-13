import { MinecraftFolder } from '@xmcl/core'
import { mkdir, readFile, writeFile } from 'fs/promises'
import { dirname, join, resolve } from 'path'

/** Persisted state for one server instance directory. */
export interface ServerState {
  /** Installed server version id (a `versions/<id>/server.json` profile). */
  version?: string
  /** PID of a running server process started by this CLI. */
  pid?: number
  /** Per-launch nonce in the JVM command line; a PID alone is not ownership. */
  processToken?: string
  /** Epoch milliseconds when the tracked process was started. */
  startedAt?: number
}

export interface ServerContext {
  /** Instance root: holds versions/, libraries/, assets/, saves/ and the server/. */
  root: string
  /** Working directory of the dedicated server process. */
  serverDir: string
  minecraft: MinecraftFolder
  statePath: string
  log: (message: string) => void
  warn: (message: string) => void
  readState: () => Promise<ServerState>
  writeState: (patch: Partial<ServerState>) => Promise<ServerState>
}

export function createServerContext(directory: string): ServerContext {
  const root = resolve(directory)
  const serverDir = join(root, 'server')
  const statePath = join(root, '.xmcl-server.json')
  const log = (message: string) => process.stderr.write(`[xmcl-server] ${message}\n`)
  const warn = (message: string) => process.stderr.write(`[xmcl-server] WARN ${message}\n`)

  async function readState(): Promise<ServerState> {
    try {
      return JSON.parse(await readFile(statePath, 'utf8')) as ServerState
    } catch {
      return {}
    }
  }

  async function writeState(patch: Partial<ServerState>): Promise<ServerState> {
    const next: ServerState = { ...(await readState()), ...patch }
    for (const key of Object.keys(next) as Array<keyof ServerState>) {
      if (next[key] === undefined) delete next[key]
    }
    await mkdir(dirname(statePath), { recursive: true })
    await writeFile(statePath, `${JSON.stringify(next, null, 2)}\n`)
    return next
  }

  return {
    root,
    serverDir,
    minecraft: MinecraftFolder.from(root),
    statePath,
    log,
    warn,
    readState,
    writeState,
  }
}
