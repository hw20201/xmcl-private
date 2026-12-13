import { execFile } from 'child_process'
import { mkdir, mkdtemp, readFile, realpath, rm, writeFile } from 'fs/promises'
import { tmpdir } from 'os'
import { join } from 'path'
import { promisify } from 'util'
import { afterEach, describe, expect, it } from 'vitest'
import { renderServiceUnit, renderStartScript } from './service'

const exec = promisify(execFile)
const directories: string[] = []

afterEach(async () => {
  for (const directory of directories.splice(0)) {
    if (await realpath(directory) !== directory) throw new Error('Unexpected test directory')
    await rm(directory, { recursive: true, force: true })
  }
})

describe('systemd unit literals', () => {
  it('escapes literal specifiers and command arguments, and rejects multiline unit injection', () => {
    const unit = renderServiceUnit({
      description: 'Server %n',
      workingDirectory: '/srv/Minecraft "test"\\%n',
      execStart: '/srv/Minecraft "test"\\%n/${HOME}/start.sh',
    })
    expect(unit).toContain('Description=Server %%n')
    expect(unit).toContain('WorkingDirectory=/srv/Minecraft "test"\\%%n')
    expect(unit).toContain('ExecStart=/bin/sh "/srv/Minecraft \\"test\\"\\\\%%n/$${HOME}/start.sh"')
    expect(() => renderServiceUnit({ description: 'Injected\n[Service]', workingDirectory: '/srv', execStart: '/srv/start.sh' })).toThrow('control characters')
  })

  it.skipIf(process.platform !== 'linux')('passes systemd parsing and runs a start script from a path with spaces and percent signs', async () => {
    const directory = await mkdtemp(join(tmpdir(), 'xmcl-server-unit-'))
    directories.push(directory)
    const serverDir = join(directory, 'Minecraft Server %n "quoted"')
    await mkdir(serverDir)
    const script = join(serverDir, 'start script.sh')
    const output = join(serverDir, 'result.txt')
    await writeFile(script, renderStartScript(['/bin/sh', '-c', 'printf %s "$PWD" > result.txt'], serverDir), { mode: 0o755 })
    const unit = renderServiceUnit({ description: 'XMCL %n path test', workingDirectory: serverDir, execStart: script })
    const unitPath = join(directory, 'xmcl-unit-validation.service')
    await writeFile(unitPath, unit)
    // --verify does not install, enable or start a unit or touch the user manager.
    await expect(exec('systemd-analyze', ['--user', 'verify', unitPath])).resolves.toBeDefined()
    await exec(script)
    expect(await readFile(output, 'utf8')).toBe(serverDir)
  })
})
