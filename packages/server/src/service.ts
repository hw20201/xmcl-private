import { execFile } from 'child_process'
import { mkdir, readFile, rm, writeFile } from 'fs/promises'
import { homedir } from 'os'
import { join } from 'path'
import { promisify } from 'util'
import { generateArgumentsServer } from '@xmcl/core'
import type { ServerContext } from './context'
import { buildServerOptions, type StartOptions } from './launch'

const exec = promisify(execFile)

export const DEFAULT_SERVICE_NAME = 'xmcl-minecraft'

/** Validate a unit name so it can never escape the unit directory or the shell. */
export function normalizeServiceName(name?: string): string {
  const value = name ?? DEFAULT_SERVICE_NAME
  if (!/^[a-zA-Z0-9_.@-]+$/.test(value)) {
    throw new Error(`Invalid service name: ${value}`)
  }
  return value
}

function unitDirectory(): string {
  return join(homedir(), '.config', 'systemd', 'user')
}

function quote(value: string): string {
  return `'${value.replaceAll("'", `'\\''`)}'`
}

/** POSIX shell script that starts the server; shared by local and remote units. */
export function renderStartScript(args: string[], cwd: string): string {
  return [
    '#!/bin/sh',
    `cd ${quote(cwd)} || exit 1`,
    `exec ${args.map((arg) => quote(arg)).join(' ')}`,
    '',
  ].join('\n')
}

/** Windows counterpart of `renderStartScript`, written next to start.sh. */
export function renderStartBat(args: string[], cwd: string): string {
  return [
    '@echo off',
    `cd /d "${cwd}"`,
    args.map((arg) => (arg.includes(' ') ? `"${arg}"` : arg)).join(' '),
    '',
  ].join('\r\n')
}

export interface ServiceUnitOptions {
  description: string
  workingDirectory: string
  execStart: string
}

/** ExecStart arguments use systemd's C-style quoting, not shell quoting. */
function unitArgument(value: string): string {
  const escaped = value.replace(/[\\"%$]/g, (character) => {
    if (character === '%') return '%%'
    if (character === '$') return '$$'
    return `\\${character}`
  })
  return `"${escaped}"`
}

/** systemd --user unit text; only the unit file name is not part of it. */
export function renderServiceUnit(options: ServiceUnitOptions): string {
  for (const value of Object.values(options)) {
    if ([...value].some((character) => character.charCodeAt(0) < 32 || character.charCodeAt(0) === 127) || value.trim() !== value || value.endsWith('\\')) {
      throw new Error('Service values cannot contain control characters, surrounding whitespace or a trailing backslash')
    }
  }
  return `[Unit]
Description=${options.description.replaceAll('%', '%%')}
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=${options.workingDirectory.replaceAll('%', '%%')}
# Use a fixed executable; the generated script execs Java after changing directory.
ExecStart=/bin/sh ${unitArgument(options.execStart)}
Restart=on-failure
RestartSec=5
SuccessExitStatus=143

[Install]
WantedBy=default.target
`
}

/** Write `server/start.sh` (+ `start.bat` on Windows) for the configured server. */
export async function writeStartScript(ctx: ServerContext, options: StartOptions): Promise<string> {
  const serverOptions = await buildServerOptions(ctx, options)
  const args = generateArgumentsServer(serverOptions)
  const scriptPath = join(ctx.serverDir, 'start.sh')
  await writeFile(scriptPath, renderStartScript(args, ctx.serverDir), { mode: 0o755 })
  const batPath = join(ctx.serverDir, 'start.bat')
  await writeFile(batPath, renderStartBat(args, ctx.serverDir))
  return scriptPath
}

export interface ServiceOptions extends StartOptions {
  name?: string
  enableLinger?: boolean
}

export async function installService(ctx: ServerContext, options: ServiceOptions): Promise<void> {
  if (process.platform !== 'linux') {
    throw new Error('Systemd user services are only supported on Linux')
  }
  const name = normalizeServiceName(options.name)
  const script = await writeStartScript(ctx, options)
  const path = join(unitDirectory(), `${name}.service`)
  await mkdir(unitDirectory(), { recursive: true })
  await writeFile(path, renderServiceUnit({
    description: `XMCL Minecraft server (${ctx.root})`,
    workingDirectory: ctx.serverDir,
    execStart: script,
  }))
  await exec('systemctl', ['--user', 'daemon-reload'])
  await exec('systemctl', ['--user', 'enable', name])
  ctx.log(`installed systemd user unit: ${path}`)
  if (options.enableLinger) {
    await exec('loginctl', ['enable-linger']).catch((error) => {
      ctx.warn(`could not enable linger: ${error instanceof Error ? error.message : String(error)}`)
    })
  }
  ctx.log(`start it with: systemctl --user start ${name}`)
}

export async function controlService(
  action: 'start' | 'stop' | 'restart' | 'status',
  name = DEFAULT_SERVICE_NAME,
): Promise<string> {
  const args = action === 'status'
    ? ['--user', 'status', name, '--no-pager']
    : ['--user', action, name]
  try {
    const { stdout } = await exec('systemctl', args)
    return stdout
  } catch (error: any) {
    // `systemctl status` exits non-zero for a stopped unit; surface its output.
    if (action === 'status') return error.stdout ?? error.message
    throw error
  }
}

export async function uninstallService(ctx: ServerContext, name = DEFAULT_SERVICE_NAME): Promise<void> {
  const unit = normalizeServiceName(name)
  await exec('systemctl', ['--user', 'disable', '--now', unit]).catch(() => undefined)
  const path = join(unitDirectory(), `${unit}.service`)
  const existing = await readFile(path, 'utf8').catch(() => undefined)
  if (existing === undefined) {
    ctx.log(`no unit installed at ${path}`)
    return
  }
  await rm(path)
  await exec('systemctl', ['--user', 'daemon-reload'])
  ctx.log(`removed ${path}`)
}
